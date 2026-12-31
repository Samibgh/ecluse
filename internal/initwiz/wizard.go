// Package initwiz is the `ecluse init` assistant: it asks for the
// non-secret settings of an installation, validates their shape and writes
// ecluse.yaml, secrets.env.example (names only, empty secret values) and, for
// Kubernetes, kustomization.yaml with a pinned image. It never asks for nor
// writes a secret.
package initwiz

import (
	"bufio"
	"bytes"
	"embed"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"text/template"
)

// Answers are the settings of one installation. Prefixes are abfss:// roots.
type Answers struct {
	Target, Access, PublicURL, TenantID, UIClientID, APIClientID, GroupConsumer, GroupAnalyst, GroupAdmin string
	WorkspaceURL, Catalog, SPClientID, Image                                                              string
	// Kubernetes only: the Key Vault certificate of the gateway and the client
	// ID of the managed identity that syncs it.
	KeyVaultCertURI, TLSIdentityClientID string
	Prefixes                             []string
}

var (
	uuidRE   = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	prefixRE = regexp.MustCompile(`^abfss://[a-z0-9-]+@[a-z0-9]+\.dfs\.core\.windows\.net/([A-Za-z0-9._/-]*/)?$`)
	// dnsHostRE: a lowercase DNS name of two labels or more, no port; the last
	// label starts with a letter, so an IP address is refused.
	dnsHostRE = regexp.MustCompile(`^(?:[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z](?:[a-z0-9-]{0,61}[a-z0-9])?$`)
	catalogRE = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_-]{0,254}$`)
	// imageRE: registry/repository with a version tag, a sha256 digest, or both.
	vaultCertRE = regexp.MustCompile(`^https://[a-z0-9-]{3,24}\.vault\.azure\.net/certificates/[A-Za-z0-9-]{1,127}$`)
	imageRE     = regexp.MustCompile(`^([a-z0-9.-]+(?::[0-9]+)?/[a-z0-9._/-]+)(?::([A-Za-z0-9_][A-Za-z0-9_.-]{0,127}))?(?:@(sha256:[a-f0-9]{64}))?$`)
)

func validHTTPS(v string) error {
	u, err := url.Parse(v)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" ||
		strings.ContainsAny(v, "\"\\ ") {
		return errors.New("want an https URL with a host and no credentials, query or fragment")
	}
	return nil
}

// validSite is an https URL with a host only: Écluse is served at the root.
func validSite(v string) error {
	if err := validHTTPS(v); err != nil {
		return err
	}
	if u, _ := url.Parse(v); u.Path != "" && u.Path != "/" {
		return errors.New("want an https URL without a path, such as https://ecluse.example.com")
	}
	// The host is written into the Gateway hostname, the Caddy domain (.env)
	// and the Entra redirect URI.
	if u, _ := url.Parse(v); len(u.Host) > 253 || !dnsHostRE.MatchString(u.Host) {
		return errors.New("want a lowercase DNS name without a port, such as https://ecluse.example.com")
	}
	return nil
}

func validUUID(v string) error {
	if !uuidRE.MatchString(v) {
		return errors.New("want an ID such as 11111111-2222-3333-4444-555555555555")
	}
	return nil
}

// field is one question: its flag name (without --), prompt, validation and
// the Answers field it fills.
type field struct {
	flag, prompt string
	check        func(string) error
	get          func(*Answers) *string
	onlyFor      string // target, or "" for every target
	late         bool   // asked after the storage prefixes
}

