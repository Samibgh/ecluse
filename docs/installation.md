# Installation guide

This guide installs Écluse from its published image and the install kit, without the source code. The order is:
choose a target, prepare Azure, generate the configuration with `ecluse init`, add the secrets, check everything with
`ecluse doctor`, start, create the first admin. Field reference: [configuration.md](configuration.md). Detailed Azure
and Databricks prerequisites: [azure-setup.md](azure-setup.md).

## 1. Choose the target

| | VM with Docker Compose | AKS |
|---|---|---|
| For | One team, one instance, simplest operations | Organisations that already run AKS |
| HTTPS | Caddy, in the kit | AKS application routing add-on, **Gateway API** implementation (`approuting-istio`) |
| Certificate, public access | Let's Encrypt, automatic | Your certificate in Azure Key Vault |
| Certificate, private access | Your certificate files (`certs/`) | Your certificate in Azure Key Vault, internal load balancer |
| Store (API keys, history) | Docker volume on the VM disk | Azure Disk (`ReadWriteOnce`) |
| Kit directory | `compose/` | `kubernetes/` |

**Public or private access.** Both targets support both. *Public*: the URL resolves on the Internet and the entry
point has a public IP. *Private*: the URL resolves only in your company DNS (or an Azure private DNS zone) to a private
IP; users come through the company network (VPN, ExpressRoute, peering). Entra works the same in both cases: it never
calls Écluse, the sign-in callback is a browser redirect, so the redirect URI only has to be `https`, not reachable from
the Internet. What changes is the certificate: Let's Encrypt needs Internet reachability, so private access uses your
company certificate.

