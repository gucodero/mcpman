package api

import (
	"context"
	"os"

	"github.com/gucodero/netman/mcp"
)

type ExtraMCP struct{}

type ExtraIn struct {
	Name string `json:"name" validate:"required"`
}

func extraText(ctx context.Context, in ExtraIn) string {
	p, _ := mcp.PrincipalFromContext(ctx)
	return os.Getenv("TEST_PROJECT") + ":" + p.Actor + ":" + in.Name
}

//netman:tool extra_read
func (*ExtraMCP) Read(ctx context.Context, in ExtraIn) (string, error) {
	return extraText(ctx, in), nil
}

//netman:resource hello://demo/greetings/{name}?vista=corta mime=text/plain
func (*ExtraMCP) Greeting(ctx context.Context, in ExtraIn) (string, error) {
	return extraText(ctx, in), nil
}

//netman:prompt extra_welcome
func (*ExtraMCP) Welcome(ctx context.Context, in ExtraIn) (string, error) {
	return extraText(ctx, in), nil
}