var fields = []field{
	{"target", "Target (compose or kubernetes)", func(v string) error {
		if v != "compose" && v != "kubernetes" {
			return errors.New("want compose or kubernetes")
		}
		return nil
	}, func(a *Answers) *string { return &a.Target }, "", false},
	{"access", "Access: public (Internet) or private (company network only)", func(v string) error {
		if v != "public" && v != "private" {
			return errors.New("want public or private")
		}
		return nil
	}, func(a *Answers) *string { return &a.Access }, "", false},
	{"public-url", "URL of Écluse for its users (https://host, no path)", validSite, func(a *Answers) *string { return &a.PublicURL }, "", false},
	{"tenant-id", "Entra tenant ID", validUUID, func(a *Answers) *string { return &a.TenantID }, "", false},
	{"ui-client-id", "Client ID of the Entra UI app", validUUID, func(a *Answers) *string { return &a.UIClientID }, "", false},
	{"api-client-id", "Client ID of the Entra API app", validUUID, func(a *Answers) *string { return &a.APIClientID }, "", false},
	{"group-consumer", "Object ID of the Entra group for role consumer", validUUID, func(a *Answers) *string { return &a.GroupConsumer }, "", false},
	{"group-analyst", "Object ID of the Entra group for role analyst", validUUID, func(a *Answers) *string { return &a.GroupAnalyst }, "", false},
	{"group-admin", "Object ID of the Entra group for role admin", validUUID, func(a *Answers) *string { return &a.GroupAdmin }, "", false},
	{"workspace-url", "Databricks workspace URL (https://adb-....azuredatabricks.net)", validHTTPS, func(a *Answers) *string { return &a.WorkspaceURL }, "", false},
	{"catalog", "Unity Catalog catalog to publish", func(v string) error {
		if !catalogRE.MatchString(v) {
			return errors.New("want a catalog name: letters, digits, _ and -")
		}
		return nil
	}, func(a *Answers) *string { return &a.Catalog }, "", false},
	{"sp-client-id", "Application ID of the Databricks service principal", validUUID, func(a *Answers) *string { return &a.SPClientID }, "", false},
	{"image", "Écluse image, pinned (ghcr.io/samibgh/ecluse:vX.Y.Z@sha256:...)", func(v string) error {
		if m := imageRE.FindStringSubmatch(v); m == nil || (m[2] == "" && m[3] == "") || m[2] == "latest" {
			return errors.New("want registry/repository:version, @sha256:digest or :version@sha256:digest, never latest")
		}
		return nil
	}, func(a *Answers) *string { return &a.Image }, "", true},
	{"keyvault-cert-uri", "Key Vault certificate of the gateway (https://<vault>.vault.azure.net/certificates/<name>)", func(v string) error {
		if !vaultCertRE.MatchString(v) {
			return errors.New("want https://<vault>.vault.azure.net/certificates/<name>, without version")
		}
		return nil
	}, func(a *Answers) *string { return &a.KeyVaultCertURI }, "kubernetes", true},
	{"tls-identity-client-id", "Client ID of the managed identity that reads the certificate (Key Vault Secrets User)", validUUID,
		func(a *Answers) *string { return &a.TLSIdentityClientID }, "kubernetes", true},
}

const prefixPrompt = "Allowed storage prefix (abfss://<container>@<account>.dfs.core.windows.net/), empty line to finish"

func validPrefix(v string) error {
	if !prefixRE.MatchString(v) {
		return errors.New("want abfss://<container>@<account>.dfs.core.windows.net/ (ending with /)")
	}
	return nil
}

// applies reports whether f is asked for target t (target itself always).
func (f field) applies(t string) bool { return f.onlyFor == "" || f.onlyFor == t }

// normalize trims spaces and the trailing slash of URLs.
func normalize(f field, v string) string {
	v = strings.TrimSpace(v)
	if f.flag == "public-url" || f.flag == "workspace-url" || f.flag == "keyvault-cert-uri" {
		v = strings.TrimRight(v, "/")
	}
	return v
}

// Validate checks every non-empty answer and returns one message per bad
// field, naming its flag.
func Validate(a Answers) []string {
	var bad []string
	for _, f := range fields {
		if v := *f.get(&a); v != "" && f.applies(a.Target) {
			if err := f.check(normalize(f, v)); err != nil {
				bad = append(bad, fmt.Sprintf("--%s: %v", f.flag, err))
			}
		}
	}
	for _, p := range a.Prefixes {
		if err := validPrefix(p); err != nil {
			bad = append(bad, fmt.Sprintf("--prefix %q: %v", p, err))
		}
	}
	return bad
}

// Missing returns the flag names of the empty answers, in question order.
func Missing(a Answers) []string {
	var m []string
	for _, late := range []bool{false, true} {
		if late && len(a.Prefixes) == 0 {
			m = append(m, "prefix")
		}
		for _, f := range fields {
			if f.late == late && *f.get(&a) == "" && (f.applies(a.Target) || a.Target == "") {
				m = append(m, f.flag)
			}
		}
	}
	return m
}

