# Configuration reference

Écluse reads one YAML file (`ecluse serve --config FILE`, default `ecluse.yaml`). Unknown keys are rejected at
start-up. A commented example with every field is in [`ecluse.example.yaml`](../ecluse.example.yaml).

Rules that apply everywhere:

- **Secrets never go in the file.** Fields named `*_env` contain the **name** of an environment variable; the value
  is read from the process environment at start-up. A missing or empty variable is a start-up error that names the
  variable (never the value). All resolved secret values are redacted from logs.
- Durations use Go syntax (`30s`, `5m`, `720h`). A zero or omitted value means "use the default".
- Precedence for the six overridable fields: environment variable, then YAML, then default.
- In the tables, "Required" means start-up fails without it (outside dev mode where noted).

## Environment overrides

Only these six variables override the file. Empty means "not set".

| Variable | Overrides | Notes |
|---|---|---|
| `ECLUSE_DEV` | `dev` | Boolean (`true`, `false`, `1`, `0`...); anything else is a start-up error. |
| `ECLUSE_ADDR` | `server.addr` | |
| `ECLUSE_PUBLIC_URL` | `server.public_url` | |
| `ECLUSE_ENDPOINTS_DIR` | `endpoints.dir` | |
| `ECLUSE_STORE_PATH` | `store.path` | |
| `ECLUSE_MEMORY_LIMIT` | `engine.memory_limit` | |

## Top level

| Field | Type | Default | Validation / notes |
|---|---|---|---|
| `dev` | bool | `false` | Dev mode. **No authentication, every caller is admin**, OIDC settings are ignored, the session key is random per run. A warning is logged at start-up. Lab only. Override: `ECLUSE_DEV`. |
| `server` | map | | See below. |
| `auth` | map | | See below. |
| `engine` | map | | See below. |
| `sources` | list | empty | See below. May be empty (no catalog attached). |
| `endpoints` | map | | See below. |
| `store` | map | | See below. |
| `cache` | map | | See below. |

## `server`

| Field | Type | Default | Validation / notes |
|---|---|---|---|
| `addr` | string | `":8080"` | Listen address passed to `net.Listen("tcp", ...)`. Override: `ECLUSE_ADDR`. |
| `public_url` | string | `""` | External URL of the gateway. **Required unless dev**; must parse as an absolute `http` or `https` URL with a host. It is used to build the OIDC redirect URI `<public_url>/auth/callback` and for CSRF origin checks. Use `https` and no path prefix (the login cookie is `Secure` and scoped to `/auth/callback`). Override: `ECLUSE_PUBLIC_URL`. |
| `max_rows` | int | `100000` | Hard cap on rows per query. Above it the request fails with `422 too_many_rows`. |

## `auth`

| Field | Type | Default | Validation / notes |
|---|---|---|---|
| `oidc.issuer` | string | `""` | **Required unless dev.** OIDC issuer URL, e.g. `https://login.microsoftonline.com/<tenant-id>/v2.0`. Discovery is done at start-up (30 s timeout); a failure stops the server. |
| `oidc.client_id` | string | `""` | Client ID of the app registration used for the **UI login**; it is the audience expected in the ID token. Required for the UI login outside dev (start-up fails without it). |
| `oidc.audience` | string | `""` | Audience expected in **API bearer JWTs** (for Entra v2 tokens: the Application (client) ID of the API app registration, a GUID). Effectively required outside dev: with an empty value the token library refuses every JWT (inferred from the library contract, not exercised in the lab). |
| `oidc.client_secret_env` | string (env **name**) | none | Name of the variable holding the client secret for the UI login. **Required unless dev**: there is no default name; `ECLUSE_OIDC_CLIENT_SECRET` in the example file is only a suggestion. |
| `session_secret_env` | string (env **name**) | none | Name of the variable holding the HMAC key that signs UI session cookies. **Required unless dev**; the value must be **at least 32 bytes** (use 32+ random bytes, e.g. `openssl rand -base64 48`). No default name; `ECLUSE_SESSION_SECRET` in the example is only a suggestion. In dev mode a random key is generated. |
| `roles` | map role -> list of group IDs | empty | Keys must be `consumer`, `analyst` or `admin` (anything else is a start-up error). Values are Entra **group object IDs** found in the token `groups` claim. A caller gets every role whose group list intersects its groups. Roles also come from the token's `roles` claim (Entra app roles whose value is `consumer`, `analyst` or `admin`). Hierarchy: `admin` includes `analyst` includes `consumer`. |

