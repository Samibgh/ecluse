# Écluse on AKS

Manifests for Kustomize. HTTPS goes through the AKS **application routing add-on, Gateway API implementation**
(GatewayClass `approuting-istio`), with the certificate taken from Azure Key Vault. Full guide: `docs/installation.md`
in the Écluse repository.

1. Generate the per-install files in this directory (no secret is asked):
   ```sh
   docker run --rm -it --user "$(id -u):$(id -g)" -v "$PWD:/out" <image> init --target kubernetes --out /out
   ```
   It writes `ecluse.yaml`, `secrets.env.example`, `kustomization.yaml` (image pinned) and `gateway.yaml`
   (Gateway, HTTPRoute and the ServiceAccount that reads the certificate). With `--access private`, the gateway gets an
   internal Azure load balancer (private IP of the cluster's virtual network).
2. `cp secrets.env.example secrets.env` and fill it (or use the Key Vault CSI driver / External Secrets).
3. Put your endpoint `.sql` files in `endpoints/` and list them in `kustomization.yaml`.
4. `kubectl kustomize .` to review, then `kubectl apply -k .`

Cluster prerequisites: `--enable-gateway-api --enable-app-routing-istio`, then `az aks approuting enable --nginx None` (it
syncs the certificate; without `--nginx None` it adds a managed NGINX with a public IP), workload identity and OIDC issuer, the Key Vault secrets provider add-on; a managed
identity with **Key Vault Secrets User** on the vault, federated with
`system:serviceaccount:ecluse-gateway:ecluse-gateway-tls`. At least two 2-vCPU nodes.

Namespaces: `ecluse` (Pod Security restricted) for Écluse, `ecluse-gateway` (baseline) for the Gateway and its Envoy
pods, which do not meet restricted. The public image needs no pull secret; a registry that asks
for credentials needs the `ecluse-pull` secret (`init` prints the command). `test.sh` renders the kit with kustomize and checks all of this.
