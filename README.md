# Écluse

**Publish SQL endpoints on your Unity Catalog tables, served by DuckDB and protected by Entra ID.**

[![Release](https://img.shields.io/github/v/release/Samibgh/ecluse)](https://github.com/Samibgh/ecluse/releases)
[![CI](https://github.com/Samibgh/ecluse/actions/workflows/ci.yml/badge.svg?branch=master)](https://github.com/Samibgh/ecluse/actions/workflows/ci.yml)
[![License](https://img.shields.io/badge/license-Apache%202.0-blue)](LICENSE)

Écluse is a single binary that embeds DuckDB, reads your Delta tables on Azure through Unity Catalog, and serves the
queries you publish as an HTTP API to dashboards and services.

- **Endpoints are `.sql` files**, answered in JSON, CSV or Arrow, with typed parameters and a cache.
- **Entra ID sign-in or API keys**, three roles (`consumer`, `analyst`, `admin`), a web UI for endpoints, ad hoc SQL and keys.
- **Sensitive tables can run on a Databricks SQL warehouse** (`engine: databricks`), so Unity Catalog row filters and
  column masks still apply.
- **A signed image** (cosign, SBOM, SLSA provenance), non-root, read-only filesystem.

## Install on Azure

You need an Azure subscription, a Databricks workspace with Unity Catalog, and the right to create Entra apps and
groups. Prepare them first: [docs/azure-setup.md](docs/azure-setup.md). Then, on a VM with Docker:

```sh
# 1. Download the kit and check it; the image digest is in the release notes
V=<latest tag>   # https://github.com/Samibgh/ecluse/releases
curl -fLO https://github.com/Samibgh/ecluse/releases/download/$V/ecluse-kit-$V.tar.gz
curl -fLO https://github.com/Samibgh/ecluse/releases/download/$V/SHA256SUMS
sha256sum -c SHA256SUMS --ignore-missing && tar xzf ecluse-kit-$V.tar.gz && cd ecluse-kit-$V/compose
cosign verify ghcr.io/samibgh/ecluse@<digest> \
  --certificate-identity https://github.com/Samibgh/ecluse/.github/workflows/release.yml@refs/heads/master \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com

# 2. Generate the configuration (asks no secret)
docker run --rm -it --user "$(id -u):$(id -g)" -v "$PWD:/out" \
  ghcr.io/samibgh/ecluse@<digest> init --target compose --out /out

# 3. Fill in the secrets (what each one is: docs/installation.md § 5)
cp secrets.env.example secrets.env && chmod 600 secrets.env && $EDITOR secrets.env

# 4. Check Entra, Databricks and a real read, with the fix for each failure
docker compose run --rm ecluse doctor --config /etc/ecluse/ecluse.yaml

# 5. Start
docker compose up -d
```

**On AKS:** `--target kubernetes` in step 2, the cluster prerequisites of
[installation.md § 3](docs/installation.md#3-prepare-azure-entra-and-databricks), then `kubectl apply -k .` and
`doctor` inside the pod. Full guide, private access included: **[docs/installation.md](docs/installation.md)**.

## Publish an endpoint

One file in `endpoints/`, named after the endpoint. Tables are `<source>.<schema>.<table>`; `init` names the source
`uc`. Reload with `docker compose kill -s HUP ecluse` ([details](docs/endpoints.md)):

```sql
-- name: ventes_par_region
-- params:
--   pays: { type: varchar, required: true }
-- roles: [consumer]
-- cache_ttl: 10m
SELECT region, sum(montant) AS ca
FROM uc.ventes.commandes
WHERE pays = $pays
GROUP BY ALL ORDER BY ALL;
```

```sh
curl -H "Authorization: Bearer $KEY" "https://ecluse.example.com/api/v1/endpoints/ventes_par_region?pays=FR"
```

## Documentation

| | |
|---|---|
| [Installation](docs/installation.md) | VM or AKS, public or private access, `init`, `doctor` |
| [Azure setup](docs/azure-setup.md) | Entra apps and groups, Unity Catalog grants, Databricks service principal |
| [Endpoints](docs/endpoints.md) | File format, parameters, roles, cache, endpoints run by Databricks |
| [API](docs/api.md) | Calls, formats, errors, API keys, Streamlit and FastAPI examples |
| [Configuration](docs/configuration.md) | Every field of `ecluse.yaml` |
| [Security](docs/security.md) | What Écluse protects, and what it does not |
| [Deployment](docs/deployment.md) | Build the image yourself, copy it to Azure Container Registry, backups |

## Security

Report a vulnerability privately: see [SECURITY.md](SECURITY.md).

## Development

```sh
make build   # ./ecluse
make test    # CGO_ENABLED=1 go test ./... -race
make lint
go test -tags integration ./integration/... -v   # with the lab running
```

[`lab/`](lab/README.md) is the local test environment: Unity Catalog OSS, a generated Delta dataset, Écluse and a
Streamlit demo in Docker, without Azure or Databricks. It runs Écluse **without authentication**: for development on your
own machine only, never for an installation.

## License

Apache License 2.0, see [LICENSE](LICENSE). DuckDB is a trademark of the DuckDB Foundation.
