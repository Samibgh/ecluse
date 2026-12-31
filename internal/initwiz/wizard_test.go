package initwiz

import (
	"bufio"
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/Samibgh/ecluse/internal/config"
	"gopkg.in/yaml.v3"
)

const (
	tenant = "11111111-2222-3333-4444-555555555555"
	uiID   = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	apiID  = "aaaaaaaa-bbbb-cccc-dddd-ffffffffffff"
	gCons  = "c0000000-0000-0000-0000-000000000001"
	gAnal  = "c0000000-0000-0000-0000-000000000002"
	gAdm   = "c0000000-0000-0000-0000-000000000003"
	spID   = "d0000000-0000-0000-0000-000000000004"
)

func full(target string) Answers {
	a := Answers{
		Target: target, PublicURL: "https://ecluse.example.com", TenantID: tenant, UIClientID: uiID, APIClientID: apiID,
		GroupConsumer: gCons, GroupAnalyst: gAnal, GroupAdmin: gAdm,
		WorkspaceURL: "https://adb-123.4.azuredatabricks.net", Catalog: "main", SPClientID: spID,
		Prefixes: []string{"abfss://tables@acc.dfs.core.windows.net/"},
		Access:   "public", Image: "ghcr.io/samibgh/ecluse:v0.1.0",
	}
	if target == "kubernetes" {
		a.KeyVaultCertURI = "https://kv-ecluse.vault.azure.net/certificates/ecluse-tls"
		a.TLSIdentityClientID = "e0000000-0000-0000-0000-000000000005"
	}
	return a
}

func TestAskRepromptsInvalidURL(t *testing.T) {
	preset := full("compose")
	preset.PublicURL = ""
	var out bytes.Buffer
	in := strings.NewReader("http://insecure.example.com\nnot a url\nhttps://ecluse.example.com/\n")
	a, err := Ask(in, &out, preset)
	if err != nil {
		t.Fatalf("Ask: %v (output %q)", err, out.String())
	}
	if a.PublicURL != "https://ecluse.example.com" {
		t.Fatalf("PublicURL = %q", a.PublicURL)
	}
	if n := strings.Count(out.String(), "URL of Écluse"); n != 3 {
		t.Fatalf("asked %d times, want 3 (output %q)", n, out.String())
	}
}

func TestAskOnlyMissingAndPrefixes(t *testing.T) {
	preset := full("compose")
	preset.Prefixes = nil
	preset.Catalog = ""
	in := strings.NewReader("sales\nabfss://bad\nabfss://a@acc.dfs.core.windows.net/\nabfss://b@acc.dfs.core.windows.net/x/\n\n")
	var out bytes.Buffer
	a, err := Ask(in, &out, preset)
	if err != nil {
		t.Fatal(err)
	}
	if a.Catalog != "sales" || len(a.Prefixes) != 2 || a.Prefixes[1] != "abfss://b@acc.dfs.core.windows.net/x/" {
		t.Fatalf("answers %+v", a)
	}
	if strings.Contains(out.String(), "Tenant") {
		t.Fatalf("asked a preset question: %q", out.String())
	}
}

func TestAskEOFFails(t *testing.T) {
	preset := full("compose")
	preset.TenantID = ""
	if _, err := Ask(strings.NewReader("not-a-uuid\n"), &bytes.Buffer{}, preset); err == nil {
		t.Fatal("Ask succeeded at end of input")
	}
}

func TestAskRejectsLatestImage(t *testing.T) {
	preset := full("kubernetes")
	preset.Image = ""
	var out bytes.Buffer
	a, err := Ask(strings.NewReader("ghcr.io/samibgh/ecluse:latest\nghcr.io/samibgh/ecluse\nghcr.io/samibgh/ecluse:v0.2.0\n"), &out, preset)
	if err != nil || a.Image != "ghcr.io/samibgh/ecluse:v0.2.0" {
		t.Fatalf("Image = %q, err %v", a.Image, err)
	}
}

