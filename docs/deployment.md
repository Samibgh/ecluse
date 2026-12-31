# Deployment notes

**To install Écluse, follow [installation.md](installation.md)**: target choice (VM with Docker Compose, or AKS),
image and kit, `ecluse init`, secrets, `ecluse doctor`, start, first admin, upgrades and backups. This page keeps the
topics the guide only links to.

## Build the image yourself

`make docker` builds `ecluse:dev` from `deploy/Dockerfile` (network needed at build time to bundle the DuckDB
extensions). Use it for the lab and for tests; installations use a released, signed image.

## Copy the image to Azure Container Registry

To keep images inside your network, import the released image into your registry, pinned by digest:

```sh
az acr import --name <registry> --source ghcr.io/samibgh/ecluse@<digest> --image ecluse:<version>
```

The copy keeps the same digest. The cosign signature stays in GHCR: verify the image there before you import it.

## Backups

The store (API keys, query history, audit) is one SQLite file in WAL mode, `/var/lib/ecluse/ecluse.db`.

- Compose: stop Écluse and archive the `ecluse_ecluse-state` volume ([installation.md § 10](installation.md#10-upgrades-backups-secret-rotation)).
- AKS: Azure Disk snapshots of the `ecluse-store` volume, or Velero.

A file copy while Écluse is running needs the `-wal` file too.

## Not provided: Azure Container Apps

Container Apps only offers network file shares (Azure Files) as persistent storage. The store is SQLite in WAL mode,
which is not reliable on a network share: API keys, query history and audit would be lost or corrupted. Use a VM or AKS.

## Not for production: the bare binary

`make build` and `ecluse extensions install --dir <dir>` (network needed) give a binary that runs without Docker. It
is fine for local tests; for production use the image, which already runs as a non-root user with a read-only root
filesystem and bundled extensions.
