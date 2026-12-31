package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/Samibgh/ecluse/internal/initwiz"
)

// stdin is the input of the interactive assistant.
var stdin io.Reader = os.Stdin

// stringList is a repeatable flag.
type stringList []string

func (l *stringList) String() string     { return strings.Join(*l, ",") }
func (l *stringList) Set(v string) error { *l = append(*l, v); return nil }

// cmdInit writes the configuration of a new installation; it asks for, and
// writes, no secret. 0 on success, 1 when writing fails, 2 on a usage error.
func cmdInit(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("init", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var a initwiz.Answers
	var prefixes stringList
	out := fs.String("out", "", "directory to write the files to (required, must exist)")
	force := fs.Bool("force", false, "overwrite existing files")
	nonInteractive := fs.Bool("non-interactive", false, "never ask: every answer comes from the flags")
	for _, f := range []struct {
		name, usage string
		dst         *string
	}{
		{"target", "compose or kubernetes", &a.Target},
		{"access", "public (Internet) or private (company network only)", &a.Access},
		{"public-url", "public https URL of Écluse", &a.PublicURL},
		{"tenant-id", "Entra tenant ID", &a.TenantID},
		{"ui-client-id", "client ID of the Entra UI app", &a.UIClientID},
		{"api-client-id", "client ID of the Entra API app", &a.APIClientID},
		{"group-consumer", "Entra group object ID for role consumer", &a.GroupConsumer},
		{"group-analyst", "Entra group object ID for role analyst", &a.GroupAnalyst},
		{"group-admin", "Entra group object ID for role admin", &a.GroupAdmin},
		{"workspace-url", "Databricks workspace URL", &a.WorkspaceURL},
		{"catalog", "Unity Catalog catalog", &a.Catalog},
		{"sp-client-id", "application ID of the Databricks service principal", &a.SPClientID},
		{"image", "pinned image (repo:vX.Y.Z@sha256:..., repo:vX.Y.Z or repo@sha256:...)", &a.Image},
		{"keyvault-cert-uri", "kubernetes: Key Vault certificate URI of the gateway, without version", &a.KeyVaultCertURI},
		{"tls-identity-client-id", "kubernetes: client ID of the managed identity that reads the certificate", &a.TLSIdentityClientID},
	} {
		fs.StringVar(f.dst, f.name, "", f.usage)
	}
	fs.Var(&prefixes, "prefix", "allowed abfss:// prefix (repeatable)")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	a.Prefixes = prefixes
	if *out == "" || fs.NArg() != 0 {
		_, _ = fmt.Fprintln(stderr, "init: --out DIR is required; usage: ecluse init --target compose|kubernetes --out DIR [--force] [--non-interactive] [--<answer> ...]")
		return 2
	}
	if bad := initwiz.Validate(a); len(bad) > 0 {
		_, _ = fmt.Fprintln(stderr, "init: invalid values:\n  "+strings.Join(bad, "\n  "))
		return 2
	}
	if *nonInteractive {
		if missing := initwiz.Missing(a); len(missing) > 0 {
			_, _ = fmt.Fprintln(stderr, "init: --non-interactive needs every answer; missing: --"+strings.Join(missing, ", --"))
			return 2
		}
	} else {
		var err error
		if a, err = initwiz.Ask(stdin, stdout, a); err != nil {
			_, _ = fmt.Fprintln(stderr, err)
			return 1
		}
	}
	written, err := initwiz.Write(*out, a, *force)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	for _, p := range written {
		_, _ = fmt.Fprintln(stdout, "wrote", p)
	}
	_, _ = fmt.Fprint(stdout, initwiz.NextSteps(a))
	return 0
}
