# Security

## Container

The container runs as non-root (uid/gid 10001) with a read-only root filesystem; writable paths are `/var/lib/ecluse`
(store) and `/tmp` (`engine.temp_dir`, default `/tmp/ecluse`, capped by `engine.max_temp_size`). It speaks plain HTTP:
TLS is terminated in front (Caddy or the AKS gateway in the kit). To build the image yourself: `make docker`
([deployment.md](deployment.md)).

## Notes

- **Never use dev mode outside the lab.** It disables authentication entirely (`dev: true` or `ECLUSE_DEV=true`).
- Keep `/metrics`, `/healthz` and `/readyz` off the public ingress: they are unauthenticated.
- `server.public_url` must be `https` and have **no path prefix**: the OIDC redirect is `<public_url>/auth/callback` and the login cookie is `Secure`.
- The session secret must be at least 32 random bytes (the server refuses to start otherwise).
- The Entra API app must issue **v2 access tokens** (`accessTokenAcceptedVersion: 2`, `requestedAccessTokenVersion` in the current manifest),
  or every JWT is rejected.
- `engine.temp_dir` (default `/tmp/ecluse`) must be a dedicated directory (DuckDB is allowed to access it) and must not contain the store database (checked at load time). Its size is capped by `engine.max_temp_size` (default `10GB`, shared by the two engines).
  The store file is created with mode 0600.
- Releases are manual, from `master` only, after approval: a cosign-signed image on GHCR, with an SBOM and SLSA provenance, and no `latest` tag.
- Ad hoc SQL limits: one read-only statement; table functions (`read_csv`, `glob`, `delta_scan`, ...) and any table that is not
  `<attached source>.<schema>.<table>` are refused; recursive CTEs are refused. The same guard applies to endpoint files.
  DuckDB runs with external access disabled, but the sandbox must allow the Unity endpoint and the `allowed_prefixes`, so treat it
  as defence in depth and give the Unity credential least privilege.
- **DuckDB does not enforce Unity Catalog row filters and column masks.** It reads the Delta files directly from storage.
  Databricks refuses storage credentials for a table that has one, policies set by tags
  included. Publish such tables with `engine: databricks`
  ([details](endpoints.md#sensitive-tables-endpoints-run-by-databricks)), and list them in `databricks_only`.
- **`databricks_only` is a guard inside Écluse, by table name.** It does not see a copy of the table, nor the same table
  shared through another catalog. Revoke `SELECT` from the service principal of the source as well.
- **Unity Catalog sees one identity: the Écluse service principal** (two with a `databricks` block, one per use). Every caller who reaches Écluse can potentially
  read what that principal can read, so access control is Écluse's roles and endpoints, not per-user Unity grants.
  Grant the principal only the schemas to publish, keep the `analyst` role (ad hoc SQL) for people allowed to see all
  of them, and give applications `consumer` keys with an expiry.
- **Databricks audit logs show the service principal, not the end user.** Who ran what is in Écluse's own query
  history and audit (store database).
- **Data at rest on the Écluse host.** Results are cached in memory, and DuckDB may spill query data to
  `engine.temp_dir` (mode 0700, not encrypted). Run Écluse on an encrypted disk.
- Rotate the service principal's OAuth secret and delete the old one: see [azure-setup.md](azure-setup.md#5-databricks--unity-catalog-credential).
- The lab does **not** cover the real Azure path (`abfss://` with SAS vended by Unity/Databricks, `azure` secrets, Entra login).
  It uses Unity OSS with local files; the real path is described in [azure-setup.md](azure-setup.md).
- Écluse reads only tables registered in the attached catalogs: files on ADLS outside Unity Catalog cannot be queried.