In both cases Écluse needs **outbound** HTTPS to `login.microsoftonline.com`, the Databricks workspace and the storage
accounts (`dfs` and `blob`), or private endpoints for them: see [azure-setup.md § Outbound](azure-setup.md#outbound-egress).
Behind a company proxy, see [azure-setup.md § Outbound proxy](azure-setup.md#outbound-proxy).

Not provided: Azure Container Apps (its only persistent storage is a network share, unreliable for the SQLite store).

## 2. Get the image and the kit

Each release publishes:

- the image `ghcr.io/samibgh/ecluse:<version>` (amd64 and arm64), **signed** with cosign (keyless, from the release
  workflow) with an SBOM and SLSA provenance;
- on the GitHub release: `ecluse-kit-<version>.tar.gz` (the kit), the `ecluse` binaries and `SHA256SUMS`. The release
  notes give the image **digest**.

The image and the release are public. Download the kit and check it:

```sh
V=<version>   # e.g. v0.2.0, see https://github.com/Samibgh/ecluse/releases
curl -fLO https://github.com/Samibgh/ecluse/releases/download/$V/ecluse-kit-$V.tar.gz
curl -fLO https://github.com/Samibgh/ecluse/releases/download/$V/SHA256SUMS
sha256sum -c SHA256SUMS --ignore-missing
tar xzf ecluse-kit-$V.tar.gz && cd ecluse-kit-$V
```

On AKS, the cluster pulls the public image directly. To keep images inside your network, copy it to your Azure
Container Registry (see [deployment.md](deployment.md#copy-the-image-to-azure-container-registry)) and attach the registry
to the cluster.

Always pin the image by version **and digest** (`ghcr.io/samibgh/ecluse@sha256:...`), never `latest` (no `latest` tag
is published). Verify the signature before the first use and at each upgrade:

```sh
cosign verify ghcr.io/samibgh/ecluse@<digest> \
  --certificate-identity https://github.com/Samibgh/ecluse/.github/workflows/release.yml@refs/heads/master \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com
```

The signature lives in GHCR: an image copied to ACR keeps the same digest, verify it against GHCR.

## 3. Prepare Azure, Entra and Databricks

Follow [azure-setup.md](azure-setup.md) sections 1 to 7. Summary, with the usual traps:

| What | Where | Trap |
|---|---|---|
| Entra app "UI": redirect URI `<url>/auth/callback`, client secret, `groups` claim in the ID token | § 1 | |
| Entra app "API": `requestedAccessTokenVersion: 2`, app roles `consumer` / `analyst` / `admin` | § 2 | v1 tokens are rejected: `doctor` checks the v2 issuer |
| Three Entra groups, mapped to the roles | § 3 | |
| Access connector, storage credential, external location on your container | § 4 | **Storage Blob Delegator on the storage account**, not only roles on the container |
| Databricks service principal with a Databricks OAuth secret (scope `unity-catalog`), grants `USE CATALOG`, `USE SCHEMA`, `SELECT`, `EXTERNAL USE SCHEMA` | § 5 | **`workspace-consume` entitlement** on the service principal |
| "External data access" on the metastore | § 5 | Needs a **metastore admin**, set by an account admin in the account console; a **personal Microsoft account cannot sign in there**: use a member account of the tenant |
| A new workspace | | Wait **about 15 minutes** after creation: before that its sign-in loops and its API answers errors |
| Tables | § 5 | Tables on the workspace **default storage** cannot be read by external engines: use your own ADLS |

AKS only, for the HTTPS entry (once per cluster). On a subscription that never ran AKS, register the providers first
(otherwise `MissingSubscriptionRegistration`):

```sh
az provider register -n Microsoft.ContainerService --wait
az provider register -n Microsoft.KeyVault --wait
az provider register -n Microsoft.ManagedIdentity --wait
az aks update -g <rg> -n <cluster> --enable-gateway-api --enable-app-routing-istio \
  --enable-oidc-issuer --enable-workload-identity
az aks enable-addons -g <rg> -n <cluster> --addons azure-keyvault-secrets-provider
az aks approuting enable -g <rg> -n <cluster> --nginx None
```

The last command installs the operator that copies the certificate from Key Vault to the gateway: without it, the gateway
answers with a certificate of its own that no browser trusts. Keep `--nginx None`: by default the command also deploys
a managed NGINX ingress controller with its own **public** load balancer. If it already ran without it:
`az aks approuting update -g <rg> -n <cluster> --nginx None`.

Sizing: AKS system pods already request about 90 % of the CPU of one 2-vCPU node. Plan at least two 2-vCPU nodes, or
one 4-vCPU node, for Écluse and the gateway's Envoy pods.

Then put the certificate of your Écluse host name in Azure Key Vault (imported, CA-signed), create a user-assigned
managed identity with **Key Vault Secrets User** on that vault, and federate it with the ServiceAccount the kit
creates in the gateway's namespace, `ecluse-gateway`:

```sh
az identity federated-credential create -g <rg> --identity-name <identity> --name ecluse-gateway-tls \
  --issuer "$(az aks show -g <rg> -n <cluster> --query oidcIssuerProfile.issuerUrl -o tsv)" \
  --subject system:serviceaccount:ecluse-gateway:ecluse-gateway-tls --audiences api://AzureADTokenExchange
```

Note the certificate URI **without version** (`https://<vault>.vault.azure.net/certificates/<name>`) and the identity's
client ID: `init` asks for both.

## 4. Generate the configuration: `ecluse init`

From the kit directory of your target (`compose/` or `kubernetes/`):

```sh
docker run --rm -it --user "$(id -u):$(id -g)" -v "$PWD:/out" \
  ghcr.io/samibgh/ecluse@<digest> init --target compose --out /out      # or --target kubernetes
```

`--user` lets the container (which otherwise runs as uid 10001) write to your directory. `init` asks, in this order,
and checks each answer's shape before the next one: target, access (`public` or `private`), the URL users type (https,
no path), Entra tenant, UI and API app client IDs, the three group object IDs, Databricks workspace URL, catalog,
service principal application ID, the `abfss://` storage prefixes of your tables, the pinned image, and for Kubernetes
the Key Vault certificate URI and the identity's client ID.

**No secret is asked or written.** It writes:

| Target | Files |
|---|---|
| compose | `ecluse.yaml`, `secrets.env.example`, `.env` (image, domain, TLS mode) |
| kubernetes | `ecluse.yaml`, `secrets.env.example`, `kustomization.yaml` (image pinned), `gateway.yaml` (Gateway, HTTPRoute, ServiceAccount) |

It refuses to overwrite an existing file without `--force`, and writes nothing if a file cannot be written. At the
end it prints what remains, including the exact redirect URI to declare on the Entra UI app.

For automation, every question has a flag and `--non-interactive` refuses to ask (exit code 2, listing the missing
flags): `ecluse init --help`.

## 5. Secrets

`secrets.env.example` lists every variable, with empty secret values and where each one comes from:

| Variable | Value |
|---|---|
| `ECLUSE_SESSION_SECRET` | At least 32 random bytes: `openssl rand -base64 48` |
| `ECLUSE_OIDC_CLIENT_SECRET` | Client secret of the Entra UI app |
| `UC_CLIENT_ID` | Application ID of the Databricks service principal (pre-filled, not a secret) |
| `UC_CLIENT_SECRET` | Databricks OAuth secret of the service principal (scope `unity-catalog`) |

```sh
cp secrets.env.example secrets.env && chmod 600 secrets.env    # then fill it; never commit it
```

One `KEY=value` per line, no quotes, no trailing comment. On AKS, prefer providing the `ecluse-secrets` Secret from
Azure Key Vault (Secrets Store CSI driver or External Secrets) and remove the `secretGenerator` from
`kustomization.yaml`.

## 6. Check: `ecluse doctor`

`doctor` reads the configuration and the secrets like the server, runs twelve checks in order and prints, for each
failure, the fix and the section of the guide. It changes nothing. A check whose prerequisite failed is skipped.
Exit code 0 when nothing failed, 1 otherwise; `--json` for a machine-readable report.

```sh
# compose
docker compose run --rm ecluse doctor --config /etc/ecluse/ecluse.yaml
# AKS, once deployed (section 7)
kubectl -n ecluse exec deploy/ecluse -- ecluse doctor --config /etc/ecluse/ecluse.yaml
```

| # | Check | Typical failure → fix |
|---|---|---|
| 1 | `config`: every variable named in the configuration is set; session secret long enough | Variable missing → set it in `secrets.env` |
| 2 | `oidc`: v2 issuer, discovery answers | v1 issuer → `requestedAccessTokenVersion: 2`; unreachable → tenant ID, egress |
| 3 | `token`: Databricks OAuth token for the configured scope | `invalid_client` → new secret; `access_denied` → secret with scope `unity-catalog` |
| 4 | `unity-access`: the Unity API answers | 403 naming the entitlement → `workspace-consume`; 403 not from Unity Catalog → workspace IP access list, Private Link or proxy |
| 5 | `catalog`: schemas and tables visible (the first 50 schemas, up to 1000 objects each; the result says when there are more) | Nothing visible → `USE CATALOG`, `USE SCHEMA`; no table with storage in a schema → warning |
| 6 | `external-access`: external data access on the metastore, confirmed by a table that gets credentials | Disabled → a metastore admin enables it; no table got credentials → warning, see `credentials` |
| 7 | `credentials`: temporary credentials, one table per schema | `PERMISSION_DENIED` → `EXTERNAL USE SCHEMA`; tag policy (ABAC) → `databricks_only`; default storage → move the table |
| 8 | `prefixes`: table locations covered by `allowed_prefixes` | Proposes the exact `abfss://<container>@<account>.dfs.core.windows.net/` to add |
| 9 | `read`: the table's `dfs` and `blob` hosts answer, then one row read through the engine | Host unreachable → egress or private endpoint for that host; delegation key → Storage Blob Delegator; 403 → storage firewall |
| 10 | `databricks`: `SELECT 1` on the SQL warehouse, only with a `databricks` block (it starts the warehouse, which is billed) | 403 → `workspace-consume` and `CAN USE`; 404 → `warehouse_id`; token refused → secret with scope `sql:restricted-query` |
| 11 | `sensitive-tables`: the source cannot get the files of the `databricks_only` tables; on the Diagnostic page, no endpoint run by DuckDB reads a table with a filter or a mask | Warning → revoke `SELECT` from the service principal of the source |
| 12 | `warnings`: settings that load but do nothing, or do not fit | `azure:` block on a Databricks source; dev mode; container memory limit below what Écluse may use |

Next to a running server, `doctor` uses its own temporary directory and a 512MB memory limit, so it does not
disturb the server's queries; on a running server the Diagnostic page (section 9) gives the same report.

No output ever contains a secret value or a raw error message from Databricks, Azure or DuckDB: only names, HTTP
statuses and filtered error codes.

## 7. Start

### VM (compose)

Point the DNS name to the VM: a public record and ports 80 and 443 open (public access), or a record in your company
DNS to the VM's private IP (private access; put your certificate in `certs/tls.crt`, full chain, and `certs/tls.key`,
then `sudo chown root:root certs/tls.key && sudo chmod 600 certs/tls.key`: Caddy runs as root without the capability
to bypass file permissions, and the key must not be world-readable).
Put your endpoint `.sql` files in `endpoints/`, then:

```sh
docker compose up -d
docker compose logs -f ecluse        # until "endpoints loaded"
```

Only Caddy publishes ports; it answers 404 on `/metrics`, `/healthz` and `/readyz`. With private access you can set
`ECLUSE_BIND=<private IP>` in `.env` so Caddy listens on that address only. See `compose/README.md`.

### AKS

Two namespaces: `ecluse` for Écluse, under Pod Security `restricted`; `ecluse-gateway` for the Gateway, its
ServiceAccount and the Envoy pods AKS creates for it (`baseline`: those pods do not meet `restricted`). The Gateway's
HTTPS listener (port 443) only accepts routes from `ecluse`; its HTTP listener (port 80) only redirects to HTTPS
(`301`, route `ecluse-https-redirect` in `ecluse-gateway`), so a user who types `http://` lands on the HTTPS address. Like Caddy on the VM, the route sends
`Strict-Transport-Security: max-age=31536000` (HSTS): for a year after a visit, the browser only uses HTTPS for this
host name and offers no way past a certificate error, so the certificate must be valid and trusted by every user's
device (company CA included, for private access).

The public image needs no pull secret. For a registry that asks for credentials (other than an ACR attached to the
cluster), `init` prints how to create the `ecluse-pull` secret: create it first.
Put your endpoint `.sql` files in `endpoints/` and list them in `kustomization.yaml` (`ecluse-endpoints`), then:

```sh
kubectl kustomize .                  # review
kubectl apply -k .
kubectl -n ecluse rollout status deploy/ecluse
kubectl -n ecluse-gateway wait --for=condition=programmed gateway/ecluse --timeout=300s
kubectl -n ecluse-gateway get gateway ecluse -o jsonpath='{.status.addresses[0].value}'
```

The certificate must be in Key Vault: AKS syncs it into the `ecluse-gateway` namespace with the federated identity, one to
two minutes after the first `apply`. `programmed` does not prove it: check that
`kubectl -n ecluse-gateway get secret kv-gw-cert-ecluse-https` finds the certificate. If not, `kubectl -n ecluse-gateway
describe gateway ecluse` and the pod `kv-gw-cert-ecluse-https-…` name the cause (operator, federation, role on the vault). Use a CA-signed certificate (a self-signed one works only for a test, with a
browser warning). The gateway's load balancer also exposes Istio's status port 15021: it answers only whether Envoy is
ready, nothing from Écluse; restrict it in the network security group if your policy requires it.

Create the DNS record of your host name to that address (public DNS, or your private zone for private access). The
route sends `/metrics`, `/healthz` and `/readyz` back to `/`: they are never served through the gateway. Sizing: the kit
sets a 6Gi memory limit, enough for the default settings (5.8 GB at worst, see
[configuration.md § Memory](configuration.md#memory)); raise it with `engine.memory_limit`, and keep the `/tmp` volume above
`engine.max_temp_size`.

## 8. First admin

Browser users get their role from their Entra group: a member of the admin group signs in at the URL and is admin.

For applications, create an API key in the running container (shown once):

```sh
docker compose exec ecluse ecluse keys create --config /etc/ecluse/ecluse.yaml --name admin --roles admin --expires 720h
kubectl -n ecluse exec deploy/ecluse -- ecluse keys create --config /etc/ecluse/ecluse.yaml --name admin --roles admin --expires 720h
```

## 9. Diagnostic page

Admins find **Diagnostic** in the menu: it runs the same checks as `ecluse doctor` against the running server and
shows the fixes. It is read-only, runs one diagnostic at a time and at most one per minute, and keeps the last report
in memory only.

## 10. Upgrades, backups, secret rotation

**Upgrade.** Verify the new image's signature, then change the pinned image: `ECLUSE_IMAGE` in `.env` and
`docker compose up -d`, or `images:` in `kustomization.yaml` and `kubectl apply -k .`. There is a short interruption
(one instance). Run `doctor` afterwards.

**Backup.** The store is one SQLite file (`/var/lib/ecluse/ecluse.db`). Compose: stop Écluse and archive the volume:

```sh
docker compose stop ecluse
docker run --rm -v ecluse_ecluse-state:/s:ro -v "$PWD:/b" busybox tar czf /b/ecluse-store.tgz -C /s .
docker compose start ecluse
```

AKS: Azure Disk snapshots (or Velero). A file copy while Écluse runs needs the `-wal` file too.

**Secret rotation.** Create the new secret (Entra client secret, Databricks OAuth secret), update `secrets.env` (or
Key Vault), then `docker compose up -d` or `kubectl apply -k .` (the pod restarts with the new values), check with
`doctor`, and only then delete the old secret. A Databricks token already issued stays valid until it expires (at
most one hour): to cut access at once, also revoke the grants. Changing `ECLUSE_SESSION_SECRET` signs everyone out.
