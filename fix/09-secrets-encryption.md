# 09 Kubernetes secrets encryption

| | |
|---|---|
| Branch | `harden/secrets-encryption` |
| Needs | 07 is strongly advised, so there is a backup first |
| Main files | `install.sh`, `USER_GUIDE.md`, `internal/web` settings page |

## Goal

Secrets are sealed in Postgres and then written to the cluster as Kubernetes
Secrets. Encrypt them in the cluster's datastore too, so that a copy of that database
does not expose them.

This does not cover a copy of the whole disk, or of the K3s data directory, which an
earlier version of this file promised. K3s keeps the key in that directory
(`server/cred/encryption-config.json`), and containerd keeps the environment of
running containers there as text. Only an encrypted disk covers that.

## Confirm first

- `install_k3s` runs K3s with `--disable traefik` and no encryption flag.
- `applySecret`'s comment already says a Secret is only base64 unless the cluster
  encrypts it.

## Design

- **New installs:** turn it on in `install.sh`.
- **Existing installs:** document it and never do it automatically. K3s warns that
  getting the key procedure wrong can permanently damage a cluster, so a script must
  not do it to somebody's running server.

## Steps

1. Read the current K3s page before writing anything:
   <https://docs.k3s.io/cli/secrets-encrypt>. The procedure for a cluster that began
   without encryption is only supported from v1.33.10+k3s1, v1.34.6+k3s1 and
   v1.35.3+k3s1. Recheck this and use what the page says now.
2. In `install.sh`, add `--secrets-encryption` to `INSTALL_K3S_EXEC` for a fresh
   install only. Leave the branch for an already running K3s alone.
3. In that branch, run `k3s secrets-encrypt status`. If encryption is off, print one
   line saying so and where the guide is. Do not stop the install.
4. In `USER_GUIDE.md`, write "Encrypting secrets on an existing cluster":
   - Check the K3s version first.
   - Back up the K3s data directory with K3s stopped, and explain how to restore it.
   - Follow the K3s steps, linking to the page.
   - Check with `k3s secrets-encrypt status`.
   - Say that losing the K3s data directory loses the cluster's copy of the secrets,
     and that Ozymandis writes them again on the next deploy of each app.
5. Do not add a dashboard indicator that guesses. The API does not reliably report
   this.

## Tests

In CI or on a throwaway virtual machine:

- Fresh install: `k3s secrets-encrypt status` says enabled.
- Create an app with a secret, stop K3s, and search the K3s data directory for its
  value. It must not be found. Do the same without the flag, to prove that the
  search works.
- Running the installer again changes nothing.
- `shellcheck` passes.

**Tempting wrong version:** adding the flag for running clusters as well. That starts
an unattended key change on somebody's production server.

## Done when

- [ ] A fresh install is encrypted, proven by the search above
- [ ] The written procedure was carried out once on a throwaway cluster that began
      without encryption, and its apps still worked

## Owner's step

Follow the new guide section on the existing server, after a backup and at a quiet
time.
