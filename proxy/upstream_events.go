package proxy

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const listTimeout = 5 * time.Second

const reopenStream = "reopen upstream stream"

var listClasses = map[string]eventClass{
	"tools/list":               toolsChanged,
	"prompts/list":             promptsChanged,
	"resources/list":           resourcesChanged,
	"resources/templates/list": resourcesChanged,
}

type upstreamEvents struct {
	ctx     context.Context
	stop    context.CancelFunc
	pending atomic.Uint32
	catchUp atomic.Bool
	wake    chan struct{}
}

func newUpstreamEvents(l *clientLinks, p *routing, cred credential) *upstreamEvents {
	parent := l.ctx
	if parent == nil {
		parent = context.Background()
	}
	var e upstreamEvents
	if cred.token == "" {
		e.ctx, e.stop = context.WithCancel(parent)
	} else {
		e.ctx, e.stop = context.WithDeadline(parent, cred.expires)
	}
	e.wake = make(chan struct{}, 1)
	if l.ctx != nil {
		go e.refresh(l, p, cred)
	}
	return &e
}

func (e *upstreamEvents) mark(classes eventClass) {
	e.pending.Or(uint32(classes))
	e.signal()
}

func (e *upstreamEvents) signal() {
	select {
	case e.wake <- struct{}{}:
	default:
	}
}

type refreshKey struct{}

// Refresh only previously listed classes, with the same session and bearer.
// Compare the filtered projection before emitting an event: the upstream can
// send a coarse or broadcast hint about entries invisible to this actor.
func (e *upstreamEvents) refresh(l *clientLinks, p *routing, cred credential) {
	ctx := context.WithValue(e.ctx, refreshKey{}, e)
	ctx = context.WithValue(ctx, credentialKey{}, cred)
	for {
		select {
		case <-ctx.Done():
			return
		case <-e.wake:
			timer := time.NewTimer(50 * time.Millisecond)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			if e.catchUp.Load() {
				reopenCtx, cancel := context.WithTimeout(context.WithValue(ctx, correlationKey{}, rand.Text()), listTimeout)
				_, _ = useUpstream(reopenCtx, l, p, reopenStream, func(context.Context, *mcp.ClientSession) (struct{}, error) {
					return struct{}{}, nil
				})
				cancel()
			}
			classes := eventClass(e.pending.Swap(0))
			for method, class := range listClasses {
				if classes&class != 0 {
					refreshList(context.WithValue(ctx, correlationKey{}, rand.Text()), l, p, method)
				}
			}
		}
	}
}

func refreshList(ctx context.Context, l *clientLinks, p *routing, method string) {
	switch method {
	case "tools/list":
		projectList(ctx, l, p, method, listTools, func(v *mcp.Tool) string { return v.Name })
	case "prompts/list":
		projectList(ctx, l, p, method, listPrompts, func(v *mcp.Prompt) string { return v.Name })
	case "resources/list":
		projectList(ctx, l, p, method, listResources, func(v *mcp.Resource) string { return v.URI })
	case "resources/templates/list":
		projectList(ctx, l, p, method, listTemplates, func(v *mcp.ResourceTemplate) string { return v.URITemplate })
	}
}

func projectList[T any](ctx context.Context, l *clientLinks, p *routing, method string,
	list func(context.Context, *mcp.ClientSession, *routing) ([]T, error), key func(T) string) ([]T, error) {
	ctx, cancel := context.WithTimeout(ctx, listTimeout)
	defer cancel()
	items, err := useUpstream(ctx, l, p, method, func(ctx context.Context, cs *mcp.ClientSession) ([]T, error) {
		items, err := list(ctx, cs, p)
		if err != nil {
			return nil, err
		}
		slices.SortStableFunc(items, func(a, b T) int { return strings.Compare(key(a), key(b)) })
		return slices.CompactFunc(items, func(a, b T) bool { return key(a) == key(b) }), nil
	})
	return items, err
}

func (u *upstream) observe(l *clientLinks, prefix, method string, cred credential, out any, err error) {
	class := listClasses[method]
	if class == 0 {
		var denial denied
		var wire *jsonrpc.Error
		failed := err != nil && !errors.As(err, &denial) && !errors.As(err, &wire)
		if failed != u.callFailed && u.events != nil && len(u.projections) != 0 {
			u.events.mark(toolsChanged | promptsChanged | resourcesChanged)
		}
		u.callFailed = failed
		return
	}
	// Normalize empty and unavailable projections: the client sees neither.
	data, marshalErr := json.Marshal(out)
	if marshalErr != nil {
		return
	}
	var current [sha256.Size]byte
	var items any
	if err == nil && string(data) != "[]" && string(data) != "null" {
		current = sha256.Sum256(data)
		items = out
	}
	if previous, exists := u.projections[method]; !exists || previous != current {
		l.updateProtocol(cred, u.noticeEpoch, prefix, method, items, exists)
	}
	if u.projections == nil {
		u.projections = make(map[string][sha256.Size]byte)
	}
	u.projections[method] = current
}

func advertisedChanges(caps *mcp.ServerCapabilities) eventClass {
	var result eventClass
	if caps == nil {
		return result
	}
	if caps.Tools != nil && caps.Tools.ListChanged {
		result |= toolsChanged
	}
	if caps.Prompts != nil && caps.Prompts.ListChanged {
		result |= promptsChanged
	}
	if caps.Resources != nil && caps.Resources.ListChanged {
		result |= resourcesChanged
	}
	return result
}

// The SDK opens its standalone GET synchronously during Connect. Report the
// stream as temporarily unavailable if the project is full, so the RPC
// session can still serve calls. Once a slot frees, a catalog refresh
// checks the catalog after the link renegotiates and the SDK opens its own GET again.
func (t *upstreamHTTP) stream(req *http.Request) (*http.Response, error) {
	classes := eventClass(t.advertised.Load())
	unavailable := func() (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusMethodNotAllowed, Body: http.NoBody}, nil
	}
	if classes == 0 || t.streamCtx.Err() != nil {
		return unavailable()
	}
	slots := t.project.streamSlots
	if slots != nil {
		select {
		case slots <- struct{}{}:
		default:
			if t.waiting.CompareAndSwap(false, true) {
				go func() {
					select {
					case slots <- struct{}{}:
						t.events.catchUp.Store(true)
						t.retryStream.Store(true)
						<-slots
						t.events.signal()
					case <-t.streamCtx.Done():
					}
				}()
			}
			return unavailable()
		}
	}
	ctx, cancel := context.WithCancel(req.Context())
	stop := context.AfterFunc(t.streamCtx, cancel)
	release := func() {
		stop()
		cancel()
		if slots != nil {
			<-slots
		}
	}
	// Bound the header wait without imposing an RPC deadline on the body.
	var timer *time.Timer
	if deadline := t.connectDeadline.Load(); deadline != nil {
		timer = time.AfterFunc(time.Until(*deadline), cancel)
	}
	resp, err := t.send(req.Clone(ctx))
	if timer != nil {
		timer.Stop()
	}
	if err != nil {
		release()
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		release()
		if t.expired.Load() {
			t.events.mark(classes)
		}
		return resp, nil
	}
	resp.Body = deadlineBody{ReadCloser: resp.Body, cancel: sync.OnceFunc(release)}
	// Check the catalog after the GET is established, including changes
	// since the last list while this link was waiting for a stream slot.
	if t.events.catchUp.Swap(false) {
		t.events.mark(classes)
	}
	return resp, nil
}
