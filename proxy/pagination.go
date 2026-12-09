package proxy

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const pageSize = 64

func listError(message string) error {
	return &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: message}
}

func paginated[T any](ctx context.Context, s *server, links *clientLinks, method, cursor string,
	list func(context.Context, *mcp.ClientSession, *routing) ([]T, error), key func(T) string,
	result func([]T, string) mcp.Result) (mcp.Result, error) {
	cred, _ := ctx.Value(credentialKey{}).(credential)
	// Bind the opaque token to the session, full principal, bearer and operation.
	binding, _ := json.Marshal([]any{links.session.ID(), cred.principal.issuer,
		cred.principal.actor, cred.principal.tenant, cred.digest, method})
	var offset uint32
	var previous [32]byte
	if cursor != "" {
		var err error
		offset, previous, err = s.cursors.Open(cursor, binding, time.Now())
		if err != nil {
			return nil, listError(err.Error())
		}
	}
	items, available := merged(ctx, s, links, method, list, key)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	data, err := json.Marshal(struct {
		Items     []T
		Available []bool
	}{items, available})
	if err != nil {
		return nil, err
	}
	fingerprint := sha256.Sum256(data)
	if cursor != "" && (fingerprint != previous || uint64(offset) >= uint64(len(items))) {
		return nil, listError("cambió el listado MCP; reinicie sin cursor")
	}
	start := int(offset)
	end := min(start+pageSize, len(items))
	next := ""
	if end < len(items) {
		next = s.cursors.Seal(binding, time.Now(), uint32(end), fingerprint)
	}
	return result(items[start:end], next), nil
}