// Ask asks for every answer missing from preset, re-asking a question until
// its answer is valid. Preset values are kept as given (normalized).
func Ask(in io.Reader, out io.Writer, preset Answers) (Answers, error) {
	a := preset
	sc := bufio.NewScanner(in)
	read := func(prompt string) (string, error) {
		_, _ = fmt.Fprintf(out, "%s: ", prompt)
		if !sc.Scan() {
			if err := sc.Err(); err != nil {
				return "", err
			}
			return "", errors.New("init: input ended before every question was answered")
		}
		return strings.TrimSpace(sc.Text()), nil
	}
	ask := func(f field) error {
		p := f.get(&a)
		if *p != "" {
			*p = normalize(f, *p)
			return nil
		}
		for {
			v, err := read(f.prompt)
			if err != nil {
				return err
			}
			v = normalize(f, v)
			if err := f.check(v); err != nil {
				_, _ = fmt.Fprintf(out, "  invalid: %v\n", err)
				continue
			}
			*p = v
			return nil
		}
	}
	for _, f := range fields {
		if f.late {
			continue
		}
		if err := ask(f); err != nil {
			return a, err
		}
	}
	for len(a.Prefixes) == 0 {
		for {
			v, err := read(prefixPrompt)
			if err != nil {
				return a, err
			}
			if v == "" {
				if len(a.Prefixes) == 0 {
					_, _ = fmt.Fprintln(out, "  at least one prefix is needed")
					continue
				}
				break
			}
			if err := validPrefix(v); err != nil {
				_, _ = fmt.Fprintf(out, "  invalid: %v\n", err)
				continue
			}
			a.Prefixes = append(a.Prefixes, v)
		}
	}
	for _, f := range fields {
		if f.late && f.applies(a.Target) {
			if err := ask(f); err != nil {
				return a, err
			}
		}
	}
	return a, nil
}

//go:embed templates/*.tmpl
var templateFS embed.FS

var tmpl = template.Must(template.ParseFS(templateFS, "templates/*.tmpl"))

// files returns the output files of a target, in write order.
func files(target string) []string {
	if target == "kubernetes" {
		return []string{"ecluse.yaml", "secrets.env.example", "kustomization.yaml", "gateway.yaml"}
	}
	return []string{"ecluse.yaml", "secrets.env.example", ".env"}
}

type view struct {
	Answers
	ImageName, ImageTag, ImageDigest string
	// PullSecret: the image is neither the official public image nor in an Azure Container Registry (pulled by
	// the cluster's kubelet identity once attached), so the pod needs the ecluse-pull secret.
	PullSecret bool
	// Host is the host of PublicURL; TLSMode the compose kit's Caddy mode.
	Host, TLSMode string
}

func render(a Answers) (map[string][]byte, error) {
	if missing := Missing(a); len(missing) > 0 {
		return nil, fmt.Errorf("init: missing answers: %s", strings.Join(missing, ", "))
	}
	if bad := Validate(a); len(bad) > 0 {
		return nil, fmt.Errorf("init: invalid answers: %s", strings.Join(bad, "; "))
	}
	v := view{Answers: a, TLSMode: "public"}
	if a.Access == "private" {
		v.TLSMode = "company"
	}
	if u, err := url.Parse(a.PublicURL); err == nil {
		v.Host = u.Host
	}
	if m := imageRE.FindStringSubmatch(a.Image); m != nil {
		v.ImageName, v.ImageTag, v.ImageDigest = m[1], m[2], m[3]
		v.PullSecret = needsPullSecret(m[1])
	}
	out := map[string][]byte{}
	for _, name := range files(a.Target) {
		var b bytes.Buffer
		tname := name + ".tmpl"
		if name == ".env" {
			tname = "dotenv.tmpl" // no dot file among the embedded templates
		}
		if err := tmpl.ExecuteTemplate(&b, tname, v); err != nil {
			return nil, fmt.Errorf("init: render %s: %w", name, err)
		}
		out[name] = b.Bytes()
	}
	return out, nil
}

