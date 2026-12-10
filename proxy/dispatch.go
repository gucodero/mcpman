package proxy

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/gucodero/mcpman/internal/contract"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func invalidOperation() error {
	return &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: "operación fuera del catálogo fijado"}
}

func (s *server) named(kind, name string) (*routing, string) {
	prefix, original, ok := contract.SplitName(name)
	p := s.byPrefix[prefix]
	if !ok || p == nil || !p.names[kind][original] {
		return nil, ""
	}
	return p, original
}

func (s *server) dispatch(protocol *mcp.Server, next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		ss := req.GetSession().(*mcp.ServerSession)
		var call incomingCall
		var correlation string
		if extra := req.GetExtra(); extra != nil {
			correlation = extra.Header.Get(requestHeader)
			if current, ok := s.requests.Load(correlation); ok {
				call = current.(incomingCall)
			}
		}
		cred := call.credential
		switch method {
		case "initialize":
			if s.oauth != nil && cred.token == "" {
				return nil, &jsonrpc.Error{Code: -32003, Message: "acceso denegado"}
			}
			if s.links(protocol, ss, cred) == nil {
				return nil, context.Canceled
			}
			return next(ctx, method, req)
		case "tools/list", "prompts/list", "resources/list", "resources/templates/list", "tools/call", "prompts/get", "resources/read":
		case "resources/subscribe", "resources/unsubscribe", "subscriptions/listen", "completion/complete", "logging/setLevel":
			return nil, &jsonrpc.Error{Code: jsonrpc.CodeMethodNotFound, Message: "método MCP no implementado"}
		default:
			return next(ctx, method, req)
		}
		if s.oauth != nil && cred.token == "" {
			return nil, &jsonrpc.Error{Code: -32003, Message: "acceso denegado"}
		}
		links := s.links(protocol, ss, cred)
		if links == nil {
			return nil, context.Canceled
		}
		deadline := time.Now().Add(requestTimeout)
		if cred.token != "" && cred.expires.Before(deadline) {
			deadline = cred.expires
		}
		ctx, cancel := context.WithDeadline(ctx, deadline)
		defer cancel()
		stopSession := context.AfterFunc(links.ctx, cancel)
		defer stopSession()
		if call.ctx != nil {
			stop := context.AfterFunc(call.ctx, cancel)
			defer stop()
		}
		ctx = context.WithValue(ctx, credentialKey{}, cred)
		ctx = context.WithValue(ctx, correlationKey{}, correlation)

		switch method {
		case "tools/list":
			params, _ := req.GetParams().(*mcp.ListToolsParams)
			var cursor string
			if params != nil {
				cursor = params.Cursor
			}
			return paginated(ctx, s, links, method, cursor, listTools, func(v *mcp.Tool) string { return v.Name },
				func(items []*mcp.Tool, next string) mcp.Result {
					return &mcp.ListToolsResult{Tools: items, NextCursor: next}
				})
		case "prompts/list":
			params, _ := req.GetParams().(*mcp.ListPromptsParams)
			var cursor string
			if params != nil {
				cursor = params.Cursor
			}
			return paginated(ctx, s, links, method, cursor, listPrompts, func(v *mcp.Prompt) string { return v.Name },
				func(items []*mcp.Prompt, next string) mcp.Result {
					return &mcp.ListPromptsResult{Prompts: items, NextCursor: next}
				})
		case "resources/list":
			params, _ := req.GetParams().(*mcp.ListResourcesParams)
			var cursor string
			if params != nil {
				cursor = params.Cursor
			}
			return paginated(ctx, s, links, method, cursor, listResources, func(v *mcp.Resource) string { return v.URI },
				func(items []*mcp.Resource, next string) mcp.Result {
					return &mcp.ListResourcesResult{Resources: items, NextCursor: next}
				})
		case "resources/templates/list":
			params, _ := req.GetParams().(*mcp.ListResourceTemplatesParams)
			var cursor string
			if params != nil {
				cursor = params.Cursor
			}
			return paginated(ctx, s, links, method, cursor, listTemplates, func(v *mcp.ResourceTemplate) string { return v.URITemplate },
				func(items []*mcp.ResourceTemplate, next string) mcp.Result {
					return &mcp.ListResourceTemplatesResult{ResourceTemplates: items, NextCursor: next}
				})
		case "tools/call":
			args, _ := req.GetParams().(*mcp.CallToolParamsRaw)
			if args == nil || len(args.InputResponses) != 0 || args.RequestState != "" {
				return nil, invalidOperation()
			}
			p, name := s.named("tool", args.Name)
			if p == nil {
				return nil, invalidOperation()
			}
			result, err := useUpstream(ctx, links, p, method, func(ctx context.Context, cs *mcp.ClientSession) (*mcp.CallToolResult, error) {
				var params mcp.CallToolParams
				params.Name, params.Meta = name, args.Meta
				if len(args.Arguments) > 0 {
					params.Arguments = args.Arguments
				}
				return cs.CallTool(ctx, &params)
			})
			if err != nil {
				return nil, upstreamError(p.Prefix, method, err)
			}
			if result.NeedsInput() {
				return nil, upstreamError(p.Prefix, method, fmt.Errorf("entrada adicional"))
			}
			for _, content := range result.Content {
				p.rewriteContent(content)
			}
			return result, nil
		case "prompts/get":
			args, _ := req.GetParams().(*mcp.GetPromptParams)
			if args == nil || len(args.InputResponses) != 0 || args.RequestState != "" {
				return nil, invalidOperation()
			}
			p, name := s.named("prompt", args.Name)
			if p == nil {
				return nil, invalidOperation()
			}
			params := *args
			params.Name = name
			result, err := useUpstream(ctx, links, p, method, func(ctx context.Context, cs *mcp.ClientSession) (*mcp.GetPromptResult, error) {
				promptCtx := ctx
				if call.promptArgs != nil {
					promptCtx = context.WithValue(ctx, promptArgsKey{}, call.promptArgs)
				}
				return cs.GetPrompt(promptCtx, &params)
			})
			if err != nil {
				return nil, upstreamError(p.Prefix, method, err)
			}
			if result.NeedsInput() {
				return nil, upstreamError(p.Prefix, method, fmt.Errorf("entrada adicional"))
			}
			for _, message := range result.Messages {
				if message != nil {
					p.rewriteContent(message.Content)
				}
			}
			return result, nil
		case "resources/read":
			args, _ := req.GetParams().(*mcp.ReadResourceParams)
			if args == nil || len(args.InputResponses) != 0 || args.RequestState != "" {
				return nil, invalidOperation()
			}
			prefix, raw, ok := contract.SplitURI(args.URI)
			p := s.byPrefix[prefix]
			if !ok || p == nil {
				return nil, invalidOperation()
			}
			uri, ok := p.resource(raw)
			if !ok {
				return nil, invalidOperation()
			}
			params := *args
			params.URI = uri
			result, err := useUpstream(ctx, links, p, method, func(ctx context.Context, cs *mcp.ClientSession) (*mcp.ReadResourceResult, error) {
				return cs.ReadResource(ctx, &params)
			})
			if err != nil {
				return nil, upstreamError(p.Prefix, method, err)
			}
			if result.NeedsInput() {
				return nil, upstreamError(p.Prefix, method, fmt.Errorf("entrada adicional"))
			}
			for _, content := range result.Contents {
				if content != nil {
					content.URI = p.rewrite(content.URI)
				}
			}
			return result, nil
		}
		return next(ctx, method, req)
	}
}

