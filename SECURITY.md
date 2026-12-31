# Security policy

## Reporting a vulnerability

Please do not open a public issue. Report it privately through GitHub:
**Security → Report a vulnerability** on this repository
([direct link](https://github.com/Samibgh/ecluse/security/advisories/new)).

Say what is affected, how to reproduce it, and the impact you see. You will get an answer within a week.

## Supported versions

Only the latest release receives security fixes.

## Verifying a release

Every image is signed with cosign from the release workflow on `master`. The command is in
[docs/installation.md](docs/installation.md#2-get-the-image-and-the-kit). What Écluse protects, and what it does not:
[docs/security.md](docs/security.md).
