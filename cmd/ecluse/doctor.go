package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/Samibgh/ecluse/internal/config"
	"github.com/Samibgh/ecluse/internal/dbxoauth"
	"github.com/Samibgh/ecluse/internal/doctor"
	"github.com/Samibgh/ecluse/internal/engine"
)

// cmdDoctor checks an installation and prints a report: 0 when no check
// failed, 1 otherwise, 2 on a usage error. It changes nothing.
func cmdDoctor(ctx context.Context, args []string, stdout, stderr io.Writer, getenv func(string) string) int {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgPath := fs.String("config", "", "path to the configuration file (required)")
	asJSON := fs.Bool("json", false, "print the report as JSON")
	timeout := fs.Duration("timeout", 2*time.Minute, "how long to wait for the sources to attach before the read check")
	verbose := fs.Bool("verbose", false, "print the engine's logs (secrets redacted) on stderr")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if *cfgPath == "" || fs.NArg() != 0 || *timeout <= 0 {
		_, _ = fmt.Fprintln(stderr, "doctor: --config is required; usage: ecluse doctor --config FILE [--json] [--timeout 2m] [--verbose]")
		return 2
	}

	var rep doctor.Report
	cfg, err := config.Load(*cfgPath, getenv)
	if err != nil {
		rep = doctor.LoadFailure(err)
	} else {
		log := slog.New(slog.DiscardHandler)
		if *verbose {
			log = slog.New(newRedactHandler(slog.NewJSONHandler(stderr, nil), cfg.SecretValues()))
		}
		r := &lazyReader{cfg: cfg, log: log, timeout: *timeout}
		defer r.close()
		limit, _ := engine.ContainerMemoryLimit(engine.CgroupMemoryMax)
		rep = doctor.Run(ctx, &doctor.State{Cfg: cfg, HTTP: dbxoauth.NewHTTPClient(), Reader: r, ContainerMemory: limit}, doctor.Default())
	}

	if *asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(rep)
	} else {
		printReport(stdout, rep)
	}
	if !rep.OK {
		return 1
	}
	return 0
}

var statusLabel = map[doctor.Status]string{
	doctor.StatusOK: "[ OK ]", doctor.StatusWarn: "[WARN]", doctor.StatusFail: "[FAIL]", doctor.StatusSkip: "[SKIP]",
}

func printReport(w io.Writer, rep doctor.Report) {
	failed := 0
	for _, r := range rep.Results {
		_, _ = fmt.Fprintf(w, "%s %s — %s\n", statusLabel[r.Status], terminalSafe(r.Title), terminalSafe(r.Message))
		if r.Fix != "" {
			_, _ = fmt.Fprintf(w, "       fix: %s\n", terminalSafe(r.Fix))
		}
		if r.Doc != "" {
			_, _ = fmt.Fprintf(w, "       doc: %s\n", terminalSafe(r.Doc))
		}
		if r.Status == doctor.StatusFail {
			failed++
		}
	}
	if failed == 0 {
		_, _ = fmt.Fprintln(w, "doctor: no check failed")
	} else {
		_, _ = fmt.Fprintf(w, "doctor: %d check(s) failed\n", failed)
	}
}

// terminalSafe escapes what a terminal would interpret rather than show:
// control characters (C0, DEL, C1 such as CSI), format characters (bidi
// overrides) and invalid UTF-8. Messages carry Unity Catalog names and
// remote error text, which the operator's terminal must not execute.
func terminalSafe(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		switch {
		case r == utf8.RuneError && size == 1:
			fmt.Fprintf(&b, `\x%02x`, s[i])
		case r < 0x80 && !unicode.IsGraphic(r):
			fmt.Fprintf(&b, `\x%02x`, r)
		case !unicode.IsGraphic(r):
			fmt.Fprintf(&b, `\u%04x`, r)
		default:
			b.WriteRune(r)
		}
		i += size
	}
	return b.String()
}

// lazyReader opens the engine on the first read only, so a run whose earlier
// checks fail never starts DuckDB, and waits for the sources to attach.
type lazyReader struct {
	cfg     *config.Config
	log     *slog.Logger
	timeout time.Duration

	engCfg config.EngineConfig // the engine configuration doctor actually used

	once sync.Once
	eng  *engine.Embedded
	err  error
}

func (r *lazyReader) ReadOne(ctx context.Context, source, schema, table string) error {
	r.once.Do(func() {
		r.engCfg, r.err = doctorEngineConfig(r.cfg.Engine)
		if r.err != nil {
			return
		}
		r.eng, r.err = engine.OpenEmbedded(ctx, r.engCfg, r.cfg.Sources, r.cfg.Secret, r.log, engine.Options{Name: "doctor"})
		if r.err != nil {
			return
		}
		deadline := time.NewTimer(r.timeout)
		defer deadline.Stop()
		tick := time.NewTicker(readyPollInterval)
		defer tick.Stop()
		for !r.eng.Ready() {
			select {
			case <-ctx.Done():
				r.err = ctx.Err()
				return
			case <-deadline.C:
				r.err = fmt.Errorf("sources did not attach within %s: %w", r.timeout, engine.ErrNotReady)
				return
			case <-tick.C:
			}
		}
	})
	if r.err != nil {
		return r.err
	}
	return doctor.EngineReader{E: r.eng}.ReadOne(ctx, source, schema, table)
}

func (r *lazyReader) close() {
	if r.eng != nil {
		_ = r.eng.Close()
	}
	if r.engCfg.TempDir != "" && r.engCfg.TempDir != r.cfg.Engine.TempDir {
		_ = os.RemoveAll(r.engCfg.TempDir)
	}
}

// doctorEngineConfig gives doctor's engine its own spill directory, next to
// the server's, and a small budget. Doctor may run beside a live server (in
// its container, or with the same /tmp volume): the server removes what it
// finds in its temp_dir when it starts, and a second engine with the server's memory limit could exceed the
// container's. One row is read per table, so 512MB is ample.
func doctorEngineConfig(c config.EngineConfig) (config.EngineConfig, error) {
	parent := filepath.Dir(c.TempDir)
	if c.TempDir == "" {
		parent = os.TempDir()
	}
	dir, err := os.MkdirTemp(parent, "ecluse-doctor-")
	if err != nil {
		if dir, err = os.MkdirTemp("", "ecluse-doctor-"); err != nil {
			return c, fmt.Errorf("doctor: temporary directory: %w", err)
		}
	}
	c.TempDir = dir
	c.MemoryLimit = "512MB"
	c.MaxTempSize = "1GB"
	c.MaxConnections = 1
	return c, nil
}
