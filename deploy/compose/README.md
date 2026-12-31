# Écluse on a VM (Docker Compose)

Écluse runs behind [Caddy](https://caddyserver.com/), which terminates HTTPS. Only Caddy publishes ports; `/metrics`,
`/healthz` and `/readyz` answer 404 through it. Full guide: `docs/installation.md` in the Écluse repository.

1. Generate the configuration in this directory (no secret is asked):
   ```sh
   docker run --rm -it --user "$(id -u):$(id -g)" -v "$PWD:/out" <image> init --target compose --out /out
   ```
   It writes `.env` (image, domain, TLS mode), `ecluse.yaml` and `secrets.env.example`.
2. `cp secrets.env.example secrets.env`, fill it, `chmod 600 secrets.env`. Never commit it.
3. Put your endpoint `.sql` files in `endpoints/`.
4. Check, then start:
   ```sh
   docker compose run --rm ecluse doctor --config /etc/ecluse/ecluse.yaml
   docker compose up -d
   ```

## Public or private access

| `ECLUSE_TLS_MODE` (in `.env`) | Certificate | Network |
|---|---|---|
| `public` | Let's Encrypt, obtained and renewed by Caddy | DNS name pointing to the VM; ports 80 and 443 open from the Internet |
| `company` | Yours: `certs/tls.crt` (full chain) and `certs/tls.key` | Private access: the name resolves to the VM's private IP in your company DNS; no public IP needed |

In `company` mode the key must be readable by Caddy, which runs as root without the capability to bypass file
permissions: make it owned by root and private, never world-readable:

```sh
sudo chown root:root certs/tls.key && sudo chmod 600 certs/tls.key
```

For private access you can also set `ECLUSE_BIND=<private IP>` in `.env` so Caddy listens on that address only.
Écluse itself needs outbound access to `login.microsoftonline.com`, the Databricks workspace and the storage accounts
(or private endpoints).
