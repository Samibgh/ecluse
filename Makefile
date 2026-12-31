VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)

.PHONY: build test lint docker kit

build:
	go build -ldflags "-X main.version=$(VERSION)" -o ecluse ./cmd/ecluse

test:
	CGO_ENABLED=1 go test ./... -race

lint:
	golangci-lint run ./...

# Local image build only (never pushes).
docker:
	docker build -f deploy/Dockerfile --build-arg VERSION=$(VERSION) -t ecluse:dev .

# Install kit attached to a release: dist/ecluse-kit-$(VERSION).tar.gz with compose/ (VM) and kubernetes/ (AKS).
# Files are listed one by one (allow-list): no secrets.env, .env, certificate or per-install file can slip in;
# `ecluse init` writes ecluse.yaml, secrets.env.example, .env / kustomization.yaml and gateway.yaml.
KIT_COMPOSE = compose.yaml Caddyfile README.md certs/.gitkeep endpoints/example.sql
KIT_K8S     = README.md namespace.yaml pvc.yaml deployment.yaml service.yaml endpoints/example.sql

kit:
	@case "$(VERSION)" in v[0-9]*) ;; *) echo "kit: VERSION=vX.Y.Z required" >&2; exit 2;; esac
	rm -rf dist/kit && mkdir -p dist/kit/ecluse-kit-$(VERSION)/compose dist/kit/ecluse-kit-$(VERSION)/kubernetes
	cd deploy/compose && cp --parents $(KIT_COMPOSE) ../../dist/kit/ecluse-kit-$(VERSION)/compose/
	cd deploy/kubernetes && cp --parents $(KIT_K8S) ../../dist/kit/ecluse-kit-$(VERSION)/kubernetes/
	tar -C dist/kit --sort=name --owner=0 --group=0 --numeric-owner --mtime='2000-01-01 00:00Z' \
		-czf dist/ecluse-kit-$(VERSION).tar.gz ecluse-kit-$(VERSION)
	rm -rf dist/kit
	@echo "wrote dist/ecluse-kit-$(VERSION).tar.gz"
