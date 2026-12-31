package main

import (
	"context"
	"flag"
	"fmt"
	"io"

	"github.com/Samibgh/ecluse/internal/engine"
)

// installExtensions is replaced in tests to avoid network access.
var installExtensions = engine.InstallExtensions

func cmdExtensions(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] != "install" {
		_, _ = fmt.Fprint(stderr, "usage: ecluse extensions install --dir DIR\n")
		return 2
	}
	fs := flag.NewFlagSet("extensions install", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dir := fs.String("dir", "", "extension directory (required)")
	if err := fs.Parse(args[1:]); err != nil {
		if err == flag.ErrHelp {
			return 0
		}
		return 2
	}
	if *dir == "" || fs.NArg() != 0 {
		_, _ = fmt.Fprint(stderr, "usage: ecluse extensions install --dir DIR\n")
		return 2
	}
	if err := installExtensions(ctx, *dir); err != nil {
		_, _ = fmt.Fprintln(stderr, "extensions install:", err)
		return 1
	}
	_, _ = fmt.Fprintln(stdout, "extensions installed in", *dir)
	return 0
}
