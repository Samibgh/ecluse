# Azure setup guide

This guide lists what must exist on the Azure / Databricks side before Écluse can serve real data, and the matching
`ecluse.yaml`. Field details are in [configuration.md](configuration.md). The installation itself (kit, `ecluse init`,
`ecluse doctor`, start) is in [installation.md](installation.md): `ecluse init` writes the configuration of section 6
and `ecluse doctor` checks sections 1 to 7 with a fix for each failure.

## What you need

| Need | Purpose |
|---|---|
| Entra app registration "UI" | Browser login (authorization code + PKCE). |
| Entra app registration "API" | Audience for service/dashboard JWTs, with app roles. |
| Entra groups | Map people to Écluse roles. |
| A Databricks service principal, Databricks-managed or Entra-managed (section 5) | Let Écluse list tables and obtain temporary storage credentials. |
| An access connector for Azure Databricks, with a Unity storage credential and external location | Let Unity issue storage credentials for your container (section 4). |

Écluse reads **only tables of the attached catalogs**. Ad hoc SQL and published endpoints both go through a guard
that refuses table functions (`read_parquet`, `delta_scan`, ...) and any table outside an attached catalog, so files on
ADLS that are not registered in Unity Catalog cannot be read, whatever storage credentials are configured. To publish
such files, register them in Unity as external tables first.

You can use a single app registration for both the UI and the API, but two are cleaner: the UI app has a client
secret and a redirect URI, the API app only defines an audience and roles.

## 1. Entra app registration for the UI

1. Entra ID, App registrations, New registration. Supported account type: single tenant.
2. Redirect URI, platform **Web**: `<public_url>/auth/callback`, for example `https://ecluse.example.com/auth/callback`.
   It must match `server.public_url` exactly (https, no path prefix).
3. Certificates & secrets: create a client secret. Put its value in the environment variable named by
   `auth.oidc.client_secret_env`.