func listDir(t *testing.T, dir string) []string {
	t.Helper()
	es, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var n []string
	for _, e := range es {
		n = append(n, e.Name())
	}
	sort.Strings(n)
	return n
}

func TestWriteFiles(t *testing.T) {
	dir := t.TempDir()
	files, err := Write(dir, full("kubernetes"), false)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(listDir(t, dir), ","); got != "ecluse.yaml,gateway.yaml,kustomization.yaml,secrets.env.example" || len(files) != 4 {
		t.Fatalf("dir = %s, files %v", got, files)
	}
	dir2 := t.TempDir()
	if _, err := Write(dir2, full("compose"), false); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(listDir(t, dir2), ","); got != ".env,ecluse.yaml,secrets.env.example" {
		t.Fatalf("compose dir = %s", got)
	}
}

func TestWriteRefusesExistingWithoutForce(t *testing.T) {
	dir := t.TempDir()
	existing := filepath.Join(dir, "secrets.env.example")
	if err := os.WriteFile(existing, []byte("mine"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := Write(dir, full("compose"), false)
	if err == nil || !strings.Contains(err.Error(), "secrets.env.example") {
		t.Fatalf("err = %v, want refusal naming the existing file", err)
	}
	if got := strings.Join(listDir(t, dir), ","); got != "secrets.env.example" {
		t.Fatalf("dir = %s, want nothing new", got)
	}
	if b, _ := os.ReadFile(existing); string(b) != "mine" {
		t.Fatal("existing file modified")
	}
	if _, err := Write(dir, full("compose"), true); err != nil {
		t.Fatalf("with force: %v", err)
	}
	if b, _ := os.ReadFile(existing); string(b) == "mine" {
		t.Fatal("force did not overwrite")
	}
}

func TestWriteUnwritableDirLeavesNothing(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	if _, err := Write(dir, full("kubernetes"), false); err == nil || !strings.Contains(err.Error(), "--user") {
		t.Fatalf("err = %v, want a failure hinting at docker run --user", err)
	}
	if n := listDir(t, dir); len(n) != 0 {
		t.Fatalf("files left: %v", n)
	}
	if _, err := Write(filepath.Join(dir, "absent"), full("compose"), false); err == nil {
		t.Fatal("Write succeeded in a missing directory")
	}
}

func TestGeneratedConfigLoads(t *testing.T) {
	for _, target := range []string{"compose", "kubernetes"} {
		dir := t.TempDir()
		if _, err := Write(dir, full(target), false); err != nil {
			t.Fatal(err)
		}
		cfg, err := config.Load(filepath.Join(dir, "ecluse.yaml"), func(string) string { return "" })
		if err != nil {
			t.Fatalf("%s: config.Load: %v", target, err)
		}
		if cfg.Dev || cfg.Auth.OIDC.Issuer != "https://login.microsoftonline.com/"+tenant+"/v2.0" ||
			cfg.Server.PublicURL != "https://ecluse.example.com" || cfg.Auth.Roles["admin"][0] != gAdm ||
			len(cfg.Sources) != 1 || cfg.Sources[0].Catalog != "main" || cfg.Sources[0].OAuth.Scope != "unity-catalog" {
			t.Fatalf("%s: unexpected config %+v", target, cfg)
		}
	}
}

func TestNoSecretInOutputs(t *testing.T) {
	dir := t.TempDir()
	if _, err := Write(dir, full("kubernetes"), false); err != nil {
		t.Fatal(err)
	}
	assign := regexp.MustCompile(`^([A-Z0-9_]+)=(.*)$`)
	b, err := os.ReadFile(filepath.Join(dir, "secrets.env.example"))
	if err != nil {
		t.Fatal(err)
	}
	sc := bufio.NewScanner(bytes.NewReader(b))
	seen := 0
	for sc.Scan() {
		m := assign.FindStringSubmatch(sc.Text())
		if m == nil {
			continue
		}
		seen++
		if strings.HasSuffix(m[1], "_SECRET") && m[2] != "" {
			t.Fatalf("secret %s has a value in secrets.env.example", m[1])
		}
	}
	if seen < 4 {
		t.Fatalf("only %d variables in secrets.env.example", seen)
	}
	for _, f := range []string{"ecluse.yaml", "kustomization.yaml"} {
		b, _ := os.ReadFile(filepath.Join(dir, f))
		if regexp.MustCompile(`(?m)_SECRET=\S`).Match(b) {
			t.Fatalf("%s holds a secret value", f)
		}
	}
}

func TestKubernetesTargetPinsImage(t *testing.T) {
	dir := t.TempDir()
	a := full("kubernetes")
	if _, err := Write(dir, a, false); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "kustomization.yaml"))
	s := string(b)
	if !strings.Contains(s, "newName: ghcr.io/samibgh/ecluse") || !strings.Contains(s, "newTag: v0.1.0") || strings.Contains(s, "latest") {
		t.Fatalf("kustomization.yaml does not pin the image:\n%s", s)
	}
	dir2 := t.TempDir()
	a.Image = "ghcr.io/samibgh/ecluse@sha256:" + strings.Repeat("ab", 32)
	if _, err := Write(dir2, a, false); err != nil {
		t.Fatal(err)
	}
	b, _ = os.ReadFile(filepath.Join(dir2, "kustomization.yaml"))
	if !strings.Contains(string(b), "digest: sha256:"+strings.Repeat("ab", 32)) {
		t.Fatalf("digest not pinned:\n%s", b)
	}
}

