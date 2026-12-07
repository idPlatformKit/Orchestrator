# GitOps bootstrap (Argo CD)

`make local-up-gitops` reaches the same end state as `make local-up` (Crossplane, providers, functions, the shared Postgres and OpenBao servers, the composition library), but only Argo CD and a few bootstrap Secrets are installed by hand. Argo CD installs everything else from this repository and keeps it in sync. It then provisions the claims declared in your installation's instances repository, and runs the portal.

`make up` is this flow plus `make status`, and the normal way to install: see [install.md](install.md). Both need the installation's configuration, `.idpk.env`, written by `make setup`.

```sh
make up                                              # tracks main (= make local-up-gitops + make status)
make local-up-gitops GITOPS_REVISION=my-branch       # test a pushed branch
make local-up-gitops GITOPS_REPO_URL=https://github.com/<you>/Orchestrator.git GITOPS_REVISION=my-branch
make try-tenant && make try-postgres-database        # same checks as the local flow
```

The branch must be pushed: Argo CD runs inside the cluster and reads Git, not your working tree.

The Argo CD UI is at **https://argocd.127.0.0.1.nip.io**, behind the platform Gateway (see [gateway.md](gateway.md); run `make local-ca-trust` once so the browser trusts the certificate). Sign in with **Log in via GitHub** ([sso.md](sso.md)): members of `platform-admins` are admins, everyone else in the org reads. The local `admin` account is disabled; in an emergency, use kubectl with a break-glass credential ([access.md](access.md)).

## Layout

```
bootstrap/
├── argocd/values.yaml     # Argo CD chart values (installed by Helm, not by Argo CD)
├── root-app.yaml          # the one Application applied by hand
└── apps/                  # Helm chart rendering the child Applications
    ├── values.yaml        # Git source + pinned upstream chart versions
    └── templates/
```

The root Application `platform` renders `bootstrap/apps/` (the "app of apps" pattern). The child Applications reuse what the local flow already uses: `providers/` and `compositions/` are synced as-is, and the Postgres/OpenBao Helm charts read their values from `platform/*/values.yaml` through a multi-source Application. Nothing is duplicated per environment.

| Wave | Application | Source |
|---|---|---|
| -2 | `crossplane` | Crossplane Helm chart 2.4.0 |
| -2 | `cert-manager`, `envoy-gateway` | Upstream Helm charts + `platform/*/values.yaml` (Envoy Gateway from its OCI registry) |
| -1 | `gateway`, `argocd-route` | `platform/gateway/` (platform Gateway, local CA issuer, wildcard certificate) and `bootstrap/argocd/route/`. See [gateway.md](gateway.md) |
| -1 | `postgres-server`, `openbao-server` | Upstream Helm charts + `platform/*/values.yaml` from this repo |
| 0 | `providers` | `providers/` kustomize base |
| 0 | `dex`, `access` | Dex chart + `platform/dex/values.yaml`, and `platform/access/` (cluster roles for teams). See [sso.md](sso.md) |
| 0 | `portal` | `platform/portal/` chart: the portal at `https://portal.127.0.0.1.nip.io`, with the installation's org and instances repository |
| 1 | `openbao-sso` | `platform/openbao-sso/`: OpenBao's OIDC auth method and the `admin` role, with provider-vault (its CRDs come with the providers) |
| 1 | `compositions` | `compositions/` kustomize base |
| -1 | `external-secrets` | External Secrets Operator Helm chart + `platform/external-secrets/values.yaml` |
| -1 | `backstage-reader` | `platform/backstage-reader/`: read-only ServiceAccount for the portal's Kubernetes plugin |
| 2 | `instances` | The installation's instances repository, `https://github.com/<org>/<repo>.git`: `Tenant` and `PostgresDatabase` claims |

Chart versions are pinned in `bootstrap/apps/values.yaml` and in the Makefile (`CROSSPLANE_VERSION`, `POSTGRES_CHART_VERSION`, `OPENBAO_CHART_VERSION`, `ESO_CHART_VERSION`, `CERT_MANAGER_CHART_VERSION`, `ENVOY_GATEWAY_CHART_VERSION`). Keep both in sync.

## Bootstrap Secrets: deliberately not in Git

Six Secrets hold dev-default credentials or the installation's own and are created by `make bootstrap-secrets` before Argo CD syncs anything, exactly as the local flow does:

| Secret | Namespace | Read by |
|---|---|---|
| `postgres-server-auth` | `postgres-system` | Postgres chart (`auth.existingSecret`) |
| `postgres-admin-conn` | `postgres-system` | provider-sql `ClusterProviderConfig` |
| `openbao-unseal` | `openbao-system` | OpenBao's `static` seal: 32 random bytes, created once and never replaced ([openbao.md](openbao.md)) |
| `idplatformkit-local-ca` | `cert-manager` | cert-manager's local CA `ClusterIssuer`. The key pair is generated once on the host (`.local-ca/`, git-ignored), see [gateway.md](gateway.md) |
| `portal-secrets` | `backstage-system` | The portal: your OAuth App (from `.idpk.env`) and the GitHub token its catalog reads the org with (your `gh` token, or `GITHUB_TOKEN`) |
| `dex-secrets` | `dex` | Dex: the org, its own OAuth App (from `.idpk.env`), and the Argo CD and OpenBao client secrets, generated once. The same client secrets are in `dex-argocd` (`argocd`) and `openbao-oidc` (`openbao-system`) |

This imperative step is a bootstrap stopgap: External Secrets Operator delivers *tenant* secrets, but the platform's own bootstrap credentials still have to exist before anything, ESO included, can run. The values are the same fixed local credentials as in the Makefile and are only meant for kind.

## What was actually observed, gotchas included

All of this was run on a fresh kind cluster with Argo CD chart 10.11.1 (Argo CD v3.5.6). From an empty cluster, every Application was `Synced`/`Healthy` about 1.5 to 2 minutes after the root app was applied. `make try-tenant` and `make try-postgres-database` then passed unchanged.

**Sync waves don't order child apps out of the box.** Since Argo CD 1.8 the health of an `Application` resource is no longer assessed, so a parent app only waits for a child Application *object* to exist, not for it to be healthy. `bootstrap/argocd/values.yaml` restores the health check (`resource.customizations.health.argoproj.io_Application`). Without it, the waves are cosmetic.

**`ClusterProviderConfig` CRDs don't exist on the first sync.** They are installed by provider-sql and provider-vault, which the same Application has only just created. `SkipDryRunOnMissingResource=true` gets past the dry run, but the apply itself still fails:

```
resource mapping not found for name: "postgres-local" ...
no matches for kind "ClusterProviderConfig" in version "postgresql.sql.m.crossplane.io/v1alpha1"
ensure CRDs are installed first
```

The `providers` app goes `Degraded` for one retry cycle, then the retry (10s backoff) applies them once the Providers are healthy. This is expected and self-resolving. The local flow solves the same problem by applying the ProviderConfigs in a separate step (`providers-apply`).

**The root app is `Healthy` before it has done anything.** Right after creation it has no resources, so it reports `Healthy` while still `OutOfSync`. The first version of `make gitops-wait` waited on health only and returned immediately with the cluster half-installed. It now waits for `Synced` first, then `Healthy`.

**...and it was still `Healthy` one wave too early.** With that fixed, a second run printed `compositions OutOfSync Missing` next to a `Synced`/`Healthy` root. A child Application that hasn't synced yet reports `Missing`, and Argo CD doesn't count `Missing` against the parent's aggregated health. The first version of the health check passed the child's status through as-is. It now maps `Missing` to `Progressing`. A run polled every 5 seconds afterwards showed the waves in order (crossplane → shared services → providers → compositions), with the root only `Synced`/`Healthy` once `compositions` was. As a final guard, `make gitops-wait` also waits for every Application to be `Healthy`.

**A child app that is briefly `Degraded` can stop the whole bootstrap.** A sync wave fails when one of its Applications is `Degraded`. After adding Envoy Gateway, its Application went `Degraded` for about 3.5 minutes on a fresh cluster (see [gateway.md](gateway.md)). The root app failed that wave five times, gave up on the revision, and never created the later waves: `compositions` and `instances` were missing and `make gitops-wait` was left waiting on the root app. `bootstrap/root-app.yaml` now sets an explicit `retry` (15 attempts, backoff up to 3 minutes), like the `providers` and `instances` apps.

**Argo CD's redis image is rate-limited in CI.** The chart pulls redis from ECR Public (`ecr-public.aws.com`), which limits anonymous pulls per IP. On shared GitHub Actions runners, the `gitops` e2e job failed intermittently, with redis stuck in `ImagePullBackOff` and helm timing out. A first guess blamed slow registries and only raised helm's timeout to 10 minutes, which didn't help. Once the CI debug step printed the pod events, the real error showed up:

```
429 Too Many Requests
toomanyrequests: Data limit exceeded
```

`bootstrap/argocd/values.yaml` now pulls the same image (same digest) from `mirror.gcr.io/library/redis`, Google's Docker Hub mirror, which doesn't have that limit.

**Self-heal works on Crossplane objects.** Deleting the `tenant-incluster` Composition by hand: Argo CD had recreated it when checked 30 seconds later and the `compositions` app stayed `Synced`. No `ignoreDifferences` was needed for the Crossplane `Provider`, `Function`, XRD or Composition objects: none of them showed up as drifted.

## Claims from the instances repository

The `instances` Application syncs the installation's instances repository (`main`) with `prune` and `selfHeal`: `https://github.com/<github.org>/<github.instancesRepo>.git`, from the values `make gitops-root-apply` puts in the root Application from `.idpk.env`. Set `instances.repoURL` to sync another repository. Each instances repository, created from [instances-template](https://github.com/idPlatformKit/instances-template), validates every claim against this repo's XRDs in CI (`crossplane resource validate`), so a broken claim is caught in the pull request, before Argo CD sees it. The project's own demo installation uses [idPlatformKit/instances](https://github.com/idPlatformKit/instances), and so does CI.

What was observed on a fresh kind cluster with the `checkout` example claims (a `Tenant` and a `PostgresDatabase` in the `checkout` namespace):

**Argo CD doesn't know when a claim is ready.** It ships health checks for Crossplane's own API groups (`*.crossplane.io`, `*.upbound.io`), not for ours, so a `Tenant` would show `Healthy` as soon as the object existed. `bootstrap/argocd/values.yaml` adds a health check for `*.idplatformkit.io/*` that maps the XR's `Synced`/`Ready` conditions. With it, the `instances` app stayed `Progressing` for about 90 seconds, until Crossplane reported the `Tenant` `Ready` (the OpenBao resources take the longest). Only then did the root app go `Healthy`.

**First attempt: a wildcard in the split key format.** `resource.customizations.health.platform.idplatformkit.io_*` was rejected by the API server when installing Argo CD: a ConfigMap key must match `[-._a-zA-Z0-9]+`, so `*` is not allowed. Wildcards only work in the older single-key `resource.customizations` block, which is also the format Crossplane's docs use for `*.upbound.io/*`.

**The `PostgresDatabase` lands before its namespace exists.** The `checkout` namespace is created by Crossplane from the `Tenant`, not by Argo CD. The dry run passed, but the first apply failed with `namespaces "checkout" not found`. The retry applied it about 20 seconds later. This is expected and self-resolving. Nesting `PostgresDatabase` inside `Tenant` (on the roadmap) removes the ordering problem altogether.

**Self-heal applies to claims too.** Patching the `Tenant`'s `ownerGroup` by hand: Argo CD had reverted it 25 seconds later, and the namespace's `RoleBinding` still pointed at `checkout-engineers`.

**Not tested yet: prune.** Removing a claim from the instances repository should delete the resource and, for a `Tenant`, its whole namespace. That's the intended GitOps behaviour, but it hasn't been exercised end to end here yet.

## Portal access (`backstage-reader`)

The portal's Kubernetes plugin reads the cluster through the `backstage-reader` ServiceAccount (`platform/backstage-reader/`). It has `get`/`list`/`watch` on the object types the plugin shows, the platform's XRs, and the Vault and Postgres managed resources, and **no access to Secrets** (checked: a request on `/api/v1/namespaces/payments/secrets` returns 403). In the cluster, the portal runs as that ServiceAccount, with its pod's token, rotated by Kubernetes. For a portal running on the host, `make backstage-token` requests a token that expires after 8 hours: the long-lived token Secret it used to read is gone. See [access.md](access.md).

The `instances` Application excludes `catalog/`, which holds the Backstage entities describing each tenant. They're read by the portal, not applied to the cluster.

## Scope and limits

- Argo CD itself is installed by Helm and doesn't manage itself yet.
- Claims normally arrive through the portal's [New Tenant template](https://github.com/idPlatformKit/portal), which opens the pull request on the developer's behalf. Hand-written pull requests work the same way.
- Same caveat as the local flow: dev-mode, single-replica backing services with fixed credentials. A reference setup, not a production one.