func (p *routing) rewriteContent(content mcp.Content) {
	switch item := content.(type) {
	case *mcp.ResourceLink:
		item.URI = p.rewrite(item.URI)
	case *mcp.EmbeddedResource:
		if item.Resource != nil {
			item.Resource.URI = p.rewrite(item.Resource.URI)
		}
	case *mcp.ToolResultContent:
		for _, child := range item.Content {
			p.rewriteContent(child)
		}
	}
}

const (
	maxPages  = 64
	maxItems  = 10000
	maxFanOut = 8
)

func pages[T any](fetch func(string) ([]T, string, error)) ([]T, error) {
	var items []T
	totalBytes := 0
	seen := map[string]bool{}
	cursor := ""
	for range maxPages {
		page, next, err := fetch(cursor)
		if err != nil {
			return nil, err
		}
		if len(items)+len(page) > maxItems {
			return nil, fmt.Errorf("listado MCP demasiado grande")
		}
		data, err := json.Marshal(page)
		if err != nil {
			return nil, err
		}
		totalBytes += len(data) + len(next)
		if totalBytes > maxResponseBytes {
			return nil, fmt.Errorf("listado MCP demasiado grande")
		}
		items = append(items, page...)
		if next == "" {
			return items, nil
		}
		if seen[next] {
			return nil, fmt.Errorf("cursor MCP repetido")
		}
		seen[next] = true
		cursor = next
	}
	return nil, fmt.Errorf("demasiadas páginas MCP")
}