func TestMissing(t *testing.T) {
	a := full("kubernetes")
	a.Catalog, a.Image, a.Prefixes, a.KeyVaultCertURI = "", "", nil, ""
	if got := strings.Join(Missing(a), ","); got != "catalog,prefix,image,keyvault-cert-uri" {
		t.Fatalf("Missing = %s", got)
	}
	if m := Missing(full("compose")); len(m) != 0 {
		t.Fatalf("Missing(full) = %v", m)
	}
}

func TestNextStepsNamesRedirectURI(t *testing.T) {
	s := NextSteps(full("compose"))
	if !strings.Contains(s, "https://ecluse.example.com/auth/callback") || !strings.Contains(s, "ecluse doctor") {
		t.Fatalf("NextSteps = %q", s)
	}
}

func read(t *testing.T, dir, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestComposeEnvPublicAndPrivate(t *testing.T) {
	dir := t.TempDir()
	if _, err := Write(dir, full("compose"), false); err != nil {
		t.Fatal(err)
	}
	env := read(t, dir, ".env")
	for _, want := range []string{"ECLUSE_IMAGE=ghcr.io/samibgh/ecluse:v0.1.0\n", "ECLUSE_DOMAIN=ecluse.example.com\n", "ECLUSE_TLS_MODE=public\n"} {
		if !strings.Contains(env, want) {
			t.Fatalf(".env lacks %q:\n%s", want, env)
		}
	}
	a := full("compose")
	a.Access = "private"
	dir2 := t.TempDir()
	if _, err := Write(dir2, a, false); err != nil {
		t.Fatal(err)
	}
	if env := read(t, dir2, ".env"); !strings.Contains(env, "ECLUSE_TLS_MODE=company\n") {
		t.Fatalf("private compose .env:\n%s", env)
	}
}

func TestKubernetesGatewayPublicAndPrivate(t *testing.T) {
	dir := t.TempDir()
	if _, err := Write(dir, full("kubernetes"), false); err != nil {
		t.Fatal(err)
	}
	gw := read(t, dir, "gateway.yaml")
	for _, want := range []string{"gatewayClassName: approuting-istio", "hostname: ecluse.example.com",
		"kubernetes.azure.com/tls-cert-keyvault-uri: https://kv-ecluse.vault.azure.net/certificates/ecluse-tls",
		"azure.workload.identity/client-id: e0000000-0000-0000-0000-000000000005", "value: /metrics", "value: /healthz", "value: /readyz"} {
		if !strings.Contains(gw, want) {
			t.Fatalf("gateway.yaml lacks %q:\n%s", want, gw)
		}
	}
	if strings.Contains(gw, "azure-load-balancer-internal") {
		t.Fatal("public gateway asks for an internal load balancer")
	}
	if k := read(t, dir, "kustomization.yaml"); !strings.Contains(k, "- gateway.yaml") {
		t.Fatalf("kustomization.yaml does not list gateway.yaml:\n%s", k)
	}
	a := full("kubernetes")
	a.Access = "private"
	dir2 := t.TempDir()
	if _, err := Write(dir2, a, false); err != nil {
		t.Fatal(err)
	}
	if gw := read(t, dir2, "gateway.yaml"); !strings.Contains(gw, `service.beta.kubernetes.io/azure-load-balancer-internal: "true"`) {
		t.Fatalf("private gateway lacks the internal load balancer annotation:\n%s", gw)
	}
}

func TestValidateRejectsPathAndBadVaultURI(t *testing.T) {
	a := full("kubernetes")
	a.PublicURL = "https://ecluse.example.com/sub"
	a.KeyVaultCertURI = "https://evil.example.com/certificates/x"
	a.Access = "open"
	bad := strings.Join(Validate(a), "\n")
	for _, want := range []string{"--public-url", "--keyvault-cert-uri", "--access"} {
		if !strings.Contains(bad, want) {
			t.Fatalf("Validate = %s, want %s refused", bad, want)
		}
	}
}

func TestImageVersionAndDigest(t *testing.T) {
	d := strings.Repeat("cd", 32)
	ref := "ghcr.io/samibgh/ecluse:v0.1.0@sha256:" + d
	a := full("kubernetes")
	a.Image = ref
	dir := t.TempDir()
	if _, err := Write(dir, a, false); err != nil {
		t.Fatalf("version@digest refused: %v", err)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "kustomization.yaml"))
	if s := string(b); !strings.Contains(s, "newTag: v0.1.0") || !strings.Contains(s, "digest: sha256:"+d) {
		t.Fatalf("kustomization.yaml does not pin version and digest:\n%s", s)
	}
	c := full("compose")
	c.Image = ref
	dir2 := t.TempDir()
	if _, err := Write(dir2, c, false); err != nil {
		t.Fatalf("compose: version@digest refused: %v", err)
	}
	b, _ = os.ReadFile(filepath.Join(dir2, ".env"))
	if !strings.Contains(string(b), "ECLUSE_IMAGE="+ref+"\n") {
		t.Fatalf(".env does not pin the full reference:\n%s", b)
	}
	a.Image = "ghcr.io/samibgh/ecluse:latest@sha256:" + d
	if bad := Validate(a); len(bad) == 0 {
		t.Fatal("latest@digest accepted")
	}
}

