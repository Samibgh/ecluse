# HTTP API

```sh
B=http://127.0.0.1:8080
curl "$B/api/v1/endpoints"                                              # what is published, with parameters
curl "$B/api/v1/endpoints/ventes_par_region?pays=FR"                    # JSON (default)
curl -H 'Accept: text/csv' "$B/api/v1/endpoints/ventes_par_region?pays=FR&depuis=2026-06-01"
curl -H 'Accept: application/vnd.apache.arrow.stream' \
     "$B/api/v1/endpoints/top_produits?limite=3" -o top.arrow           # Arrow IPC stream
```

JSON responses look like `{"columns":[{"name","type"}], "rows":[[...]], "meta":{"cached","duration_ms","row_count","stale","age_seconds"}}`.
With `cache.max_stale` set, `stale: true` marks a result past its TTL, served because the source is unavailable
([details](configuration.md#stale-results-during-an-outage)).
Errors are `{"error":{"code","message"}}`. Outside the lab, add `-H "Authorization: Bearer <api key or Entra JWT>"`.

Ad hoc SQL (analyst role), read-only:

```sh
curl -X POST "$B/api/v1/query" -H 'Content-Type: application/json' \
  -d '{"sql":"SELECT count(*) AS n FROM demo.ventes.commandes WHERE pays = $p","params":{"p":"FR"}}'
```

## From Streamlit

This is `lab/streamlit/app.py` in short. Arrow gives a DataFrame directly (`pip install streamlit pyarrow pandas requests`):

```python
import pyarrow as pa, requests, streamlit as st

API = "https://ecluse.example.com"   # in the lab: http://ecluse:8080 (no key needed)

@st.cache_data(ttl=300)
def ventes(pays: str):
    r = requests.get(f"{API}/api/v1/endpoints/ventes_par_region",
                     params={"pays": pays},
                     headers={"Authorization": f"Bearer {st.secrets['API_KEY']}",
                              "Accept": "application/vnd.apache.arrow.stream"},
                     timeout=60)
    r.raise_for_status()
    return pa.ipc.open_stream(r.content).read_all().to_pandas()

df = ventes(st.selectbox("Pays", ["FR", "DE", "ES", "IT", "BE"]))
st.dataframe(df)
```

## From a FastAPI service

The service calls Écluse server-side with its own API key (role `consumer`, see [First admin key](#first-admin-key))
and keeps Écluse on the internal network; browsers only talk to the service (`pip install fastapi httpx`):

```python
import os
from contextlib import asynccontextmanager

import httpx
from fastapi import FastAPI, HTTPException

ECLUSE_URL = os.environ["ECLUSE_URL"]          # e.g. http://ecluse:8080; in the lab http://127.0.0.1:8080
ECLUSE_KEY = os.environ.get("ECLUSE_API_KEY")  # ecl_...; not needed in the lab (dev mode)

@asynccontextmanager
async def lifespan(app: FastAPI):
    headers = {"Authorization": f"Bearer {ECLUSE_KEY}"} if ECLUSE_KEY else {}
    async with httpx.AsyncClient(base_url=ECLUSE_URL, headers=headers, timeout=65) as client:
        app.state.ecluse = client                # one pooled client; timeout above engine.query_timeout
        yield

app = FastAPI(lifespan=lifespan)

@app.get("/top-produits")
async def top_produits(limite: int = 10):
    r = await app.state.ecluse.get("/api/v1/endpoints/top_produits", params={"limite": limite})
    if r.status_code in (503, 504):              # not ready (attaching, source unavailable) or timeout
        raise HTTPException(r.status_code, "data temporarily unavailable")
    if r.status_code != 200:                     # do not relay Écluse's error details to end users
        raise HTTPException(502, "data service error")
    data = r.json()
    names = [c["name"] for c in data["columns"]]
    return [dict(zip(names, row)) for row in data["rows"]]
```

Identical concurrent calls share one execution and the result is cached for the endpoint's `cache_ttl`, so the service
needs no cache of its own for that. Instead of an API key, the service can send an Entra JWT obtained with client
credentials for an app registration holding the `consumer` app role (see [azure-setup.md](azure-setup.md)).

## API overview

| Method | Path | Role | Description |
|---|---|---|---|
| GET | `/api/v1/endpoints` | consumer | Published endpoints with parameters (as visible to the caller) |
| GET | `/api/v1/endpoints/{name}?param=...` | per endpoint | Run an endpoint; JSON, CSV or Arrow via `Accept` |
| POST | `/api/v1/query` | analyst | Ad hoc read-only SQL: `{"sql": "...", "params": {...}}` |
| GET | `/api/v1/catalog` | analyst | Catalogs, schemas, tables, columns |
| GET | `/api/v1/openapi.json` | consumer | OpenAPI document |
| GET, POST | `/api/v1/admin/api-keys` | admin | List / create API keys |
| DELETE | `/api/v1/admin/api-keys/{id}` | admin | Revoke a key (204) |
| POST | `/api/v1/admin/reload` | admin | Reload endpoint files |
| GET | `/healthz`, `/readyz` | none | Liveness; readiness (503 until sources are attached and endpoints loaded; 200 `degraded` while only cached results are served) |
| GET | `/metrics` | none | Prometheus metrics |

Error codes (`error.code`, HTTP status): `bad_request` (400, malformed body), `bad_param` (400, bad or missing parameter),
`not_read_only` (400, SQL refused by the read-only guard), `bad_sql` (400, ad hoc SQL rejected by DuckDB: parser, binder, catalog or conversion error; the message is redacted, URLs masked, capped at 500 characters; other IO/HTTP/storage errors stay a generic `internal`), `source_denied` (403, ad hoc SQL on a table that Databricks or the storage refuses to DuckDB: missing right or tag policy), `unauthorized` (401), `forbidden` (403, insufficient role), `adhoc_disabled` (403, ad hoc SQL turned off), `databricks_only` (403, ad hoc SQL on a table left to Databricks), `busy` (429, too many ad hoc queries or queries on the SQL warehouse, see `Retry-After`),
`not_found` (404, unknown endpoint or key), `too_many_rows` (422, above `server.max_rows`), `reload_failed` (422, endpoint files refused; the others are loaded),
`internal` (500), `not_ready` (503), `timeout` (504, above `engine.query_timeout` or `databricks.timeout`).

The UI (same port) has: `/` endpoint list and runner, `/history`, `/editor` (analyst: ad hoc SQL), `/keys` (admin).

## First admin key

In production, the first admin signs in through Entra (members of the group mapped to `admin`) and creates keys in the UI
or API. To bootstrap or script, use the CLI, which writes directly to the store file (the key is printed once on
stdout; the line on stderr is informational):

```sh
# Lab, against the running container
cd lab
docker compose exec ecluse ecluse keys create --config /etc/ecluse/ecluse.yaml --name ci --roles admin
# or with a one-off container (works when the service is not running)
docker compose run --rm --no-deps ecluse keys create --config /etc/ecluse/ecluse.yaml --name ci --roles admin

# Plain form (binary on the host or inside the production container)
ecluse keys create --config ecluse.yaml --name dashboards --roles consumer,analyst --expires 720h
ecluse keys list   --config ecluse.yaml
ecluse keys revoke <id> --config ecluse.yaml
```

Keys look like `ecl_<8 chars>_<secret>`; only a hash is stored. `--roles` takes `consumer`, `analyst`, `admin` (comma-separated);
`--expires` is optional. Use the key as `Authorization: Bearer ecl_...`. Remember that in the lab (dev mode) no key is checked,
so key creation can be exercised but authentication is not.