func merged[T any](ctx context.Context, s *server, links *clientLinks, method string,
	list func(context.Context, *mcp.ClientSession, *routing) ([]T, error), key func(T) string) ([]T, []bool) {
	perProject := make([][]T, len(s.projects))
	available := make([]bool, len(s.projects))
	var wg sync.WaitGroup
	// Bound concurrent upstream listings in each aggregate request.
	workers := min(maxFanOut, len(s.projects))
	deadline, ok := ctx.Deadline()
	if !ok {
		deadline = time.Now().Add(requestTimeout)
	}
	for worker := range workers {
		wg.Go(func() {
			for i := worker; i < len(s.projects) && ctx.Err() == nil; i += workers {
				p := s.projects[i]
				// Reserve time for each project still assigned to this worker.
				remaining := 1 + (len(s.projects)-1-i)/workers
				budget := min(listTimeout, time.Until(deadline)/time.Duration(remaining+1))
				projectCtx, cancel := context.WithTimeout(ctx, budget)
				items, err := projectList(projectCtx, links, p, method, list, key)
				cancel()
				if err != nil {
					continue
				}
				available[i] = true
				perProject[i] = items
			}
		})
	}
	wg.Wait()
	result := []T{}
	seen := map[string]bool{}
	for _, items := range perProject {
		for _, item := range items {
			name := key(item)
			if !seen[name] {
				seen[name] = true
				result = append(result, item)
			}
		}
	}
	slices.SortStableFunc(result, func(a, b T) int { return strings.Compare(key(a), key(b)) })
	return result, available
}

func listTools(ctx context.Context, cs *mcp.ClientSession, p *routing) ([]*mcp.Tool, error) {
	items, err := pages(func(cursor string) ([]*mcp.Tool, string, error) {
		page, err := cs.ListTools(ctx, &mcp.ListToolsParams{Cursor: cursor})
		if err != nil {
			return nil, "", err
		}
		return page.Tools, page.NextCursor, nil
	})
	return slices.DeleteFunc(items, func(item *mcp.Tool) bool {
		if item == nil || !p.names["tool"][item.Name] {
			return true
		}
		item.Name = contract.PublicName(p.Prefix, item.Name)
		return false
	}), err
}

func listPrompts(ctx context.Context, cs *mcp.ClientSession, p *routing) ([]*mcp.Prompt, error) {
	items, err := pages(func(cursor string) ([]*mcp.Prompt, string, error) {
		page, err := cs.ListPrompts(ctx, &mcp.ListPromptsParams{Cursor: cursor})
		if err != nil {
			return nil, "", err
		}
		return page.Prompts, page.NextCursor, nil
	})
	return slices.DeleteFunc(items, func(item *mcp.Prompt) bool {
		if item == nil || !p.names["prompt"][item.Name] {
			return true
		}
		item.Name = contract.PublicName(p.Prefix, item.Name)
		return false
	}), err
}

func listResources(ctx context.Context, cs *mcp.ClientSession, p *routing) ([]*mcp.Resource, error) {
	items, err := pages(func(cursor string) ([]*mcp.Resource, string, error) {
		page, err := cs.ListResources(ctx, &mcp.ListResourcesParams{Cursor: cursor})
		if err != nil {
			return nil, "", err
		}
		return page.Resources, page.NextCursor, nil
	})
	return slices.DeleteFunc(items, func(item *mcp.Resource) bool {
		if item == nil || !p.listedURI(item.URI, false) {
			return true
		}
		item.URI = contract.PublicURI(p.Prefix, item.URI)
		return false
	}), err
}

func listTemplates(ctx context.Context, cs *mcp.ClientSession, p *routing) ([]*mcp.ResourceTemplate, error) {
	items, err := pages(func(cursor string) ([]*mcp.ResourceTemplate, string, error) {
		page, err := cs.ListResourceTemplates(ctx, &mcp.ListResourceTemplatesParams{Cursor: cursor})
		if err != nil {
			return nil, "", err
		}
		return page.ResourceTemplates, page.NextCursor, nil
	})
	return slices.DeleteFunc(items, func(item *mcp.ResourceTemplate) bool {
		if item == nil || !p.listedURI(item.URITemplate, true) {
			return true
		}
		item.URITemplate = contract.PublicURI(p.Prefix, item.URITemplate)
		return false
	}), err
}