func TestNextStepsKubernetesGatewayNamespaceAndPullSecret(t *testing.T) {
	a := full("kubernetes")
	s := NextSteps(a)
	if !strings.Contains(s, "system:serviceaccount:ecluse-gateway:ecluse-gateway-tls") {
		t.Fatalf("federation subject missing:\n%s", s)
	}
	if strings.Contains(s, "ecluse-pull") {
		t.Fatalf("official public image: no pull secret expected:\n%s", s)
	}
	a.Image = "registry.example.com/mirror/ecluse:v0.1.0"
	if s := NextSteps(a); !strings.Contains(s, "create secret docker-registry ecluse-pull") {
		t.Fatalf("other registry: pull secret step missing:\n%s", s)
	}
	a.Image = "ecluseacr.azurecr.io/ecluse:v0.1.0"
	if s := NextSteps(a); strings.Contains(s, "ecluse-pull") {
		t.Fatalf("ACR image: no pull secret expected:\n%s", s)
	}
}

// The host of public_url goes into the Gateway hostname, the Caddy domain in
// .env and the Entra redirect URI: only a lowercase DNS name is accepted.
func TestValidateRejectsNonDNSPublicHost(t *testing.T) {
	for _, u := range []string{
		"https://ecluse.example.com:8443", "https://Ecluse.Example.com", "https://ecluse.example.com:",
		"https://ecl$use.example.com", "https://ecl%41use.example.com", "https://ecl'use.example.com",
		"https://ecl_use.example.com", "https://-ecluse.example.com", "https://ecluse-.example.com",
		"https://ecluse..example.com", "https://ecluse", "https://10.0.0.4", "https://[::1]",
		"https://" + strings.Repeat("a", 64) + ".example.com", "https://xn--.example.com.",
	} {
		a := full("compose")
		a.PublicURL = u
		if bad := strings.Join(Validate(a), "\n"); !strings.Contains(bad, "--public-url") {
			t.Errorf("public URL %q accepted", u)
		}
	}
	for _, u := range []string{"https://ecluse.example.com", "https://ecluse.example.com/", "https://data-1.corp.local", "https://xn--cluse-gra.example.fr"} {
		a := full("kubernetes")
		a.PublicURL = u
		if bad := Validate(a); len(bad) != 0 {
			t.Errorf("public URL %q refused: %v", u, bad)
		}
	}
}

