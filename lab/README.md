# Local lab

Unity Catalog OSS (v0.7.0), local Delta data, Écluse and a Streamlit demo application. It is the development and test
environment of Écluse. To install Écluse, see [docs/installation.md](../docs/installation.md).

## Start, stop, reset

```sh
cd lab
docker compose up -d --build --wait   # first time: about 2 min (builds, then generates 300,000 rows)
docker compose logs -f ecluse
docker compose down                   # stop, data kept
docker compose down -v                # full reset (volumes deleted, data generated again at the next start)
```

The `seed` service is idempotent: if the tables `demo.ventes.{commandes,produits,clients}` exist, it does nothing.

## URLs (all bound to 127.0.0.1 only)

| Service | URL |
|---|---|
| Écluse (UI + API) | http://127.0.0.1:8080 |
| Unity Catalog OSS | http://127.0.0.1:8081 |
| Streamlit | http://127.0.0.1:8501 |

Example: `curl 'http://127.0.0.1:8080/api/v1/endpoints/ventes_par_region?pays=FR'`.

Integration tests, with the lab running: `go test -tags integration ./integration/... -v`
(`ECLUSE_URL` changes the URL, `http://localhost:8080` by default).

## Warnings

- **The lab runs Écluse in dev mode (`dev: true`): no authentication, every caller is admin.** Never expose it. The ports
  are bound to 127.0.0.1 on purpose: do not change them to `0.0.0.0`. The Unity token (`UC_TOKEN=lab-dummy`) is a
  dummy: authentication is disabled in this Unity.
- **The lab does not cover the real Azure path**: `abfss://` with a SAS issued by Unity/Databricks, and the `azure` secret.
  No compatible emulator exists. The lab uses local storage, `file:///lab/data/...`, mounted at the same path in Unity,
  the seed and Écluse.
- **A Unity Catalog outage cannot be simulated here.** Once the catalog is loaded, `docker compose stop unitycatalog`
  does not stop queries: the files are local and no temporary access is requested. The stale cache (`cache.max_stale`) is
  therefore covered by the unit tests, not by the lab.

## Contents

- `ecluse.yaml`: source `demo` (catalog `demo`), allowed prefix `/lab/data/`.
- `endpoints/`: `ventes_par_region`, `top_produits`, `clients_actifs`.
- `seed/`: generates the Delta tables (fixed random seed) and registers them in Unity (EXTERNAL/DELTA).
- `streamlit/`: application that calls `ventes_par_region` in Arrow (`st.cache_data`).
