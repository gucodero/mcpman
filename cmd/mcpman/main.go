// Command mcpman fixes and verifies catalogs from netman projects.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"

	"github.com/gucodero/mcpman/internal/generate"
)

const usage = "usage: mcpman generate [-check] [-modulos]"

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()
	os.Exit(run(ctx, ".", os.Args[1:], os.Stderr))
}

func run(ctx context.Context, dir string, args []string, stderr io.Writer) int {
	if len(args) == 1 && (args[0] == "-h" || args[0] == "--help" || args[0] == "help") {
		fmt.Fprintln(stderr, usage)
		return 0
	}
	if len(args) == 0 || args[0] != "generate" {
		fmt.Fprintln(stderr, usage)
		return 2
	}
	flags := flag.NewFlagSet("generate", flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.Usage = func() { fmt.Fprintln(stderr, usage) }
	check := flags.Bool("check", false, "compare outputs without writing")
	remote := flags.Bool("modulos", false, "use the published module when both sources are declared")
	if err := flags.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if flags.NArg() != 0 {
		fmt.Fprintln(stderr, usage)
		return 2
	}
	err := generate.Run(ctx, dir, *check, *remote, stderr)
	if err == nil {
		return 0
	}
	fmt.Fprintln(stderr, err)
	var diag *generate.Diagnostic
	if errors.As(err, &diag) && diag.Code == "MP001" {
		return 2
	}
	return 1
}