// Plain HTTP on port 80 only redirects to HTTPS: the http listener takes
// routes from its own namespace, where one route answers 301 to https; the
// Écluse route is attached to the https listener alone.
func TestGatewayRedirectsHTTPToHTTPS(t *testing.T) {
	for _, access := range []string{"public", "private"} {
		a := full("kubernetes")
		a.Access = access
		dir := t.TempDir()
		if _, err := Write(dir, a, false); err != nil {
			t.Fatal(err)
		}
		type parent struct {
			Name, Namespace string
			SectionName     string `yaml:"sectionName"`
		}
		type doc struct {
			Kind     string
			Metadata struct{ Name, Namespace string }
			Spec     struct {
				Listeners []struct {
					Name, Hostname, Protocol string
					Port                     int
					AllowedRoutes            struct {
						Namespaces struct{ From string }
					} `yaml:"allowedRoutes"`
				}
				ParentRefs []parent `yaml:"parentRefs"`
				Hostnames  []string
				Rules      []struct {
					Filters []struct {
						Type            string
						RequestRedirect struct {
							Scheme     string
							StatusCode int `yaml:"statusCode"`
						} `yaml:"requestRedirect"`
					}
					BackendRefs []any `yaml:"backendRefs"`
				}
			}
		}
		dec := yaml.NewDecoder(strings.NewReader(read(t, dir, "gateway.yaml")))
		byName := map[string]doc{}
		for {
			var d doc
			if err := dec.Decode(&d); err != nil {
				break
			}
			byName[d.Kind+"/"+d.Metadata.Name] = d
		}
		gw := byName["Gateway/ecluse"]
		lis := map[string]string{}
		for _, l := range gw.Spec.Listeners {
			if l.Hostname != "ecluse.example.com" {
				t.Fatalf("%s: listener %s hostname %q", access, l.Name, l.Hostname)
			}
			lis[l.Name] = fmt.Sprintf("%s/%d/%s", l.Protocol, l.Port, l.AllowedRoutes.Namespaces.From)
		}
		if lis["https"] != "HTTPS/443/Selector" || lis["http"] != "HTTP/80/Same" || len(lis) != 2 {
			t.Fatalf("%s: listeners %v", access, lis)
		}
		if p := byName["HTTPRoute/ecluse"].Spec.ParentRefs; len(p) != 1 || p[0].SectionName != "https" {
			t.Fatalf("%s: Écluse route parents %v, want the https listener only", access, p)
		}
		r := byName["HTTPRoute/ecluse-https-redirect"]
		if r.Metadata.Namespace != "ecluse-gateway" || len(r.Spec.ParentRefs) != 1 || r.Spec.ParentRefs[0] != (parent{"ecluse", "", "http"}) ||
			len(r.Spec.Hostnames) != 1 || r.Spec.Hostnames[0] != "ecluse.example.com" || len(r.Spec.Rules) != 1 {
			t.Fatalf("%s: redirect route %+v", access, r)
		}
		rule := r.Spec.Rules[0]
		if len(rule.BackendRefs) != 0 || len(rule.Filters) != 1 || rule.Filters[0].Type != "RequestRedirect" ||
			rule.Filters[0].RequestRedirect.Scheme != "https" || rule.Filters[0].RequestRedirect.StatusCode != 301 {
			t.Fatalf("%s: redirect rule %+v", access, rule)
		}
	}
}

