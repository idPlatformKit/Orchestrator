# HTTPS entry point (Gateway API, cert-manager, local CA)

Every platform UI on the kind cluster is reachable over HTTPS, on a stable hostname, with a certificate your machine trusts. No port-forwards.

| URL | What | Flow |
|---|---|---|
| `https://openbao.127.0.0.1.nip.io` | OpenBao API and UI (`/ui`) | both |
| `https://argocd.127.0.0.1.nip.io` | Argo CD UI and API | GitOps only |

Plain HTTP on port 80 answers with a `301` to the HTTPS URL.

It's the foundation the next milestones build on: SSO with Dex (M5) needs HTTPS issuer and callback URLs, PR previews (M8) need per-preview hostnames, and the portal's admin panel needs stable links to each UI.

## Quick start

```sh
make local-up            # or make local-up-gitops
make local-ca-trust      # once per machine, asks for sudo
make try-gateway         # checks the redirect, the certificate and each route
```

`make local-up` generates the local CA the first time (`.local-ca/`, git-ignored) and reuses it afterwards, so `make local-ca-trust` is needed **once per machine, not once per cluster**. Firefox uses its own certificate store: import `.local-ca/ca.crt` there by hand. To rotate the CA, run `make local-ca-untrust`, delete `.local-ca/`, then `make local-up` and `make local-ca-trust` again.

`make try-gateway` doesn't depend on the trust store: it checks the certificate against `.local-ca/ca.crt` explicitly, which is also how CI runs it.

## How it works

```mermaid
flowchart LR
    B([Browser / curl]) -->|"https://openbao.127.0.0.1.nip.io<br/>nip.io resolves to 127.0.0.1"| H["host 127.0.0.1:443"]
    H -->|"kind extraPortMappings"| N["node :30443"]
    N -->|"NodePort Service<br/>(EnvoyProxy)"| E[Envoy proxy]
    E -->|"HTTPRoute openbao"| O[openbao:8200]
    E -->|"HTTPRoute argocd-server"| A[argocd-server:80]
    CM[cert-manager] -->|"wildcard cert, signed by<br/>the local CA ClusterIssuer"| E
```

| Piece | Where | Role |
|---|---|---|
| kind port mappings | `local/kind-config.yaml` | Host `127.0.0.1:80/443` → node ports `30080/30443`. Bound to localhost only |
| Envoy Gateway v1.9.3 | `platform/envoy-gateway/values.yaml` | Gateway API implementation. Its chart also installs the Gateway API CRDs |
| `EnvoyProxy` `kind-nodeport` | `platform/gateway/templates/envoyproxy.yaml` | kind has no load balancer: the Envoy Service is a `NodePort` with fixed ports `30080/30443` |
| `GatewayClass` `envoy`, `Gateway` `platform` | `platform/gateway/` | One Gateway for the platform, listeners on `*.<domain>`: `http` (redirect only) and `https` (TLS terminated, routes accepted from every namespace) |
| cert-manager v1.21.3 | `platform/cert-manager/values.yaml` | Issues and renews the certificates |
| `ClusterIssuer` `idplatformkit-local-ca` | `platform/gateway/templates/cluster-issuer.yaml` | A CA issuer reading the local CA's key pair from the `idplatformkit-local-ca` Secret |
| `Certificate` `platform-tls` | `platform/gateway/templates/certificate.yaml` | One wildcard certificate, `*.<domain>` |
| Routes | `platform/gateway/templates/openbao-route.yaml`, `bootstrap/argocd/route/` | One `HTTPRoute` per UI, in the service's own namespace |

