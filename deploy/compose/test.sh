#!/usr/bin/env bash
# End-to-end check of the compose kit on this machine: Écluse (image ECLUSE_TEST_IMAGE, default ecluse:dev,
# dev mode, no source) behind Caddy, first with Caddy's internal CA, then with a "company" certificate.
# Listens on 127.0.0.1 only. Usage: deploy/compose/test.sh
set -euo pipefail

here=$(cd "$(dirname "$0")" && pwd)
image=${ECLUSE_TEST_IMAGE:-ecluse:dev}
work=$(mktemp -d)
project=ecluse-kit-test
fail() { echo "FAIL: $*" >&2; exit 1; }
cleanup() {
	docker compose -p "$project" --project-directory "$work" down -v >/dev/null 2>&1 || true
	rm -rf "$work"
}
trap cleanup EXIT

cp "$here/compose.yaml" "$here/Caddyfile" "$work/"
cp -r "$here/endpoints" "$here/certs" "$work/"
cat > "$work/ecluse.yaml" <<'YAML'
dev: true
endpoints:
  dir: /etc/ecluse/endpoints
store:
  path: /var/lib/ecluse/ecluse.db
YAML
: > "$work/secrets.env"

# code URL [curl options...]: prints the HTTP status, 000 when unreachable.
code() { local url=$1; shift; curl -s -o /dev/null -w '%{http_code}' --max-time 5 "$@" "$url" || true; }

run() { # mode, curl TLS options...
	local mode=$1; shift
	cat > "$work/.env" <<ENV
ECLUSE_IMAGE=$image
ECLUSE_DOMAIN=localhost
ECLUSE_TLS_MODE=$mode
ECLUSE_BIND=127.0.0.1
ECLUSE_HTTP_PORT=18080
ECLUSE_HTTPS_PORT=18443
ENV
	docker compose -p "$project" --project-directory "$work" config -q
	docker compose -p "$project" --project-directory "$work" up -d --force-recreate >/dev/null 2>&1
	local base=https://localhost:18443 i
	for i in $(seq 60); do
		[ "$(code "$base/" "$@")" = 200 ] && break
		sleep 1
	done
	[ "$(code "$base/" "$@")" = 200 ] || fail "$mode: / is not 200"
	[ "$(code "$base/static/style.css" "$@")" = 200 ] || fail "$mode: /static/style.css is not 200"
	for p in /healthz /readyz /metrics; do
		[ "$(code "$base$p" "$@")" = 404 ] || fail "$mode: $p is reachable through Caddy"
	done
	docker compose -p "$project" --project-directory "$work" exec -T ecluse sh -c 'mkdir -p /tmp/ecluse && touch /tmp/ecluse/probe && rm /tmp/ecluse/probe' \
		|| fail "$mode: Écluse cannot write its temp_dir"
	docker compose -p "$project" --project-directory "$work" run --rm -T ecluse doctor --config /etc/ecluse/ecluse.yaml >/dev/null \
		|| fail "$mode: ecluse doctor fails in the compose stack"
	echo "ok: $mode"
}

run internal -k

# Company mode: a certificate from a throwaway CA, verified by curl against that CA.
openssl req -x509 -newkey rsa:2048 -nodes -days 1 -subj "/CN=Test CA" \
	-keyout "$work/ca.key" -out "$work/ca.crt" >/dev/null 2>&1
openssl req -newkey rsa:2048 -nodes -subj "/CN=localhost" -addext "subjectAltName=DNS:localhost" \
	-keyout "$work/certs/tls.key" -out "$work/tls.csr" >/dev/null 2>&1
openssl x509 -req -in "$work/tls.csr" -CA "$work/ca.crt" -CAkey "$work/ca.key" -CAcreateserial -days 1 \
	-copy_extensions copy -out "$work/certs/tls.crt" >/dev/null 2>&1
chmod 0600 "$work/certs/tls.key"
# As the README asks: key owned by root (Caddy's user, without DAC_OVERRIDE), mode 0600.
docker run --rm -v "$work/certs:/c" busybox chown 0:0 /c/tls.key
run company --cacert "$work/ca.crt"

echo "PASS"
