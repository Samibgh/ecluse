package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/Samibgh/ecluse/internal/config"
	"github.com/Samibgh/ecluse/internal/store"
)

var validRoles = map[string]bool{"consumer": true, "analyst": true, "admin": true}

func cmdKeys(ctx context.Context, args []string, stdout, stderr io.Writer, getenv func(string) string) int {
	if len(args) == 0 {
		_, _ = fmt.Fprint(stderr, "usage: ecluse keys create|list|revoke ... --config FILE\n")
		return 2
	}
	fs := flag.NewFlagSet("keys "+args[0], flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgPath := fs.String("config", "ecluse.yaml", "path to the configuration file")
	var name, roles *string
	var expires *time.Duration
	if args[0] == "create" {
		name = fs.String("name", "", "key name (required)")
		roles = fs.String("roles", "", "comma-separated roles: consumer, analyst, admin (required)")
		expires = fs.Duration("expires", 0, "key lifetime, e.g. 720h (default: never)")
	} else if args[0] != "list" && args[0] != "revoke" {
		_, _ = fmt.Fprintf(stderr, "unknown keys command %q\n", args[0])
		return 2
	}
	rest := args[1:]
	var id string
	if args[0] == "revoke" {
		// Accept the ID before or after the flags.
		if len(rest) > 0 && !strings.HasPrefix(rest[0], "-") {
			id, rest = rest[0], rest[1:]
		}
	}
	if err := fs.Parse(rest); err != nil {
		if err == flag.ErrHelp {
			return 0
		}
		return 2
	}
	if args[0] == "revoke" && id == "" && fs.NArg() == 1 {
		id = fs.Arg(0)
	} else if fs.NArg() != 0 {
		_, _ = fmt.Fprintln(stderr, "unexpected arguments:", strings.Join(fs.Args(), " "))
		return 2
	}

	var ts *time.Time
	var roleList []string
	switch args[0] {
	case "create":
		if *name == "" {
			_, _ = fmt.Fprintln(stderr, "--name is required")
			return 2
		}
		for _, r := range strings.Split(*roles, ",") {
			r = strings.TrimSpace(r)
			if !validRoles[r] {
				_, _ = fmt.Fprintf(stderr, "--roles: invalid role %q (want consumer, analyst or admin)\n", r)
				return 2
			}
			roleList = append(roleList, r)
		}
		if *expires < 0 {
			_, _ = fmt.Fprintln(stderr, "--expires must be positive")
			return 2
		}
		if *expires > 0 {
			t := time.Now().Add(*expires).UTC()
			ts = &t
		}
	case "revoke":
		if id == "" {
			_, _ = fmt.Fprintln(stderr, "usage: ecluse keys revoke ID --config FILE")
			return 2
		}
	}

	cfg, err := config.Load(*cfgPath, getenv)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "error:", err)
		return 1
	}
	st, err := store.OpenSQLite(cfg.Store.Path)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "error:", err)
		return 1
	}
	defer func() { _ = st.Close() }()

	fail := func(err error) int {
		_, _ = fmt.Fprintln(stderr, "error:", err)
		return 1
	}
	audit := func(action, target string) error {
		return st.RecordAudit(ctx, store.AuditEvent{At: time.Now().UTC(), Actor: "cli", Action: action, Target: target})
	}
	switch args[0] {
	case "create":
		plain, key, err := st.CreateAPIKey(ctx, *name, roleList, ts)
		if err != nil {
			return fail(err)
		}
		if err := audit("key.create", key.ID); err != nil {
			return fail(err)
		}
		_, _ = fmt.Fprintf(stderr, "created key %s (%s); the key is shown once on stdout\n", key.ID, key.Name)
		_, _ = fmt.Fprintln(stdout, plain)
	case "list":
		keys, err := st.ListAPIKeys(ctx)
		if err != nil {
			return fail(err)
		}
		w := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
		_, _ = fmt.Fprintln(w, "ID\tNAME\tPREFIX\tROLES\tCREATED\tEXPIRES\tREVOKED\tLAST USED")
		for _, k := range keys {
			_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", k.ID, k.Name, k.Prefix,
				strings.Join(k.Roles, ","), fmtTime(&k.CreatedAt), fmtTime(k.ExpiresAt), fmtTime(k.RevokedAt), fmtTime(k.LastUsedAt))
		}
		_ = w.Flush()
	case "revoke":
		if err := st.RevokeAPIKey(ctx, id); err != nil {
			return fail(err)
		}
		if err := audit("key.revoke", id); err != nil {
			return fail(err)
		}
		_, _ = fmt.Fprintf(stdout, "revoked key %s\n", id)
	}
	return 0
}

func fmtTime(t *time.Time) string {
	if t == nil {
		return "-"
	}
	return t.UTC().Format(time.RFC3339)
}