`platform/gateway/` is a small Helm chart shared by both flows (`make gateway-apply` renders it with `helm template`, the `gateway` Argo CD Application with the root app's `domain`). Its only value is the [domain](#the-domain). The Argo CD route lives in `bootstrap/` because Argo CD only exists in the GitOps flow. TLS ends at the Gateway, so `argocd-server` runs with `server.insecure: true` and serves plain HTTP inside the cluster.

### Why these choices

- **Gateway API, not Ingress.** It's the Kubernetes standard for traffic routing, and ingress-nginx was retired in March 2026.
- **Envoy Gateway over Traefik.** It's built for Gateway API only, with no proprietary annotations for the basics. It's also the natural base for the AI gateway planned in M13 ([#39](https://github.com/idPlatformKit/Orchestrator/issues/39)).
- **nip.io and a local CA over a real domain.** No domain, DNS account or token needed, so anyone who clones the repo gets the same URLs. The cost is trusting a local CA once.
- **The CA is generated on the host, not in the cluster.** A self-signed CA created by cert-manager would change with every cluster, and you would have to trust a new one each time. Here `make local-ca` creates it once with `openssl`, and `make local-ca-secret` loads it as a bootstrap Secret, like the Postgres and OpenBao credentials: never in Git.

## What was actually observed, gotchas included

Verified on fresh kind clusters (kind v0.32.0, OrbStack on macOS) with both `make local-up` and `make local-up-gitops`, then with `make try-gateway`, `make try-tenant` and `make try-postgres-database`:

- `http://openbao.127.0.0.1.nip.io` → `301 https://openbao.127.0.0.1.nip.io/`.
- `https://openbao.127.0.0.1.nip.io/v1/sys/health` answers, the certificate verifies against the local CA only (`curl --cacert .local-ca/ca.crt`), issuer `CN=IdPlatformKit local CA`, SAN `*.127.0.0.1.nip.io`. The OpenBao UI answers `200` on `/ui/`.
- `https://argocd.127.0.0.1.nip.io`: the UI answers `200`, and logging in with the admin password through `/api/v1/session` then listing applications works.
- The Envoy Service came up as `NodePort` with `80:30080` and `443:30443`: the strategic merge patch in the `EnvoyProxy` matches the Service ports by their `port`.

**macOS rejects TLS certificates without `serverAuth`.** Certificates issued since 2019 need the `serverAuth` extended key usage, which cert-manager doesn't add by default. `platform-tls` lists `server auth` in `usages`.

**`envoy-gateway` is briefly `Degraded` on a fresh cluster.** In the GitOps flow, right after the chart's `certgen` hook Job completes, the `envoy-gateway` Application reports `Degraded` with no individual resource reported unhealthy. It lasted about 3.5 minutes on the first run and 8 seconds on a later one. The exact cause wasn't pinned down. It matters because a sync wave fails when one of its Applications is `Degraded`: on the first run, the root app `platform` failed its wave five times in a row, gave up on that revision, and never created `compositions` and `instances`. The root app now has an explicit `retry` (`bootstrap/root-app.yaml`), as the `providers` app already had for its `ClusterProviderConfig`s. On the later run, the root app synced on its first attempt, so that retry wasn't exercised there.

**In-cluster callers.** Inside the cluster, `*.127.0.0.1.nip.io` (or `*.localtest.me`) resolves to the caller's own loopback (the pod, or the node for host-network components such as the API server), not to the Gateway. Since single sign-on, these names resolve to the Gateway's fixed ClusterIP inside the cluster too: CoreDNS for pods, `hostAliases` for the API server. See [sso.md](sso.md#reaching-dex-from-inside-the-cluster).

## The domain

Every platform URL is `https://<name>.<domain>`, and every app's `https://<app>-<namespace>.<domain>`. The domain is the installation's, `IDPK_DOMAIN` in `.idpk.env`, `127.0.0.1.nip.io` by default ([#71](https://github.com/idPlatformKit/Orchestrator/issues/71)). To choose another one: `IDPK_DOMAIN=<domain> make setup`, before `make up`. The OAuth Apps' URLs follow it.

How it reaches each part:

| Part | How |
|---|---|
| Argo CD's Applications (GitOps) | `make gitops-root-apply` puts it in the root app's values; `bootstrap/apps` passes `domain` to the `gateway`, `argocd-route`, `openbao-sso`, `portal` and `installation` Applications |
| Gateway, its certificate and routes, OpenBao's sign-in, the Argo CD route | Small Helm charts with one value, `domain` (`platform/gateway/`, `platform/openbao-sso/`, `bootstrap/argocd/route/`). The local flow renders them with `helm template` |
| Dex | Its issuer, its clients' redirect URIs and its route are rendered from one file, `bootstrap/apps/files/dex-values.yaml`, for the `dex` Application and for `make dex-install` |
| The portal | `domain` value of its chart: its URL, and `IDPK_DOMAIN` for its links |
| Compositions | The `EnvironmentConfig` `idpk-installation` (`platform/installation/`), read through function-environment-configs: an `App`'s URL (function-app), a Tenant's OpenBao callback |
| The cluster (local profile) | `make kind-up` renders `local/` with it: CoreDNS's template, the API server's `hostAliases` and its OIDC issuer, Argo CD's URL and issuer |

**Dex only expands environment variables in its connectors' config.** The org already reached Dex as `$IDPK_GITHUB_ORG`, so the domain was meant to as well. With Dex v2.46.1, an `issuer: https://dex.$IDPK_DOMAIN` stayed literal in the discovery document. A client's redirect URI written with `$IDPK_DOMAIN` was registered literally too: the real URL was refused with `Unregistered redirect_uri`. Hence the rendered values.

**The local profile** is what only makes sense on kind: the domain resolves to `127.0.0.1` (nip.io, or localtest.me), the Gateway's Service has a fixed ClusterIP that CoreDNS and the API server's `hostAliases` point `*.<domain>` to, and the certificate is signed by the local CA. A cloud profile ([#38](https://github.com/idPlatformKit/Orchestrator/issues/38)) replaces these parts with real DNS and a public certificate; the rest only reads the domain.

Verified with `IDPK_DOMAIN=localtest.me`, on a second kind cluster installed by Argo CD from the branch (`make local-up-gitops`):

- `make try-gateway`: `http://openbao.localtest.me` redirects to HTTPS, the certificate is `*.localtest.me`, Argo CD answers `200`, Dex's issuer is `https://dex.localtest.me`, the portal is ready at `https://portal.localtest.me`.
- Inside the cluster, a pod resolved `dex.localtest.me` to the Gateway and read Dex's discovery document; the API server's `hostAliases` and its OIDC issuer use `dex.localtest.me`.
- `make try-tenant` passed, and every OpenBao role (the Tenants' and `admin`) allows `https://openbao.localtest.me/ui/...` as its callback.
- `make try-app`: `GET https://hello-demo-team-prod.localtest.me/` answered with prod's own database.
- Not verified: signing in with GitHub on that domain, which needs OAuth Apps with `localtest.me` callbacks.

CI runs the `kind` job with `IDPK_DOMAIN=localtest.me` and the `gitops` job with the default, so both stay tested.

## Limits

- The Gateway accepts routes from every namespace. Fine on a single-user kind cluster. Once tenants can publish their own routes, the `https` listener should only accept platform namespaces, and tenants should get their own listener or Gateway.
- Single-replica Envoy Gateway and cert-manager, default settings. Like the rest of the platform services, a reference setup for kind, not a production one.
- The host ports 80 and 443 must be free when the cluster is created.
