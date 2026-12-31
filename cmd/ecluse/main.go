// Command ecluse is the Écluse metrics gateway.
package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"
)

// version is overridden at build time with -ldflags "-X main.version=...".
var version = "dev"

const usageText = `usage: ecluse <command>

commands:
  serve  --config FILE                         run the gateway
  init   --target compose|kubernetes --out DIR  write ecluse.yaml and secrets.env.example (no secret asked)
  doctor --config FILE [--json] [--timeout 2m] check the installation (changes nothing)
  keys   create|list|revoke ...                manage API keys
  extensions install --dir DIR                 install DuckDB extensions (build time)
  version                                      print the version
`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

// run executes the command line. The environment is read here only.
func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	return runEnv(ctx, args, stdout, stderr, os.Getenv, hooks{})
}

// hooks let tests observe a running server.
type hooks struct {
	onListen func(addr string)
	onReload func(reload func())
	// memoryLimit reads the container's memory limit (nil: from the cgroup).
	memoryLimit func() (int64, bool)
	// loadRetry is the time before the endpoint files not loaded are tried again.
	loadRetry time.Duration
}

func runEnv(ctx context.Context, args []string, stdout, stderr io.Writer, getenv func(string) string, h hooks) int {
	if len(args) > 0 {
		switch args[0] {
		case "version":
			if len(args) == 1 {
				_, _ = fmt.Fprintf(stdout, "ecluse %s\n", version)
				return 0
			}
		case "serve":
			return cmdServe(ctx, args[1:], stderr, getenv, h)
		case "init":
			return cmdInit(args[1:], stdout, stderr)
		case "doctor":
			return cmdDoctor(ctx, args[1:], stdout, stderr, getenv)
		case "extensions":
			return cmdExtensions(ctx, args[1:], stdout, stderr)
		case "keys":
			return cmdKeys(ctx, args[1:], stdout, stderr, getenv)
		}
	}
	_, _ = fmt.Fprint(stderr, usageText)
	return 2
}
