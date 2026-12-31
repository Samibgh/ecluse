#!/usr/bin/env bash
# Render check of the Kubernetes kit: `ecluse init --target kubernetes` + the kit files, rendered by kustomize
# (Docker image registry.k8s.io/kustomize/kustomize), then the rendered objects are checked:
# Écluse in namespace ecluse (Pod Security restricted), the gateway and its ServiceAccount in ecluse-gateway
# (baseline: the Envoy pods AKS creates do not meet restricted), routes only from ecluse, image pull secret
# for a registry other than ACR. Needs docker, go and python3 with PyYAML. Usage: deploy/kubernetes/test.sh
set -euo pipefail

here=$(cd "$(dirname "$0")" && pwd)
root=$(cd "$here/../.." && pwd)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
fail() { echo "FAIL: $*" >&2; exit 1; }

(cd "$root" && go build -o "$work/ecluse" ./cmd/ecluse)
mkdir "$work/kit"
(cd "$here" && cp --parents namespace.yaml pvc.yaml deployment.yaml service.yaml endpoints/example.sql "$work/kit/")

render() { # access image -> rendered YAML on stdout
	rm -f "$work/kit/kustomization.yaml" "$work/kit/gateway.yaml" "$work/kit/ecluse.yaml" "$work/kit/secrets.env.example"
	"$work/ecluse" init --non-interactive --target kubernetes --out "$work/kit" --access "$1" --image "$2" \
		--public-url https://ecluse.example.com --tenant-id 00000000-0000-0000-0000-000000000001 \
		--ui-client-id 00000000-0000-0000-0000-000000000002 --api-client-id 00000000-0000-0000-0000-000000000003 \
		--group-consumer 00000000-0000-0000-0000-000000000004 --group-analyst 00000000-0000-0000-0000-000000000005 \
		--group-admin 00000000-0000-0000-0000-000000000006 --workspace-url https://adb-1.2.azuredatabricks.net \
		--catalog main --sp-client-id 00000000-0000-0000-0000-000000000007 \
		--prefix abfss://tables@acc.dfs.core.windows.net/ \
		--keyvault-cert-uri https://kv-test.vault.azure.net/certificates/ecluse-tls \
		--tls-identity-client-id 00000000-0000-0000-0000-000000000008 >/dev/null
	: > "$work/kit/secrets.env"
	docker run --rm -v "$work/kit:/k:ro" registry.k8s.io/kustomize/kustomize:v5.6.0 build /k
}

cat > "$work/check.py" <<'PY'
import sys, yaml
access, image, want_pull = sys.argv[1:4]
docs = [d for d in yaml.safe_load_all(sys.stdin) if d]
def one(kind, name):
    found = [d for d in docs if d["kind"] == kind and d["metadata"]["name"] == name]
    if len(found) != 1: sys.exit(f"FAIL: {kind}/{name}: {len(found)} objects")
    return found[0]
def ns(d): return d["metadata"].get("namespace")
errs = []
for d in docs:
    k, n = d["kind"], d["metadata"]["name"]
    if k == "Namespace": continue
    want = "ecluse-gateway" if k == "Gateway" or (k, n) in (("ServiceAccount", "ecluse-gateway-tls"), ("HTTPRoute", "ecluse-https-redirect")) else "ecluse"
    if ns(d) != want: errs.append(f"{k}/{n} in namespace {ns(d)}, want {want}")
psa = lambda n: one("Namespace", n)["metadata"].get("labels", {})
if psa("ecluse").get("pod-security.kubernetes.io/enforce") != "restricted": errs.append("namespace ecluse not restricted")
gl = psa("ecluse-gateway")
if gl.get("pod-security.kubernetes.io/enforce") != "baseline" or gl.get("pod-security.kubernetes.io/warn") != "restricted":
    errs.append(f"namespace ecluse-gateway labels {gl}")
gw = one("Gateway", "ecluse")
ar = gw["spec"]["listeners"][0]["allowedRoutes"]["namespaces"]
if ar.get("from") != "Selector" or ar.get("selector", {}).get("matchLabels") != {"kubernetes.io/metadata.name": "ecluse"}:
    errs.append(f"gateway accepts routes from {ar}")
if gw["spec"]["listeners"][0]["tls"]["options"]["kubernetes.azure.com/tls-cert-service-account"] != "ecluse-gateway-tls":
    errs.append("gateway TLS service account")
internal = gw["spec"].get("infrastructure", {}).get("annotations", {}).get("service.beta.kubernetes.io/azure-load-balancer-internal")
if (access == "private") != (internal == "true"): errs.append(f"{access}: internal load balancer annotation {internal}")
for p in one("HTTPRoute", "ecluse")["spec"]["parentRefs"]:
    if p.get("namespace") != "ecluse-gateway" or p.get("sectionName") != "https": errs.append(f"HTTPRoute parentRef {p}")
lis = {l["name"]: (l["protocol"], l["port"], l["allowedRoutes"]["namespaces"]["from"]) for l in gw["spec"]["listeners"]}
if lis != {"https": ("HTTPS", 443, "Selector"), "http": ("HTTP", 80, "Same")}: errs.append(f"gateway listeners {lis}")
hsts = [{"type": "ResponseHeaderModifier", "responseHeaderModifier": {"set": [{"name": "Strict-Transport-Security", "value": "max-age=31536000"}]}}]
for r in one("HTTPRoute", "ecluse")["spec"]["rules"]:
    if "backendRefs" in r and r.get("filters") != hsts: errs.append(f"backend rule filters {r.get('filters')}, want HSTS")
red = one("HTTPRoute", "ecluse-https-redirect")["spec"]
if red["parentRefs"] != [{"name": "ecluse", "sectionName": "http"}] or [r.get("filters") for r in red["rules"]] != [[{"type": "RequestRedirect", "requestRedirect": {"scheme": "https", "statusCode": 301}}]] or any("backendRefs" in r for r in red["rules"]):
    errs.append(f"redirect route {red}")
pod = one("Deployment", "ecluse")["spec"]["template"]["spec"]
if pod["containers"][0]["image"] != image: errs.append(f"image {pod['containers'][0]['image']}, want {image}")
pulls = [s["name"] for s in pod.get("imagePullSecrets", [])]
if (want_pull == "yes") != (pulls == ["ecluse-pull"]): errs.append(f"imagePullSecrets {pulls}, want pull secret: {want_pull}")
if errs: sys.exit("FAIL: " + "; ".join(errs))
PY
check() { # access image want_pull_secret(yes|no) < rendered YAML
	python3 -I "$work/check.py" "$@"
}

d=sha256:$(printf 'ab%.0s' $(seq 32))
render public "ghcr.io/samibgh/ecluse:v0.1.0@$d" > "$work/public.yaml"
check public "ghcr.io/samibgh/ecluse:v0.1.0@$d" no < "$work/public.yaml" || fail "public, GHCR"
echo "ok: public, GHCR"
render private "ecluseacr.azurecr.io/ecluse:v0.1.0" > "$work/private.yaml"
check private "ecluseacr.azurecr.io/ecluse:v0.1.0" no < "$work/private.yaml" || fail "private, ACR"
echo "ok: private, ACR"
render private "registry.example.com/mirror/ecluse:v0.1.0" > "$work/mirror.yaml"
check private "registry.example.com/mirror/ecluse:v0.1.0" yes < "$work/mirror.yaml" || fail "private, other registry"
echo "ok: private, other registry"
echo PASS
