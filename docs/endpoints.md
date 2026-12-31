# Writing endpoints

An endpoint is one `.sql` file in `endpoints.dir` (the lab uses `lab/endpoints/`). The file name (without `.sql`) is the
endpoint name. A YAML header in `--` comment lines precedes a single `SELECT`:

```sql
-- name: ventes_par_region
-- description: CA mensuel par region pour un pays
-- params:
--   pays: { type: varchar, required: true, description: "Code pays (FR, DE, ES, IT, BE)" }
--   depuis: { type: date, default: "2026-01-01", description: "Date de debut incluse" }
-- roles: [consumer, analyst]
-- cache_ttl: 10m
SELECT region, date_trunc('month', jour) AS mois, sum(montant) AS ca
FROM demo.ventes.commandes
WHERE pays = $pays AND jour >= $depuis
GROUP BY ALL ORDER BY ALL;
```

- `name` must equal the file name and match `^[a-z][a-z0-9_]*$`.
- `params`: each parameter has a `type` (`varchar`, `integer`, `bigint`, `double`, `boolean`, `date` as `YYYY-MM-DD`,
  `timestamp` as RFC 3339), optional `required`, `default` (a string) and `description`. Values are bound as prepared
  parameters, never concatenated. Every `$name` used must be declared and every declared parameter must be used.
- `roles`: who may call it (`consumer`, `analyst`, `admin`; a higher role includes the lower ones). Default: `[consumer]`.
- `cache_ttl`: Go duration; default is `endpoints.default_cache_ttl` (5m). Use `0s` to disable caching.
- `engine`: `duckdb` (default) or `databricks`, which runs the query on a SQL warehouse: see
  [Sensitive tables](#sensitive-tables-endpoints-run-by-databricks).
- `max_stale`: Go duration; reduces `cache.max_stale` for this endpoint (`0s`: never answer with an outdated result during an outage).
- Tables are referenced as `<source name>.<schema>.<table>`; the source name is the `name` in your `sources:` config (`demo` in the lab).
- Validation at load: one `SELECT` statement that prepares successfully. A file that fails it is refused, alone: the other
  endpoints are served. If a previous version of the file was active it stays active, otherwise the endpoint answers 503.
- Refused files are named in the server log with the reason, on the Diagnostic page and by the metric `ecluse_endpoints_refused`
  (alert when it is above 0). Écluse tries them again by itself, after 30 s then less and less often, up to every 10 minutes: a
  grant given back in Databricks needs no restart.

Reload after editing, without restarting:

```sh
docker compose kill -s HUP ecluse                       # SIGHUP (outside Docker: kill -HUP <pid>)
curl -X POST http://127.0.0.1:8080/api/v1/admin/reload  # lab; elsewhere your URL and an admin key; returns {"endpoints": N}
```

When a file is refused the call answers 422 `reload_failed` with the reason; the other files are loaded all the same.

## Sensitive tables: endpoints run by Databricks

DuckDB reads the Delta files directly, so it ignores the row filters and column masks of Unity Catalog. An endpoint with
`engine: databricks` is sent whole to a Databricks SQL warehouse, which applies them:

```sql
-- name: effectifs
-- engine: databricks
-- params:
--   annee: { type: integer, required: true }
SELECT service, count(*) AS n FROM prod.rh.employes WHERE annee = :annee GROUP BY service
```

- The SQL is **Databricks SQL**: tables are `<catalog>.<schema>.<table>` and parameters are written `:name`, not `$name`,
  with a space or an operator before the colon.
  Écluse cannot check it when it loads the file: a mistake shows at the first call.
- **Every caller gets the same rows.** Databricks sees one identity, the service principal of the `databricks` block, and
  applies the filters and masks of that identity. Use `roles` to choose who may call the endpoint.
- Results are **not cached** unless the file sets `cache_ttl`, and never served stale. With `cache_ttl`, a right withdrawn
  in Unity Catalog has no effect on a cached result until it expires.
- Limits: 50 s per query, the start of the warehouse included; about 6 MB of result, and `server.max_rows` (`422` above
  either, never a partial result); timestamps are cut to the millisecond (`CAST(ts AS STRING)` keeps every digit).
- Every uncached call runs on a warehouse, which Databricks bills.

List the tables DuckDB must not read in `sources[].databricks_only`: endpoints run by DuckDB and ad hoc SQL then refuse
them. The real protection is in Unity Catalog: do not grant them to the service principal of the source.
Configuration: [configuration.md](configuration.md#databricks); rights to grant:
[azure-setup.md](azure-setup.md#tables-with-row-filters-or-column-masks).