// failRename makes the first rename onto name fail, then renames normally.
func failRename(t *testing.T, name string) {
	t.Helper()
	failed := false
	renameFile = func(oldpath, newpath string) error {
		if !failed && filepath.Base(newpath) == name {
			failed = true
			return os.ErrPermission
		}
		return os.Rename(oldpath, newpath)
	}
	t.Cleanup(func() { renameFile = os.Rename })
}

func TestWriteRenameFailureLeavesNothing(t *testing.T) {
	dir := t.TempDir()
	failRename(t, "secrets.env.example")
	if _, err := Write(dir, full("compose"), false); err == nil {
		t.Fatal("Write succeeded although a rename failed")
	}
	if n := listDir(t, dir); len(n) != 0 {
		t.Fatalf("files left after a failed write: %v", n)
	}
}

func TestWriteForceRenameFailureRestoresPrevious(t *testing.T) {
	dir := t.TempDir()
	old := map[string]string{"ecluse.yaml": "old1", "secrets.env.example": "old2", ".env": "old3"}
	for n, v := range old {
		if err := os.WriteFile(filepath.Join(dir, n), []byte(v), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	failRename(t, "secrets.env.example")
	if _, err := Write(dir, full("compose"), true); err == nil {
		t.Fatal("Write succeeded although a rename failed")
	}
	if got := strings.Join(listDir(t, dir), ","); got != ".env,ecluse.yaml,secrets.env.example" {
		t.Fatalf("dir = %s, want only the previous files", got)
	}
	for n, v := range old {
		if b, _ := os.ReadFile(filepath.Join(dir, n)); string(b) != v {
			t.Fatalf("%s = %q, want the previous content %q", n, b, v)
		}
	}
}

// As Caddy does on the VM, the AKS route sends HSTS on what Écluse serves:
// one year, no includeSubDomains (other names of the domain are not ours),
// no preload.
func TestGatewaySendsHSTS(t *testing.T) {
	dir := t.TempDir()
	if _, err := Write(dir, full("kubernetes"), false); err != nil {
		t.Fatal(err)
	}
	type header struct{ Name, Value string }
	type doc struct {
		Kind     string
		Metadata struct{ Name string }
		Spec     struct {
			Rules []struct {
				Filters []struct {
					Type                   string
					ResponseHeaderModifier struct {
						Set []header
					} `yaml:"responseHeaderModifier"`
				}
				BackendRefs []any `yaml:"backendRefs"`
			}
		}
	}
	dec := yaml.NewDecoder(strings.NewReader(read(t, dir, "gateway.yaml")))
	for {
		var d doc
		if err := dec.Decode(&d); err != nil {
			t.Fatal("no HTTPRoute ecluse")
		}
		if d.Kind != "HTTPRoute" || d.Metadata.Name != "ecluse" {
			continue
		}
		for _, r := range d.Spec.Rules {
			if len(r.BackendRefs) == 0 {
				continue
			}
			var got []header
			for _, f := range r.Filters {
				if f.Type == "ResponseHeaderModifier" {
					got = append(got, f.ResponseHeaderModifier.Set...)
				}
			}
			if len(got) != 1 || got[0] != (header{"Strict-Transport-Security", "max-age=31536000"}) {
				t.Fatalf("backend rule sets headers %v, want HSTS for one year only", got)
			}
		}
		return
	}
}
