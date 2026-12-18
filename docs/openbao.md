# OpenBao

The platform's shared secrets server (`platform/openbao-server/`). Each tenant gets its own OpenBao namespace, with one mount, policy and Kubernetes auth role per environment ([compositions/tenant.md](compositions/tenant.md)); people sign in through Dex ([sso.md](sso.md)).

Since [#79](https://github.com/idPlatformKit/Orchestrator/issues/79), OpenBao no longer runs in dev mode: **no root token exists**, it unseals itself, and it keeps its data across a restart. It's still one replica: HA is [#37](https://github.com/idPlatformKit/Orchestrator/issues/37).

## How it starts

| | Before (dev mode) | Now |
|---|---|---|
| Storage | in memory, lost on every restart | integrated Raft storage on a 1 Gi PVC |
| Unseal | automatic, dev mode | `static` seal: a 32-byte key in the `openbao-unseal` Secret |
| Initialization | none needed | **declarative self-initialization**, once, on empty storage |
| Root token | `root-local-dev`, fixed | none: OpenBao revokes the one it initialized itself with |
| provider-vault | the root token, from the `openbao-creds` Secret | its own ServiceAccount, through the `kubernetes` auth method |

On first start, OpenBao runs the `initialize` stanzas of its configuration (OpenBao 2.4+), with a root token it revokes right after:

1. enables the `kubernetes` auth method in the root namespace and points it at the cluster (OpenBao reviews tokens with its own ServiceAccount, bound to `system:auth-delegator` by the chart);
2. writes a `crossplane` policy that only allows writing that same policy (and creating child tokens);
3. creates a `crossplane` role bound to the ServiceAccount `provider-vault` in `crossplane-system`.

provider-vault signs in with its ServiceAccount token (`ClusterProviderConfig` with `credentials.source: Kubernetes`, `role: crossplane`). Its ServiceAccount has a fixed name through a `DeploymentRuntimeConfig` (`providers/provider-vault.yaml`); Crossplane would otherwise name it after the provider's revision.

The configuration is HCL: the JSON form of `initialize` doesn't parse in 2.7.1 ([openbao/openbao#4202](https://github.com/openbao/openbao/issues/4202)).

## Crossplane's policy lives in Git

Self-initialization runs **once**, on empty storage: changing it later does nothing on an initialized server. The first version of this work put provider-vault's whole policy there, and it missed one path (`sys/mounts/auth/oidc`, which provider-vault reads to observe the `oidc` auth method: `403`). Fixing it would have meant re-creating OpenBao.

So self-initialization only gives provider-vault the right to write its own policy, and the real one is a managed resource, `providers/openbao-crossplane-policy.yaml`, that provider-vault applies first. OpenBao evaluates policies by name on each request, so the token provider-vault already holds gains the new rights right away. Changing that file changes the policy, like any other platform resource. Its `managementPolicies` exclude `Delete`: without it, provider-vault couldn't sign in anymore.

That policy lists what provider-vault does: tenant namespaces, and in each one the `kubernetes` auth method, the mounts and the policies; in the root namespace, the `oidc` auth method and the policies. In effect, **provider-vault is an admin of OpenBao**: it writes policies and the roles that grant them, `platform-admin` (`path "*"`) included. A narrower policy limits mistakes, not what that identity could do.

## The unseal key

`openbao-unseal` holds 32 random bytes, created once and never replaced: OpenBao's data is encrypted with it. It isn't printed. In an installation (`make up`), it's in the instances repository's SOPS-encrypted `secrets/` ([secrets.md](secrets.md)); in the compositions-only flow, `make openbao-bootstrap-secrets` creates it.

Locally the key is a Secret **in the same cluster** as the data it protects, so it protects no more than that Secret does: anyone who can read Secrets in `openbao-system` (cluster admins, break-glass) can unseal a copy of the volume. What it removes is the root token and the manual unseal. In the cloud, the `seal` stanza points at the cloud's KMS instead ([#38](https://github.com/idPlatformKit/Orchestrator/issues/38)), and the key never leaves it: see below.

## The gcp profile: Cloud KMS

In the gcp profile ([cloud/gcp/README.md](../cloud/gcp/README.md)), `platform/openbao-server/values-gcp.yaml` replaces the `static` seal with `gcpckms`, on a key created once by OpenTofu (`cloud/gcp/foundation/`). OpenBao reaches the key with workload identity: its ServiceAccount is granted the key, and no credentials file exists. The configuration is one template (the chart renders it with `tpl`), and `idpk.seal` picks the stanza.

Since OpenBao 2.7, the cloud KMS seals aren't in OpenBao's binary anymore ([deprecations](https://openbao.org/community/deprecation/)). The first start failed with `Error configuring seal "gcpckms": unknown wrapper: gcpckms`. They are KMS plugins ([openbao/openbao-plugins](https://github.com/openbao/openbao-plugins), release `kms-gcp-v0.1.1`), declared in the configuration because they must load while OpenBao is sealed. OpenBao downloads the image `ghcr.io/openbao/openbao-plugin-kms-gcp`, pinned by digest, into an `emptyDir` at each start (`plugin_auto_download`).

Checked on GKE: OpenBao initialized itself, revoked its root token, and `bao status` says `type gcpckms`, unsealed. `make try-tenant` and `make try-openbao` (`IDPK_ENV=.idpk-gcp.env`) passed: OpenBao's pod was deleted, unsealed itself with Cloud KMS, and kept the secret.

## Checked

`make try-openbao` (after `make try-tenant`, in both CI jobs) checks that the seal is `static` and the storage `raft`, writes a secret with the `demo-team` tenant's staging identity, deletes OpenBao's pod, and reads the secret back once OpenBao is up: it unsealed itself and kept the secret (15 s on kind).

`make try-tenant` writes its test secrets with each environment's identity (the `demo-app` ServiceAccount, the one its role is bound to), not with a root token.

Measured on the local cluster after resetting OpenBao (StatefulSet and PVC deleted, three tenants still declared), with no manual step: `make try-tenant` passed after about 4 minutes, once provider-vault had re-created the `demo-team` tenant's namespace, auth method, mounts and roles. Other resources came back later, at provider-vault's next observation, because their managed resources still said `Ready` from before the reset: the `oidc` role `admin`, and the `demo` tenant's Kubernetes roles. Meanwhile, `demo`'s SecretStores went from `Valid` to `unable to create client` (`invalid role name "staging"`) for about 90 seconds, which held the `demo` Tenant and Argo CD's `instances` application `Progressing`. Everything was Ready again about 10 minutes after the reset. A reset like this one only happens when migrating from dev mode; a restart keeps the data.

## Migrating from dev mode

The StatefulSet gains a volume claim template, which Kubernetes refuses to update. Dev mode kept everything in memory, so there's nothing to save:

```sh
make openbao-bootstrap-secrets   # the unseal key, before OpenBao starts
kubectl delete statefulset openbao -n openbao-system
# Argo CD re-creates it (sync openbao-server); the local flow: make openbao-server-install
kubectl delete secret openbao-creds -n openbao-system
```

provider-vault re-creates every tenant's namespace, mounts, policies and roles, and the `oidc` sign-in. Secret **values** written by hand are lost, as they were on every restart in dev mode: write them again.

## Limits

- One replica, no HA, no backups ([#37](https://github.com/idPlatformKit/Orchestrator/issues/37)).
- The unseal key sits next to the data locally (above).
- No recovery keys: with self-initialization and an auto-unseal, OpenBao doesn't hand any out. If the self-initialized configuration were wrong, the way back is to re-create OpenBao's storage, which is what the policy-in-Git design avoids.
- No TLS between the platform and OpenBao inside the cluster (`tls_disable`), as before. The Gateway terminates HTTPS for people.
