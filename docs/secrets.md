# The installation's secrets

Since [#81](https://github.com/idPlatformKit/Orchestrator/issues/81), an installation's secrets are in Git, encrypted with [SOPS](https://getsops.io/) (age): in its **instances repository**, `secrets/`. [sops-secrets-operator](https://github.com/isindir/sops-secrets-operator) decrypts them in the cluster. Before, `make bootstrap-secrets` created them imperatively from `.idpk.env` and fixed dev values, and re-creating a cluster depended on the laptop holding `.idpk.env`.

This is the GitOps flow (`make up`). The compositions-only `kind` flow (`make local-up`, CI's `kind` job) has no installation and keeps generated dev Secrets.

## What's where

| Secret | Namespace | Where it comes from |
|---|---|---|
| `postgres-server-auth`, `postgres-admin-conn` | `postgres-system` | `secrets/postgres-system.yaml`: the admin password, random |
| `openbao-unseal`, `openbao-oidc` | `openbao-system` | `secrets/openbao-system.yaml`: OpenBao's unseal key ([openbao.md](openbao.md)), random; its Dex client secret |
| `dex-secrets` | `dex` | `secrets/dex.yaml`: the org, Dex's OAuth App, the Argo CD and OpenBao client secrets |
| `dex-argocd` | `argocd` | `secrets/argocd.yaml`: Argo CD's Dex client secret (labelled `app.kubernetes.io/part-of: argocd`) |
| `portal-secrets` | `backstage-system` | `secrets/backstage-system.yaml`: the portal's OAuth App |
| `sops-age-key` | `sops-secrets-operator` | **Imperative**: the age private key, `.idpk-age.key` (`make sops-age-secret`) |
| `idplatformkit-local-ca` | `cert-manager` | **Imperative**, local profile: the local CA, per machine since the host trusts it ([gateway.md](gateway.md)) |
| `portal-github-token` | `backstage-system` | **Imperative**: the installer's own `gh` token, which doesn't belong in a repository, even encrypted. A GitHub App replaces it in [portal#19](https://github.com/idPlatformKit/portal/issues/19) |

Only values are encrypted (`--encrypted-regex '^(data|stringData)$'`): names, namespaces and keys stay readable in a review. Each file is one `SopsSecret` named `installation`, in the namespace its Secrets go to.

## How it runs

- `make setup` ends with `make secrets-init` (`scripts/secrets-init.sh`): it creates the installation's age key, `.idpk-age.key` (git-ignored, `600`), if there's none, encrypts the secrets for it and commits them to `<org>/<instances repo>/secrets/` through the GitHub API.
- Each value comes from, in order: the `secrets/` already in the instances repository (decrypted with the local key), the current cluster, then `.idpk.env` or a new random value. Running it again changes nothing, and keeps the current ciphertext when a file's values didn't change (no noise in Git). After changing an OAuth App in `.idpk.env`, run it again.
- `make up` applies the age key (`gitops-bootstrap-secrets`: the key, the local CA, the portal's token), then Argo CD installs `sops-secrets-operator` (wave -3) and syncs the instances repository's `secrets/` with the **`installation-secrets`** Application (wave -2), before Postgres and OpenBao (wave -1). The `instances` Application excludes `secrets/`.
- Their namespaces come from this repository, not the installation's: `platform/namespaces/` (the `platform-namespaces` Application, wave -3: `postgres-system`, `openbao-system`, `dex`, annotated `Prune=false,Delete=false`) and `backstage-reader` for `backstage-system` (moved to wave -3). A first version wrote a `namespaces.yaml` into `secrets/`: `backstage-system` then had two owning Applications, and `installation-secrets` stayed `OutOfSync` (seen in CI, Healthy all along, so `gitops-wait` didn't catch it). Moving `backstage-system` out of `backstage-reader` instead would have let Argo CD prune it, portal included, before another Application adopted it.

The age key is the one secret to keep: without it, the platform can't read its secrets. Back it up. In the cloud ([#38](https://github.com/idPlatformKit/Orchestrator/issues/38)), a KMS key reached with workload identity takes its place, as for OpenBao's unseal key.

## Who can get a secret out of a SopsSecret

sops-secrets-operator decrypts a `SopsSecret` wherever it is, and **doesn't check the SOPS MAC**: its README says so ("Known Issues"), since Kubernetes mutates the object. A first test with the `sops` CLI was misleading: changing `metadata.namespace` of an encrypted file made `sops decrypt` fail with `MAC mismatch`, but the operator would decrypt it anyway.

So a ciphertext copied from `secrets/` (a public repository for the demo) into another namespace becomes a Secret readable there. Two paths could do that:

- **A team** creating a SopsSecret in its namespace: no role grants it (the chart aggregates nothing into `edit` or `view`).
- **A pull request merged into the instances repository**: the `instances` Application applies whatever is there, with Argo CD's rights.

The Kyverno policy `sopssecrets-platform-only` (`platform/policies/`) closes both: SopsSecrets are refused outside `postgres-system`, `openbao-system`, `dex`, `argocd` and `backstage-system`. Checked: the `dex` SopsSecret with its namespace changed to `demo-staging`, applied as a server-side dry run, is denied by the policy.

## The demo installation and CI

`idPlatformKit/instances` holds the demo installation's `secrets/`, with dummy OAuth Apps (`ci-not-used`) and its own age key. Its private key is the Orchestrator's `IDPK_AGE_KEY` Actions secret, which the `gitops` job applies (`make sops-age-secret` reads `IDPK_AGE_KEY` when there's no `.idpk-age.key`). Actions secrets aren't available to pull requests from forks: there, the `gitops` job can't decrypt and fails.

## Migrating an existing installation

`make secrets-init` takes the current values from the cluster, so the migration changes no value: Postgres keeps its password, OpenBao its unseal key, Dex and Argo CD their client secrets.

```sh
make secrets-init               # encrypts the cluster's current values, commits secrets/
make sops-age-secret portal-token-secret
# Let the operator take over the existing Secrets:
for s in postgres-system/postgres-server-auth postgres-system/postgres-admin-conn \
         openbao-system/openbao-unseal openbao-system/openbao-oidc dex/dex-secrets \
         argocd/dex-argocd backstage-system/portal-secrets; do
  kubectl annotate secret "${s#*/}" -n "${s%/*}" sopssecret/managed=true
done
make gitops-root-apply
```

Without the annotation, the operator refuses to replace a Secret it doesn't own (`Child secret is not owned by controller`): seen on the first try, and nothing changed.

Checked on the local cluster (values fingerprinted before and after): the seven Secrets were adopted (owner `SopsSecret`) with their data unchanged, `portal-secrets` lost the GitHub token (now in `portal-github-token`), the portal restarted without a GitHub error, and `make try-openbao` passed (OpenBao unsealed with the adopted key and kept its data). On that cluster the SopsSecrets were applied by hand: its instances repository's `secrets/` wasn't committed yet, so `installation-secrets` couldn't sync.

## Limits

- The demo's ciphertext is public. age is made for that, but a leaked key exposes every past version: rotating means new values, not only re-encrypting.
- The age key sits on the installer's machine and, in the cluster, in a Secret: anyone who can read Secrets in `sops-secrets-operator` can decrypt every file.
- Rotating a value (the Postgres admin password, for instance) isn't automated: `secrets-init` keeps existing values on purpose.
- An existing installation keeps the values it had, `postgres-local-dev` included, until rotated.