A caller that ends up with no role is rejected (401 on the API, 403 page in the UI). API keys carry their own roles
(see `ecluse keys create` in the README) and ignore this mapping.

## `engine`

| Field | Type | Default | Validation / notes |
|---|---|---|---|
| `memory_limit` | string | `"2GB"` | DuckDB `memory_limit` of the engine serving published endpoints. See [Memory](#memory) for the container limit. Override: `ECLUSE_MEMORY_LIMIT`. |
| `threads` | int | `0` | `0` keeps the DuckDB default; a positive value sets `threads`. |
| `max_connections` | int | `8` | Maximum concurrent queries on published endpoints; the next ones wait, within `query_timeout`. Negative values are a load error. |
| `query_timeout` | duration | `30s` | Per-query timeout; exceeded queries return `504 timeout`. The HTTP write timeout is the longer of this value and `adhoc.query_timeout`, plus 30 s. At most `10m` (start-up error above): a query keeps the token it started with, so it must end well before that token expires. |
| `temp_dir` | string | `"/tmp/ecluse"` | DuckDB spill directory. Created with mode 0700 at start-up if missing. An existing directory is never modified: it is refused unless it is a real directory (no symlink), owned by the user running Écluse, with no group/other permissions (so `/tmp` or `$HOME` are rejected). It must be a **dedicated directory** (it is the one location DuckDB may read and write after the sandbox is locked) and must **not** contain, or equal the directory of, the store database: the check is made at load time on the resolved paths, including `ECLUSE_STORE_PATH`. The default keeps spill files off the state volume. Spill files are deleted when the query ends; each DuckDB instance spills in its own subdirectory, `ecluse-gen-<engine>-<n>`. At start-up Écluse also removes those subdirectories and the `duckdb_temp_*` files a killed run left behind (logged with their count and size), so the directory must not be shared by two running servers. |
| `max_temp_size` | string | `"10GB"` | Hard cap on the whole spill directory, so heavy queries cannot fill the disk. It is shared out: 40 % for published endpoints and 10 % for ad hoc SQL, each counted twice because two instances exist while an engine is replaced (50 % when ad hoc SQL is off). With the default, one endpoint query can spill 4 GB. Format: a number and a unit (`B`, `KB`, `MB`, `GB`, `TB`, or the `KiB`... forms), for example `500MB`. Without a cap DuckDB would use up to 90 % of the free disk. |
| `extension_dir` | string | `"/opt/ecluse/extensions"` | Where the DuckDB extensions are loaded from (installed at image build time by `ecluse extensions install --dir DIR`). The server never downloads extensions at run time. |
| `adhoc.enabled` | bool | `true` | Ad hoc SQL and the catalog run in a **separate DuckDB engine**, so ad hoc queries cannot take the memory or the connections of the published endpoints (they still share the processor). `false`: `/api/v1/query` and `/api/v1/catalog` answer `403 adhoc_disabled`, the editor disappears and no memory is set aside. |
| `adhoc.memory_limit` | string | `"512MB"` | DuckDB `memory_limit` of the ad hoc engine, as a size (`512MB`, `1GiB`). |
| `adhoc.threads` | int | `0` | `0` means half of the cores, at least 1. |
| `adhoc.max_connections` | int | `2` | Maximum concurrent ad hoc queries. The next one waits 5 s, then gets `429 busy` with `Retry-After: 5`. |
| `adhoc.query_timeout` | duration | `30s` | Per-query timeout of ad hoc SQL, at most `10m`. |

### Memory

When every limit is reached at once, Écluse uses:

2 × (`engine.memory_limit` + `engine.adhoc.memory_limit`) + `cache.max_bytes` + about 500 MB

that is 5.8 GB with the defaults. Each engine counts twice because a second instance replaces it without a pause when an
OAuth token is renewed, or when a query stays blocked on a source that no longer answers (see below). At start-up Écluse compares
this sum to the container's memory limit and logs a warning when it does not fit; `ecluse doctor` reports it too. This
check is skipped when `memory_limit` is not a size (for example a percentage).

### When a source goes silent

A query that gets no answer from the catalog or the storage is given up 2 s after `query_timeout` (`504 timeout`, or a
stale result when `cache.max_stale` allows it). DuckDB cannot interrupt such a query, and the query can hold up the
others of the same engine. Écluse therefore opens a new instance after about 30 s, then, if queries block again, less
and less often (1, 2, 4... up to 15 minutes). At most 8 blocked instances are kept, and beyond the first one only while
they use together less than `memory_limit`. They close when their query ends. A token renewal also replaces a blocked
engine.

## `sources`

A list; each item is an attached Unity Catalog, read-only. Validation per item: `name` matches
`^[a-z][a-z0-9_]*$` and is unique; `type` is `unity_catalog` (the only supported type); `endpoint` is required.
SQL must reference tables as `<name>.<schema>.<table>`, where `<name>` is the source `name` (the DuckDB catalog alias).

| Field | Type | Default | Validation / notes |
|---|---|---|---|
| `name` | string | none | Required. Alias of the attached catalog in SQL. |
| `type` | string | none | Required, must be `unity_catalog`. |
| `endpoint` | string | none | Required. Unity Catalog URL (Databricks workspace URL, or OSS server): an absolute `http(s)` URL with a host and no credentials, query (`?`) or fragment (`#`). It is added to the sandbox allow-list. |
| `catalog` | string | `""` | Catalog name inside Unity, passed to `ATTACH`. |
| `default_schema` | string | `""` | Accepted but **not used**; reference tables with the full `<source>.<schema>.<table>` name. |
| `token_env` | string (env **name**) | none | Env var holding a static Unity/Databricks token (PAT). Each source needs **exactly one** of `token_env` or `oauth` (checked at load). With `token_env`, the attach fails (and is retried) while the variable is not set or empty. |
| `oauth.client_id_env` | string (env **name**) | none | Env var holding the client ID of a Databricks service principal (OAuth machine-to-machine). Requires `oauth.client_secret_env`. Outside dev mode the source `endpoint` must be `https`. |
| `oauth.client_secret_env` | string (env **name**) | none | Env var holding that service principal's OAuth secret. Écluse requests a token from `<endpoint>/oidc/v1/token` (`client_credentials` with `oauth.scope`; the URL cannot be changed and redirects are not followed) and renews it once 75 % of its lifetime has elapsed (about every 45 min): it opens a second DuckDB instance with the new token, sends new queries to it, and closes the first one when its last query ends. A token valid for less than 2 minutes is refused (logged as too short). Expiry is checked against both the wall clock and the monotonic clock, so a token is not trusted after a host suspend. Queries do not pause during a renewal. If it fails (token endpoint or attach), the current token keeps serving until one minute before it expires, with a new attempt every 30 s; then the server stops being ready until an attempt succeeds. Meanwhile valid cached results are still served, and older ones if `cache.max_stale` allows it. |
| `oauth.scope` | string | `all-apis` | OAuth scope(s) requested with the token, space-separated. It must be assigned to the service principal's secret: Databricks answers 403 `access_denied` otherwise. Use a secret limited to `unity-catalog` ("full access" in the Unity Catalog scope) with `scope: "unity-catalog"` rather than an `all-apis` secret: the service principal's grants still bound what it can do. `unity-catalog:read` is **not enough**: it lists the tables, but reading a table needs temporary table credentials, and Databricks refuses that call with 403 `Invalid scope, required scopes: unity-catalog`. Reading also needs `EXTERNAL USE SCHEMA` and "External data access" enabled on the metastore (see [azure-setup.md](azure-setup.md)). Only letters, digits and `._:-`, at most 256 characters. Requires `oauth.client_id_env` and `oauth.client_secret_env`. |
| `allowed_prefixes` | list of strings | empty | Storage locations the sandbox may read, e.g. `abfss://<container>@<account>.dfs.core.windows.net/`. Together with `endpoint` they form DuckDB's `allowed_directories`. An empty string is refused. |
| `databricks_only` | list of strings | empty | Tables that only Databricks may read, as `schema.table` or `schema.*` (case ignored, no quotes). Endpoints run by DuckDB that read one are refused when the files are loaded, and ad hoc SQL answers 403 `databricks_only`. An entry applies to every source attached to the same workspace and catalog. It does not cover copies of the table nor other catalogs: also revoke `SELECT` from the service principal of the source. |
| `azure.account_name` | string | `""` | Storage account name; only used with the service-principal credentials below. |
| `azure.connection_string_env` | string (env **name**) | `""` | If set, creates an Azure secret from a connection string (takes precedence over the service principal fields). |
| `azure.tenant_id_env` | string (env **name**) | `""` | If set (and no connection string), creates a service-principal Azure secret; then `client_id_env` and `client_secret_env` must also name set variables. |
| `azure.client_id_env` | string (env **name**) | `""` | See above. |
| `azure.client_secret_env` | string (env **name**) | `""` | See above. |

When no `azure.*` credential is configured, no Azure secret is created and storage access relies on the temporary
credentials vended by Unity Catalog / Databricks. On Azure Databricks, `azure.*` has no effect on reads:
the `unity_catalog` extension always requests temporary table credentials, fails if Unity refuses
them, and reads with them. Leave it empty there (see [azure-setup.md](azure-setup.md#4-storage-access-adls-gen2)).

## `databricks`

Optional. The SQL warehouse that runs the endpoints whose header says `engine: databricks`
([how to write one](endpoints.md#sensitive-tables-endpoints-run-by-databricks)). Without this block, such a file is refused
when the endpoints are loaded. There is one warehouse per installation, and nothing is sent to it before the first call.

```yaml
databricks:
  endpoint: "https://adb-1234567890123456.7.azuredatabricks.net"
  warehouse_id: "0123456789abcdef"
  oauth:
    client_id_env: "DBX_CLIENT_ID"
    client_secret_env: "DBX_CLIENT_SECRET"
```

| Field | Type | Default | Validation / notes |
|---|---|---|---|
| `endpoint` | string | none | Required. Workspace URL, `https` outside dev mode. |
| `warehouse_id` | string | none | Required. ID of the SQL warehouse (its page → Overview). Use a serverless one: it starts in a few seconds, others take minutes and the query times out. |
| `oauth.client_id_env`, `oauth.client_secret_env` | string (env **name**) | none | Required. A service principal of its own, different from the one of the source ([rights to grant](azure-setup.md#tables-with-row-filters-or-column-masks)). |
| `oauth.scope` | string | `sql:restricted-query` | Scope of the token. With the default, Databricks refuses every statement that writes, whatever the rights of the service principal. Keep it. |
| `timeout` | duration | `50s` | From `5s` to `50s`, in whole seconds, the start of the warehouse included. Above it, the query is cancelled and the answer is 504. |
| `max_concurrent` | int | `4` | Queries sent at the same time, from 1 to 100. Others wait 5 s, then get 429 `busy`. |

A client of such an endpoint should wait more than 70 s: up to 5 s for a slot, then the query and its token.

When Databricks refuses a query or does not answer, the endpoint answers 503 and Écluse never falls back on DuckDB. The
logs hold the SQLSTATE and the `statement_id`, to look up in the query history of Databricks, but not its message, which can
quote data. There, the tag `ecluse_endpoint` names the endpoint.

`/readyz` does not depend on Databricks. Endpoint files are first loaded once the sources are attached, those run by
Databricks included.

## `endpoints`

| Field | Type | Default | Validation / notes |
|---|---|---|---|
| `dir` | string | `"endpoints"` | Directory of published `.sql` endpoint files. A missing directory only logs a warning. Override: `ECLUSE_ENDPOINTS_DIR`. |
| `default_cache_ttl` | duration | `5m` | Cache TTL for endpoints that do not declare `cache_ttl`. Does not apply to `engine: databricks`, whose results are only cached when the file declares a `cache_ttl`. |

## `store`

| Field | Type | Default | Validation / notes |
|---|---|---|---|
| `path` | string | `"ecluse.db"` | SQLite file holding API keys, history and audit. Created with mode `0600` (an existing file is tightened to `0600`). Must be on a persistent volume. Override: `ECLUSE_STORE_PATH`. |
| `history_retention` | duration | `720h` | Query history older than this is purged (checked hourly). |

## `cache`

| Field | Type | Default | Validation / notes |
|---|---|---|---|
| `max_bytes` | int | `268435456` | Maximum size of the in-memory result cache, in bytes (256 MiB). |
| `max_stale` | duration | `0s` | How long after its TTL a result may still be served while Databricks or the storage is unavailable. `0s`: never. At most `24h`. An endpoint can reduce it with a `max_stale` header, never raise it. |

### Stale results during an outage

A result still within its TTL is served even when the engine is not ready. With `max_stale`, an older one is served too,
but only when the source is **unavailable**: unreachable, HTTP 5xx, timeout. It is never served when the source
**refuses** access (401 or 403 from Unity Catalog or the storage, a 4xx from the token endpoint other than 408 and 429),
when the SQL fails, or when the cause is unknown. After a refusal, the stored results of that endpoint, and of every endpoint reading the same
tables, are forgotten. After a failure, the source is asked again at most every 30 s per
endpoint and parameters.

Such an answer is always marked: `meta.stale: true` and `meta.age_seconds` in JSON, the `X-Ecluse-Stale` and
`X-Ecluse-Age-Seconds` headers in CSV and Arrow, a banner with the date of the data in the UI, and `stale` in the history.

Two consequences to accept before turning it on:

- **A right withdrawn in Unity Catalog during an outage has no effect on cached results for up to `max_stale`**: Écluse
  cannot know about it until Unity answers again. Roles and API keys are still checked at every call.
- **Do not alert on `/readyz`.** It answers 200 with `"status":"degraded"` for up to `max_stale` after the engine is lost,
  so that Kubernetes keeps sending traffic. Alert on `ecluse_engine_ready{engine="dashboards"} == 0`.

## Metrics

`/metrics` (Prometheus, not authenticated) exposes, besides the request counters and durations:

| Metric | Meaning |
|---|---|
| `ecluse_engine_ready{engine}` | 1 when the engine can query its sources; `engine` is `dashboards` or `adhoc` |
| `ecluse_endpoints_refused` | Endpoint files refused by the last load and not accepted since; the others are served |
| `ecluse_engine_renewals_total{engine,result}` | Engine replacements (OAuth token renewals, engines blocked on a silent source), `result` is `ok` or `error` |
| `ecluse_duckdb_memory_bytes{engine}` | Memory used by DuckDB |
| `ecluse_cache_hits_total`, `ecluse_cache_misses_total` | Endpoint calls served from a valid cached result, and the others |
| `ecluse_databricks_queries_total{result}` | Queries for the SQL warehouse; `result` is `ok`, `denied`, `unavailable`, `timeout`, `busy`, `too_large`, `canceled` or `error` |
| `ecluse_databricks_query_duration_seconds` | Their duration, the start of the warehouse included |
| `ecluse_cache_stale_total` | Endpoint calls answered with a stale result |

## Start-up requirements outside dev mode

`ecluse serve` fails fast unless all of these hold: `auth.oidc.issuer` set and reachable (discovery),
`server.public_url` a valid http(s) URL, `auth.oidc.client_id` set, the variable named by `auth.oidc.client_secret_env`
non-empty, the variable named by `auth.session_secret_env` at least 32 bytes, and each source configured with exactly
one of `token_env` or `oauth` (an `oauth` source with an `https` endpoint). The variables they name (and any
`azure.*_env`) must be set, otherwise the source does not attach and the server is not ready.