// renameFile is os.Rename; tests replace it to fail one rename.
var renameFile = os.Rename

// Write renders the files into dir and returns the paths written. Without
// force it writes nothing when a target file exists: each name is reserved
// with an exclusive create, so a file appearing after the check is never
// replaced. Every file is written and synced as a temporary file in dir
// first; with force, the files it replaces are kept aside until the end.
// If any step fails, the directory is put back as it was: the new files and
// reservations are removed and the previous files restored.
func Write(dir string, a Answers, force bool) ([]string, error) {
	content, err := render(a)
	if err != nil {
		return nil, err
	}
	st, err := os.Stat(dir)
	if err != nil || !st.IsDir() {
		return nil, fmt.Errorf("init: output directory %s does not exist", dir)
	}
	names := files(a.Target)
	if !force {
		var exist []string
		for _, n := range names {
			if _, err := os.Lstat(filepath.Join(dir, n)); err == nil {
				exist = append(exist, n)
			}
		}
		if len(exist) > 0 {
			return nil, fmt.Errorf("init: %s already exist(s) in %s: nothing written (use --force to overwrite)", strings.Join(exist, ", "), dir)
		}
	}
	w := &writer{dir: dir}
	written, err := w.write(names, content, force)
	if err != nil {
		w.rollback()
		return nil, err
	}
	w.commit()
	return written, nil
}

// writer keeps what Write changed in dir, to undo it.
type writer struct {
	dir      string
	temps    []string          // temporary files not yet renamed into place
	placed   []string          // final paths now holding a new file or a reservation
	backups  map[string]string // final path -> the previous file, kept aside (force)
	reserved map[string]bool   // final path reserved by Write (no previous file)
}

func (w *writer) write(names []string, content map[string][]byte, force bool) ([]string, error) {
	w.backups, w.reserved = map[string]string{}, map[string]bool{}
	temps := make([]string, len(names))
	for i, n := range names {
		t, err := w.temp(content[n])
		if err != nil {
			if errors.Is(err, os.ErrPermission) {
				return nil, fmt.Errorf("init: cannot write in %s (with docker run, add --user \"$(id -u):$(id -g)\" so the container may write to the mounted directory): %w", w.dir, err)
			}
			return nil, fmt.Errorf("init: writing %s: %w", n, err)
		}
		temps[i] = t
	}
	for _, n := range names {
		p := filepath.Join(w.dir, n)
		if force {
			if _, err := os.Lstat(p); err == nil {
				b, err := w.temp(nil)
				if err != nil {
					return nil, fmt.Errorf("init: keeping %s aside: %w", n, err)
				}
				if err := renameFile(p, b); err != nil {
					_ = os.Remove(b)
					return nil, fmt.Errorf("init: keeping %s aside: %w", n, err)
				}
				w.backups[p] = b
				w.removeTemp(b)
				continue
			}
		}
		f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			if errors.Is(err, os.ErrExist) {
				return nil, fmt.Errorf("init: %s appeared in %s while writing: nothing written (use --force to overwrite)", n, w.dir)
			}
			return nil, fmt.Errorf("init: reserving %s: %w", n, err)
		}
		_ = f.Close()
		w.reserved[p] = true
		w.placed = append(w.placed, p)
	}
	var written []string
	for i, n := range names {
		p := filepath.Join(w.dir, n)
		if err := renameFile(temps[i], p); err != nil {
			return nil, fmt.Errorf("init: renaming %s: %w", n, err)
		}
		w.removeTemp(temps[i])
		if !w.reserved[p] {
			w.placed = append(w.placed, p)
		}
		written = append(written, p)
	}
	syncDir(w.dir)
	return written, nil
}

// temp writes b to a new synced temporary file in dir, mode 0644.
func (w *writer) temp(b []byte) (string, error) {
	f, err := os.CreateTemp(w.dir, ".ecluse-init-*")
	if err != nil {
		return "", err
	}
	w.temps = append(w.temps, f.Name())
	_, err = f.Write(b)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(f.Name(), 0o644)
	}
	return f.Name(), err
}

func (w *writer) removeTemp(name string) {
	for i, t := range w.temps {
		if t == name {
			w.temps = append(w.temps[:i], w.temps[i+1:]...)
			return
		}
	}
}

