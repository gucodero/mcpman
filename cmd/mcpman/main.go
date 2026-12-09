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

const usage = "usage: mcpman init [-dir directorio] módulo | generate [-dir directorio] [-check] [-modulos] | build [-dir directorio] [-modulos]"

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
	if len(args) == 0 || args[0] != "generate" && args[0] != "init" && args[0] != "build" {
		fmt.Fprintln(stderr, usage)
		return 2
	}
	flags := flag.NewFlagSet(args[0], flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.Usage = func() { fmt.Fprintln(stderr, usage) }
	outputDir := flags.String("dir", dir, "directorio del proxy")
	var check, remote bool
	if args[0] == "generate" {
		flags.BoolVar(&check, "check", false, "compara las salidas")
	}
	if args[0] != "init" {
		flags.BoolVar(&remote, "modulos", false, "elige el módulo publicado")
	}
	if err := flags.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if args[0] == "init" && flags.NArg() != 1 || args[0] != "init" && flags.NArg() != 0 {
		fmt.Fprintln(stderr, usage)
		return 2
	}
	var err error
	switch args[0] {
	case "init":
		err = generate.Init(ctx, *outputDir, flags.Arg(0))
	case "build":
		err = generate.Build(ctx, *outputDir, remote, stderr)
	case "generate":
		err = generate.Run(ctx, *outputDir, check, remote, stderr)
	}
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
