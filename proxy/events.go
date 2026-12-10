package proxy

import (
	"context"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type eventClass uint8

const (
	toolsChanged eventClass = 1 << iota
	promptsChanged
	resourcesChanged
)

func (l *clientLinks) touch() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	if l.ctx.Err() != nil || (!l.lastActivity.IsZero() && now.Sub(l.lastActivity) >= l.idleAge) {
		l.cancel()
		return false
	}
	l.lastActivity = now
	select {
	case l.activity <- struct{}{}:
	default:
	}
	return true
}

func (l *clientLinks) wait(done <-chan struct{}) {
	for {
		l.mu.Lock()
		remaining := time.Until(l.lastActivity.Add(l.idleAge))
		if remaining <= 0 {
			l.cancel()
		}
		l.mu.Unlock()
		if remaining <= 0 {
			return
		}
		timer := time.NewTimer(remaining)
		select {
		case <-l.ctx.Done():
			timer.Stop()
			return
		case <-done:
			timer.Stop()
			return
		case <-l.activity:
		case <-timer.C:
		}
		timer.Stop()
	}
}

// A renewal stops streams authorized by the preceding bearer before the
// session can start reflecting the renewed bearer’s view.
func (l *clientLinks) requestContext(ctx context.Context, cred credential, stream bool) (context.Context, context.CancelFunc) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.noticeDigest != cred.digest {
		l.stopNotices()
		l.noticeCtx, l.stopNotices = context.WithCancel(l.ctx)
		l.noticeDigest = cred.digest
		l.noticePending = 0
		for scope := range l.registered {
			l.reconcileProtocol(scope, nil)
		}
	}
	if !stream {
		return sessionContext(ctx, l)
	}
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(l.noticeCtx, cancel)
	return ctx, func() {
		stop()
		cancel()
	}
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

func sessionContext(ctx context.Context, l *clientLinks) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(ctx)
	if l.ctx == nil {
		return ctx, cancel
	}
	stop := context.AfterFunc(l.ctx, cancel)
	return ctx, func() {
		stop()
		cancel()
	}
}

type catalogProjection struct {
	prefix string
	method string
}

func listChangeClass(method string) eventClass {
	switch method {
	case "notifications/tools/list_changed":
		return toolsChanged
	case "notifications/prompts/list_changed":
		return promptsChanged
	case "notifications/resources/list_changed":
		return resourcesChanged
	}
	return 0
}

func (l *clientLinks) takeListChange(class eventClass) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	pending := l.noticePending&class != 0
	l.noticePending &^= class
	return pending && l.ctx.Err() == nil
}

// Registration always schedules an SDK notification, even for an initial
// listing. Forward only classes with a pending change to an observed view.
func (l *clientLinks) updateProtocol(cred credential, epoch context.Context, prefix, method string, current any, changed bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.protocol == nil || l.ctx.Err() != nil || l.noticeDigest != cred.digest || l.noticeCtx != epoch {
		return
	}
	if changed {
		l.noticePending |= listClasses[method]
	}
	l.reconcileProtocol(catalogProjection{prefix, method}, current)
}

// The dispatch middleware owns lists and calls. These registrations mirror
// the visible keys and drive SDK notifications. Their handlers are never reached.
func (l *clientLinks) reconcileProtocol(scope catalogProjection, current any) {
	s := l.protocol
	old := l.registered[scope]
	var present map[string]struct{}
	switch scope.method {
	case "tools/list":
		present = reconcileFeatures(old, current, func(v *mcp.Tool) string { return v.Name }, func(v *mcp.Tool) {
			// The SDK validates schemas and annotations at registration.
			s.AddTool(&mcp.Tool{Name: v.Name, InputSchema: map[string]any{"type": "object"}}, nil)
		}, s.RemoveTools)
	case "prompts/list":
		present = reconcileFeatures(old, current, func(v *mcp.Prompt) string { return v.Name }, func(v *mcp.Prompt) {
			s.AddPrompt(v, nil)
		}, s.RemovePrompts)
	case "resources/list":
		present = reconcileFeatures(old, current, func(v *mcp.Resource) string { return v.URI }, func(v *mcp.Resource) {
			s.AddResource(v, nil)
		}, s.RemoveResources)
	case "resources/templates/list":
		present = reconcileFeatures(old, current, func(v *mcp.ResourceTemplate) string { return v.URITemplate }, func(v *mcp.ResourceTemplate) {
			s.AddResourceTemplate(v, nil)
		}, s.RemoveResourceTemplates)
	}
	if len(present) == 0 {
		delete(l.registered, scope)
		return
	}
	if l.registered == nil {
		l.registered = make(map[catalogProjection]map[string]struct{})
	}
	l.registered[scope] = present
}

func reconcileFeatures[T any](old map[string]struct{}, current any, key func(T) string, add func(T), remove func(...string)) map[string]struct{} {
	list, _ := current.([]T)
	present := make(map[string]struct{}, len(list))
	for _, item := range list {
		present[key(item)] = struct{}{}
		add(item)
	}
	var removed []string
	for id := range old {
		if _, exists := present[id]; !exists {
			removed = append(removed, id)
		}
	}
	if len(removed) != 0 {
		remove(removed...)
	}
	return present
}