// rollback removes the new files, reservations and temporary files, and puts
// the previous files back.
func (w *writer) rollback() {
	for _, t := range w.temps {
		_ = os.Remove(t)
	}
	for _, p := range w.placed {
		_ = os.Remove(p)
	}
	for p, b := range w.backups {
		_ = os.Rename(b, p)
	}
	syncDir(w.dir)
}

// commit drops the previous files kept aside.
func (w *writer) commit() {
	for _, b := range w.backups {
		_ = os.Remove(b)
	}
	syncDir(w.dir)
}

// syncDir makes the renames in dir durable; not every platform can sync a
// directory, so a failure is ignored.
func syncDir(dir string) {
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
}

// publicImage is the official image, public on GHCR: it is pulled without credentials.
const publicImage = "ghcr.io/samibgh/ecluse"

// needsPullSecret: an image outside an Azure Container Registry (which the cluster pulls from with its kubelet
// identity once attached) and other than the official public image needs the ecluse-pull image pull secret.
func needsPullSecret(name string) bool {
	if name == publicImage {
		return false
	}
	registry, _, _ := strings.Cut(name, "/")
	host, _, _ := strings.Cut(registry, ":")
	return !strings.HasSuffix(host, ".azurecr.io")
}

// NextSteps is what remains to do outside Écluse.
func NextSteps(a Answers) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Next steps:\n")
	fmt.Fprintf(&b, "1. On the Entra UI app (%s), add the web redirect URI: %s/auth/callback\n", a.UIClientID, a.PublicURL)
	fmt.Fprintf(&b, "2. Copy secrets.env.example to secrets.env and fill ECLUSE_SESSION_SECRET (openssl rand -base64 48),\n")
	fmt.Fprintf(&b, "   ECLUSE_OIDC_CLIENT_SECRET and UC_CLIENT_SECRET. Never commit secrets.env.\n")
	fmt.Fprintf(&b, "3. Check everything: ecluse doctor --config ecluse.yaml (with the secrets in the environment)\n")
	switch {
	case a.Target == "kubernetes":
		fmt.Fprintf(&b, "4. Federate the identity %s with the subject system:serviceaccount:ecluse-gateway:ecluse-gateway-tls\n", a.TLSIdentityClientID)
		fmt.Fprintf(&b, "   and give it Key Vault Secrets User on the vault of %s.\n", a.KeyVaultCertURI)
		n := 5
		if m := imageRE.FindStringSubmatch(a.Image); m != nil && needsPullSecret(m[1]) {
			registry, _, _ := strings.Cut(m[1], "/")
			fmt.Fprintf(&b, "5. Create the image pull secret (a read-only token for %s, typed so that it stays out of the shell history):\n", registry)
			fmt.Fprintf(&b, "   kubectl create namespace ecluse; kubectl -n ecluse create secret docker-registry ecluse-pull \\\n")
			fmt.Fprintf(&b, "     --docker-server=%s --docker-username=<user> --docker-password=\"$(read -rsp 'Token: ' t; echo \"$t\")\"\n", registry)
			n = 6
		}
		fmt.Fprintf(&b, "%d. Put your endpoint .sql files in endpoints/ and list them in kustomization.yaml, then: kubectl apply -k .\n", n)
	case a.Access == "private":
		fmt.Fprintf(&b, "4. Put your certificate for %s in certs/tls.crt and certs/tls.key (company PKI), your endpoint .sql files\n", a.PublicURL)
		fmt.Fprintf(&b, "   in endpoints/, then: docker compose up -d\n")
	default:
		fmt.Fprintf(&b, "4. Point the DNS name of %s to this VM (ports 80 and 443 open), put your endpoint .sql files in endpoints/,\n", a.PublicURL)
		fmt.Fprintf(&b, "   then: docker compose up -d\n")
	}
	if a.Access == "private" {
		fmt.Fprintf(&b, "   Private access: resolve %s to the private IP in your company DNS; users reach it over the company network.\n", a.PublicURL)
	}
	fmt.Fprintf(&b, "Guide: docs/installation.md\n")
	return b.String()
}