4. Token configuration: add the optional **groups** claim to the **ID token** (choose "Security groups", or "Groups
   assigned to the application" to avoid the groups overage described below). Écluse reads roles for a browser user
   from the `groups` claim of the ID token.
5. Note the Application (client) ID: it is `auth.oidc.client_id`. The issuer is
   `https://login.microsoftonline.com/<tenant-id>/v2.0` (`auth.oidc.issuer`).

Limit: if a user belongs to too many groups, Entra sends a `_claim_names` indirection instead of the list. Écluse
does not follow it: that user gets no group role. Assign only the relevant groups to the application to stay under the limit.

## 2. Entra app registration for the API audience

1. New registration "ecluse-api". In Expose an API, set the Application ID URI (default `api://<client-id>`).
2. In the app **manifest**, set `requestedAccessTokenVersion` (shown as `accessTokenAcceptedVersion` in the legacy manifest) to `2`.
   **This is mandatory**: with the default (null / 1), tokens are issued by the v1 issuer `https://sts.windows.net/<tenant>/`
   with a different `aud`, and Écluse, configured for the v2 issuer, rejects every JWT.
3. App roles: create roles whose **Value** is exactly `consumer`, `analyst` or `admin`, allowed member types
   "Applications". Écluse treats a `roles` claim with these values as the caller's roles; other values are ignored.
4. For each calling service (a Streamlit app, a dashboard): create its own app registration with a client secret
   (or federated credential), then API permissions, add the API app's role (application permission), and grant admin consent.
5. `auth.oidc.audience` is the API app's **Application (client) ID** (a GUID), because v2 access tokens carry the client ID
   as `aud`. (The `api://...` URI is what the caller requests as scope: `api://<api-client-id>/.default`.)

A service obtains a token with the client credentials flow against
`https://login.microsoftonline.com/<tenant-id>/oauth2/v2.0/token`, scope `api://<api-client-id>/.default`, and sends it as
`Authorization: Bearer <jwt>`. Alternatively an admin issues an Écluse API key (`ecluse keys create`) and no Entra
configuration is needed for that caller.

## 3. Groups to roles

Create (or reuse) three Entra groups and map their **object IDs** in the configuration:

```yaml
auth:
  oidc:
    issuer: "https://login.microsoftonline.com/<tenant-id>/v2.0"
    client_id: "<ui-app-client-id>"
    audience: "<api-app-client-id>"
    client_secret_env: "ECLUSE_OIDC_CLIENT_SECRET"
  session_secret_env: "ECLUSE_SESSION_SECRET"
  roles:
    consumer: ["<group-id-consumers>"]
    analyst:  ["<group-id-analysts>"]
    admin:    ["<group-id-admins>"]
```

`admin` includes `analyst`, which includes `consumer`. A person with no matching group (and no app role) cannot sign in.

## 4. Storage access (ADLS Gen2)

With Unity Catalog / Databricks, Écluse asks Unity for temporary table credentials (a SAS), and DuckDB then reads the
Delta files from `abfss://`. Leave `azure.*` empty: the Écluse service principal needs **no Azure role** on the
storage. Unity reaches the storage through an **access connector** (its managed identity) registered as a Unity
**storage credential**, used by an **external location** on the container. Give the connector's identity:

- **Storage Blob Delegator** on the **storage account**. Unity signs its SAS with a user delegation key, which
  Azure only issues for a role held at account level: with roles on the container only, Databricks fails with
  `PERMISSION_DENIED: Request for user delegation key is not authorized`.
- On the **container**: **Storage Blob Data Contributor** if Databricks writes the tables there, or
  **Storage Blob Data Reader** with the external location marked **"Limit to read-only use"** if it only reads them.
  Reader is enough for Écluse's reads.

Vended credentials only work for tables on your own storage, not on the workspace's default storage (section 5).

`azure.*` (direct credentials) has **no effect on Databricks reads**: DuckDB's `unity_catalog`
extension always requests temporary table credentials (the read fails if Unity refuses them, even with `azure.*`
set) and reads with them (the read succeeds with an `azure.*` service principal that holds no storage role). Do not
configure it for Databricks: it only adds a secret to protect.

Grant read only: Écluse attaches catalogs read-only, but least privilege on storage is the actual boundary.

## 5. Databricks / Unity Catalog credential

0. Choose the kind of service principal. Azure Databricks has two:
   - **Databricks-managed**: created in Databricks (Settings → Identity and access → Service principals → Add →
     Databricks managed). It exists only in Databricks. Databricks recommends it when the identity only talks to
     Databricks, which is Écluse's case: Écluse needs no Azure role (section 4).
   - **Entra-managed**: an Entra app registration (the application, in the Azure portal or with `az ad app create`)
     added to Databricks by its Application (client) ID (Add → Microsoft Entra ID managed). Use it when your
     organisation requires every identity to live in Entra.

   Both work with Écluse **unchanged**, as long as the secret is a **Databricks OAuth secret** created in Databricks
   (step 1). Écluse requests its token from `<workspace>/oidc/v1/token`, which does not accept the client secret of
   the Entra app registration. Écluse does not support Entra tokens for Databricks (client credentials against
   `login.microsoftonline.com` with scope `2ff814a6-3304-4ab8-85cb-cd0e6f879c1d/.default`). Such a token could not
   be restricted to the `unity-catalog` scope.

   Give the service principal the **`workspace-consume`** entitlement (Configurations tab: "Consumer access"), the
   narrowest one Databricks accepts here. Without any of `workspace-consume`, `workspace-access` or
   `databricks-sql-access`, every Unity API call answers 403 `This API is disabled for users without the
   databricks-sql-access or workspace-access or workspace-consume entitlements` and the source never attaches
   (a service principal created through the SCIM API has no entitlement).
1. Create the service principal in the Databricks account/workspace for Écluse. Preferred: generate an **OAuth secret** for
   it (Settings → Identity and access → Service principals → Secrets) and configure `sources[].oauth` with the
   variables holding its client ID (the service principal's application ID) and secret: Écluse obtains short-lived
   tokens itself and renews them, so no long-lived token gives access to the workspace. Alternative: a personal access
   token of the service principal in the variable named by `sources[].token_env`.

   Secret scope: choose **Full access** for Unity Catalog (scope `unity-catalog`) and set
   `sources[].oauth.scope: "unity-catalog"`. A **Read** secret (`unity-catalog:read`) is not enough: it lists the
   tables, but reading one needs temporary table credentials, and Databricks refuses that call with 403
   (`Invalid scope, required scopes: unity-catalog`). The scope only bounds which APIs the token may call; the grants
   below still bound what the service principal can do. Without `oauth.scope`, Écluse requests `all-apis`, which the
   secret must then allow.

   Rotation: secrets have a limited lifetime. Generate the new secret, update the variable, restart Écluse (it reads
   the variable from its own environment), check `/readyz`, then delete the old secret (Secrets tab → delete). A token
   already issued stays valid until it expires (at most one hour): to cut access at once, also revoke the grants.
2. Grant it on the catalog: `USE CATALOG`, on each schema `USE SCHEMA` and `SELECT` on the tables to publish.
3. External engines can only get credentials if the schema allows it: grant **`EXTERNAL USE SCHEMA`** on every schema Écluse
   reads, and enable "External data access" on the metastore.
   ```sql
   GRANT USE CATALOG ON CATALOG my_catalog TO `<application-id>`;
   GRANT USE SCHEMA, SELECT ON SCHEMA my_catalog.ventes TO `<application-id>`;
   GRANT EXTERNAL USE SCHEMA ON SCHEMA my_catalog.ventes TO `<application-id>`;
   ```
   A service principal is named by its **application ID** in `GRANT`. Only the catalog owner can grant
   `EXTERNAL USE SCHEMA`. The grant and its revocation take effect at once: Écluse requests credentials for every
   query, so a revoked schema fails on the next query, without a restart.

   "External data access" needs a **metastore admin**. On a metastore Azure created automatically, nobody is metastore
   admin at first (the owner is a system identity), and even workspace admins get `User is not a metastore admin`.
   An **account admin** sets one in the account console (`https://accounts.azuredatabricks.net`, Catalog → the
   metastore → Metastore admin). On a new Databricks account, the first account admin is an Entra **Global
   Administrator** who signs in to that console. A personal Microsoft account (gmail, outlook...) added to the tenant
   cannot sign in there: the console sends it to Microsoft's consumer tenant ("The selected user account does not
   exist in tenant 'Microsoft Services'"). Sign in with a member account of the tenant (`...@<tenant>.onmicrosoft.com`)
   instead; a temporary one can be deleted afterwards.
   Grant only the schemas Écluse should publish: every caller of Écluse can potentially read what this service
   principal reads (see the [security notes](security.md#notes)).

Tables on the workspace's **default storage** (Databricks-managed storage, the only storage of Databricks Free Edition)
cannot be read by Écluse. Databricks refuses `GRANT EXTERNAL USE SCHEMA` on such schemas (`SCHEMA_DB_STORAGE`), and
refuses storage credentials for such tables even with the grant on the catalog and external data access enabled
(`EXTERNAL_ACCESS_NOT_ALLOWED_FOR_TABLE`, kind `TABLE_DB_STORAGE`). Only external tables and managed tables on your
own storage (`TABLE_EXTERNAL`, `TABLE_DELTA_EXTERNAL`, `TABLE_DELTA`) can be read.

### Tables with row filters or column masks

DuckDB reads the Delta files directly and would ignore these policies; Databricks refuses storage credentials for such
tables. To publish them, let a SQL warehouse run the endpoint
([endpoints run by Databricks](endpoints.md#sensitive-tables-endpoints-run-by-databricks)):

1. Create a **second service principal**, used only for this. With the one of the source, DuckDB would have the same rights.
2. Give it the `workspace-consume` entitlement, and **CAN USE** on the warehouse (its page → Permissions). Choose a
   **serverless** warehouse with a short auto-stop: it starts in a few seconds and is billed only while it runs.
3. Generate an OAuth secret for it with the scope **`sql:restricted-query`**: Databricks then refuses every statement that
   writes, even if a grant allows it.
4. Grant it the tables to publish, and take them away from the service principal of the source:
   ```sql
   GRANT USE CATALOG ON CATALOG my_catalog TO `<databricks-application-id>`;
   GRANT USE SCHEMA ON SCHEMA my_catalog.rh TO `<databricks-application-id>`;
   GRANT SELECT ON TABLE my_catalog.rh.employes TO `<databricks-application-id>`;
   REVOKE SELECT ON TABLE my_catalog.rh.employes FROM `<source-application-id>`;
   ```
   A `SELECT` granted on the schema or the catalog still applies to the table: in that case, grant the source its tables one by
   one. `EXTERNAL USE SCHEMA` is not needed here.
5. Filters and masks apply to this second service principal: in their functions, `is_account_group_member` looks at
   **its** groups, not at those of the person who calls Écluse.
6. Add the [`databricks`](configuration.md#databricks) block, and the tables to `sources[].databricks_only`.

`ecluse doctor` runs `SELECT 1` on the warehouse and warns when the service principal of the source can still get the files of
a `databricks_only` table (20 tables at most, the result says so). It names the entries that match no table it can see:
check their spelling, since a misspelt entry protects nothing. The Diagnostic page also warns when an endpoint run by DuckDB reads a table with a filter or a
mask, set on the table or by a tag policy (ABAC). Databricks refuses the files of these tables to DuckDB in both cases.

## 6. Matching `sources` configuration

```yaml
sources:
  - name: uc                                   # alias used in SQL: uc.ventes.commandes
    type: unity_catalog
    endpoint: "https://adb-1234567890123456.7.azuredatabricks.net"   # workspace URL
    catalog: "my_catalog"
    oauth:                                     # service principal OAuth secret (or token_env: "UC_TOKEN" for a PAT)
      client_id_env: "UC_CLIENT_ID"
      client_secret_env: "UC_CLIENT_SECRET"
      scope: "unity-catalog"                   # must be assigned to the secret, see section 5
    allowed_prefixes:
      - "abfss://container@account.dfs.core.windows.net/"            # sandbox allow-list
```

No `azure:` block: on Databricks it is not used (section 4).

`allowed_prefixes` must be the `abfss://<container>@<account>.dfs.core.windows.net/` locations of the tables' storage
(shown in Unity as the table storage location). If a prefix is missing, reads of that location fail once the sandbox is locked
(`Permission Error: Cannot access file "abfss://..." - file system operations are disabled by configuration`).
Écluse adds the `endpoint` to the allow-list automatically.

## 7. Network

### Outbound (egress)

Écluse needs outbound HTTPS (443) to:

| Host | Why | When |
|---|---|---|
| `login.microsoftonline.com` | OIDC discovery and signing keys (JWKS), user sign-in code exchange. Discovery runs at start-up: unreachable, the server does not start. | Outside dev mode. |
| The Databricks workspace URL (`adb-<id>.<n>.azuredatabricks.net`) | OAuth token (`/oidc/v1/token`), catalog listing and temporary table credentials (Unity REST API); SQL statements (`/api/2.0/sql/statements/`) for endpoints run by Databricks. | Always. |
| `<account>.dfs.core.windows.net` | Listing the Delta log (`abfss://`, ADLS Gen2 API). | Always, for each storage account of the published tables. |
| `<account>.blob.core.windows.net` | Reading the Parquet data files: DuckDB's `azure` extension opens them through the Blob endpoint, even for `abfss://` paths. | Always, for each storage account. Required, not optional. |

No other outbound access is needed at run time: the container image ships the DuckDB extensions and turns off their
automatic download, so `extensions.duckdb.org` is reached only when the image is built.

Firewalls on the Azure side must let Écluse in:

- **Storage account firewall.** If public network access is limited to selected networks, add the public IP Écluse
  leaves from (for example a NAT gateway on AKS), or reach the account through **private endpoints** from Écluse's
  VNet: one for `dfs` and one for `blob`, with the matching private DNS zones (`privatelink.dfs.core.windows.net`,
  `privatelink.blob.core.windows.net`). The Unity-vended SAS does not bypass the firewall: if
  Écluse's IP is not allowed, the storage answers 403 (`Error performing list request ... 403
  Forbidden`), while Unity still issues the SAS.
  The firewall applies to Databricks too. With "Deny" + "Allow trusted Azure services" + a resource instance rule for
  the access connector, a **serverless** SQL warehouse can no longer read the tables (`This Azure storage request is
  not authorized ... 'Firewalls and virtual networks'`): serverless compute needs a network
  connectivity configuration (NCC) with private endpoints to the account. Before closing the firewall, a Databricks account
  admin (workspace and account on the Premium plan):
  1. creates an NCC in the workspace's region, with one private endpoint rule for `dfs` and one for `blob`, and attaches
     it to the workspace;
  2. approves both requests on the storage account (Networking → Private endpoint connections), and waits for `ESTABLISHED`;
  3. **stops and starts the SQL warehouse**: one that was already running timed out on every table (endpoints answered 504)
     until it was restarted, although `SELECT 1`, hence `doctor`, passed.

  This works with the account's public access disabled: Écluse uses its own private endpoints, the warehouse those of the
  NCC. The NCC endpoints are billed by the hour; an attached NCC could not be detached through the API.
- **Databricks IP access lists or Private Link.** Microsoft's credential vending documentation requires the workspace
  URL to be reachable from the external engine: add Écluse's egress IP to the workspace IP access list, or use the
  workspace's front-end private endpoint from Écluse's VNet (private DNS zone
  `privatelink.azuredatabricks.net`).

### Outbound proxy

Every part of Écluse that goes out (Entra, the Databricks token and Unity API, and DuckDB's reads of the storage)
follows the usual variables `HTTPS_PROXY`, `HTTP_PROXY` and `NO_PROXY` (upper or lower case). Hosts reached through
private endpoints must be in `NO_PROXY`, so they are reached directly rather than through the proxy.

Compose: put them in `secrets.env`, next to the secrets (they are read by the `ecluse` container only):

```sh
HTTPS_PROXY=http://proxy.corp.example:3128
HTTP_PROXY=http://proxy.corp.example:3128
# storage through private endpoints; add .azuredatabricks.net with Private Link (no comment after a value)
NO_PROXY=.core.windows.net,localhost,127.0.0.1
```

The proxy must allow `login.microsoftonline.com` and the workspace URL, and the storage accounts unless they are in
`NO_PROXY`. Docker itself needs the proxy to pull the images (Écluse and Caddy): set it for the Docker daemon
(`/etc/systemd/system/docker.service.d/proxy.conf`), or copy the images to a registry inside your network.
With public access (Let's Encrypt) behind a proxy, Caddy needs it too: add `HTTPS_PROXY` and `NO_PROXY` to the
`environment` of the `caddy` service in `compose.yaml`.

AKS: configure the cluster's HTTP proxy (`--http-proxy-config`); it sets these variables in the pods too. Add the
private-endpoint hosts (`.core.windows.net`, and `.azuredatabricks.net` with Private Link) to its `noProxy`. Without
that feature, set them on the `ecluse` container with a kustomize patch.

### Inbound (ingress)

Browsers and services call Écluse; Entra never does (the sign-in callback is a browser redirect), so only the users'
networks need to reach the ingress.

`/healthz`, `/readyz` and `/metrics` are **unauthenticated** and served **on the same port** as the UI and the API.
Exposing only the port is therefore not enough: the ingress must **refuse these paths** (route only `/` and `/api`
from outside, or add an explicit deny rule for the three paths). Probes and Prometheus reach them through the
ClusterIP service, which is internal. The install kit does it: Caddy answers 404 (VM), and the AKS route redirects the
three paths to `/` ([installation.md](installation.md#7-start)).
