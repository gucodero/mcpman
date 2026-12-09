package proxy

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const requestHeader = "Mcpman-Request"

type incomingCall struct {
	ctx        context.Context
	credential credential
	promptArgs json.RawMessage
}

type promptArgsKey struct{}

type deleteResponse struct {
	http.ResponseWriter
	status int
}

func (w *deleteResponse) WriteHeader(status int) {
	w.status = status
	w.ResponseWriter.WriteHeader(status)
}

func (l *clientLinks) serveDelete(w http.ResponseWriter, r *http.Request, transport http.Handler, cred credential) {
	// The watcher can wake as soon as the SDK closes the session. Wait
	// for the SDK's decision before choosing how to close the links.
	l.deleteMu.Lock()
	defer l.deleteMu.Unlock()
	response := &deleteResponse{ResponseWriter: w}
	transport.ServeHTTP(response, r)
	if response.status == http.StatusNoContent {
		deadline, _ := r.Context().Deadline()
		l.deleteRequest = &deleteRequest{credential: cred, deadline: deadline}
	}
}

type deleteRequest struct {
	credential credential
	deadline   time.Time
}

// Track the HTTP lifetime separately because the SDK detaches legacy sessions
// from each POST. The private header only links the SDK request to local state.
func (s *server) servePost(w http.ResponseWriter, r *http.Request, transport http.Handler, cred credential) {
	body := http.MaxBytesReader(w, r.Body, mcp.DefaultMaxRequestBodyBytes)
	defer body.Close()
	data, err := io.ReadAll(body)
	if err != nil {
		var limit *http.MaxBytesError
		if errors.As(err, &limit) {
			http.Error(w, "petición MCP demasiado grande", http.StatusRequestEntityTooLarge)
		} else {
			http.Error(w, "no se pudo leer la petición MCP", http.StatusBadRequest)
		}
		return
	}
	call := incomingCall{ctx: r.Context(), credential: cred}
	// Netman structs can accept JSON values that the SDK's prompt argument
	// decoder cannot represent. Retain them and restore them on the next hop.
	message, _ := jsonrpc.DecodeMessage(data)
	if req, ok := message.(*jsonrpc.Request); ok && req.Method == "prompts/get" {
		var params map[string]json.RawMessage
		if json.Unmarshal(req.Params, &params) == nil {
			if args := params["arguments"]; args != nil {
				call.promptArgs = args
				params["arguments"] = json.RawMessage("{}")
				req.Params, _ = json.Marshal(params)
				data, _ = jsonrpc.EncodeMessage(req)
			}
		}
	}
	id := rand.Text()
	s.requests.Store(id, call)
	defer s.requests.Delete(id)
	r.Header.Set(requestHeader, id)
	setBody(r, data)
	transport.ServeHTTP(w, r)
}

func setBody(r *http.Request, data []byte) {
	r.Body = io.NopCloser(bytes.NewReader(data))
	r.ContentLength = int64(len(data))
	r.GetBody = nil
}

func restorePromptArguments(r *http.Request, args json.RawMessage) error {
	data, err := io.ReadAll(r.Body)
	r.Body.Close()
	if err != nil {
		return err
	}
	message, err := jsonrpc.DecodeMessage(data)
	if err != nil {
		return err
	}
	if req, ok := message.(*jsonrpc.Request); ok && req.Method == "prompts/get" {
		var params map[string]json.RawMessage
		if err := json.Unmarshal(req.Params, &params); err != nil {
			return err
		}
		params["arguments"] = args
		req.Params, err = json.Marshal(params)
		if err != nil {
			return err
		}
		data, err = jsonrpc.EncodeMessage(req)
		if err != nil {
			return err
		}
	}
	setBody(r, data)
	return nil
}
