# Cloud profile: GCP

The infrastructure the platform runs on in the cloud ([#38](https://github.com/idPlatformKit/Orchestrator/issues/38)), in OpenTofu. Crossplane can't create the cluster it runs on, so this part is outside it.

> **Status:** runs end to end on the demo project (`idplatformkit-demo`, `https://portal.demo.idpk.xyz`). On 2026-12-18, a clean `cloud-down`, `cloud-up`, `cloud-gitops` with no manual step gave 23 Argo CD applications Synced and Healthy, and `make try-tenant`, `try-openbao` and `try-postgres-database` passed on GKE. Signing in with GitHub in a browser worked on the portal, Argo CD and OpenBao (OIDC). An hour costs about €0.18, measured (below).

## Two stacks

| Stack | Holds | Lifetime | Cost while idle |
|---|---|---|---|
| `foundation/` | the installation's DNS zone, the KMS key sealing OpenBao, a budget alert | created once, kept | cents a month (a zone is $0.20, a key version $0.06) |
| `cluster/` | VPC, zonal GKE cluster with a spot node pool, one shared Cloud SQL Postgres instance (private IP), the Gateway's static IP and the wildcard record `*.<domain>`, workload identity grants | `make cloud-up` / `make cloud-down` | nothing once destroyed |

Why the split: the registrar points the domain at the zone's name servers once, and Cloud KMS never deletes a key ring. Both have to outlive the cluster.

Both stacks keep their state in one GCS bucket (`<project>-idpk-tfstate`, versioned), created by `make cloud-state-bucket`.

## Choices

- **Zonal GKE Standard.** GKE's free tier covers the management fee of one zonal or Autopilot cluster per billing account. A regional cluster's fee isn't covered.
- **Spot nodes**, two `e2-standard-4` by default (up to three). The platform alone uses about 7 GiB of memory on kind (46 pods).
- **No Cloud NAT.** Nodes have public IPs, and NAT is billed by the hour.
- **Dataplane V2.** The App composition writes NetworkPolicies, and GKE's default dataplane doesn't enforce them.
- **Cloud SQL**, `db-f1-micro`, Enterprise edition (shared-core tiers don't exist in Enterprise Plus, the default from Postgres 16 on), HDD, no backups, private IP through VPC peering. The `PostgresDatabase` composition keeps creating a database and a role per claim in it with provider-sql, as on the local shared server.
  - The admin password is the installation's, from its SOPS secrets ([docs/secrets.md](../../docs/secrets.md)): `make cloud-up` decrypts it and hands it to OpenTofu as an ephemeral variable and a write-only argument, so it never lands in the state.
  - In the cluster, an `ExternalName` Service gives it the local server's name, `postgres-server-postgresql.postgres-system` (`platform/postgres-external/`), through a private DNS name on the VPC, `postgres.idpk.internal`. provider-sql's connection and the `PostgresDatabase` composition don't change. The first version used a selector-less Service and an EndpointSlice holding the IP: Argo CD excludes EndpointSlices by default and never applied it, so provider-sql got `connection refused`.
- **One wildcard record, no external-dns.** Every platform service and every app (`https://<app>-<namespace>.<domain>`) is one label under the installation's domain. One `A` record `*.<domain>` on a static IP covers them all, and the Gateway's load balancer takes that IP. One wildcard certificate from Let's Encrypt (DNS-01, so cert-manager writes in the zone).
- **Workload identity without Google service accounts.** IAM grants roles straight to Kubernetes ServiceAccounts (`principal://…/ns/<ns>/sa/<sa>`):
  - OpenBao (`openbao-system/openbao`): encrypt and decrypt with its seal key (the `gcpckms` seal replaces the local `static` key);
  - cert-manager (`cert-manager/cert-manager`): admin of the installation's zone only.

  No key file exists anywhere.

## The platform's `gcp` profile

The same Argo CD bootstrap as locally (`bootstrap/apps`), with `profile: gcp` and the cluster stack's outputs (`root_values`). Only these change:

| | `local` | `gcp` |
|---|---|---|
| Postgres server | dev server in the cluster | Cloud SQL, same in-cluster name |
| OpenBao's seal | `static`, key in the `openbao-unseal` Secret | `gcpckms` (`platform/openbao-server/values-gcp.yaml`) |
| Gateway's entry | NodePort on the fixed ClusterIP `10.96.0.80` | LoadBalancer on the static IP |
| Certificate | local CA | Let's Encrypt, production: 5 certificates a week for the same names, so about 5 `cloud-up`s a week. Not staging: OpenBao and Argo CD reach Dex through this certificate, and a first try with staging left OpenBao's `oidc` auth method mounted but unconfigured |
| In-cluster resolution of `*.<domain>` | CoreDNS template to the ClusterIP | public DNS, through the load balancer |
| Argo CD trusting Dex | the local CA (`rootCA`) | public roots |

The cloud installation has its own file, `.idpk-gcp.env` (`IDPK_ENV=.idpk-gcp.env`), and its own age key, `.idpk-gcp-age.key`. With `IDPK_PROFILE=gcp` in it, the Makefile points `KUBECONFIG` at `.idpk/gcp/kubeconfig` for every target: nothing run with that file reaches the kind cluster, and nothing else reaches the cloud one.

## Prerequisites

`brew install opentofu && brew install --cask gcloud-cli`, with gcloud's `bin` on the `PATH` (`/opt/homebrew/share/google-cloud-sdk/bin`), then:

```sh
gcloud components install gke-gcloud-auth-plugin   # kubectl's sign-in to GKE
gcloud auth login && gcloud auth application-default login
gcloud projects create <project-id>
gcloud billing projects link <project-id> --billing-account <billing-account-id>
```

In `.idpk-gcp.env`:

```sh
IDPK_GITHUB_ORG=<org>
IDPK_INSTANCES_REPO=instances
IDPK_DOMAIN=demo.idpk.xyz                       # inside IDPK_DNS_ZONE
IDPK_PROFILE=gcp
IDPK_GCP_PROJECT=<project-id>
IDPK_GCP_BILLING_ACCOUNT=<billing-account-id>   # for the budget alert
IDPK_DNS_ZONE=idpk.xyz                          # the domain delegated to Cloud DNS
IDPK_CLOUD_TTL_REPO=<org>/Orchestrator          # optional: the repository whose cloud-ttl workflow stops a forgotten cluster
```

Then `IDPK_ENV=.idpk-gcp.env make setup`: the OAuth Apps (callbacks on `IDPK_DOMAIN`) and the installation's secrets. setup keeps the lines above.

## Use

```sh
export IDPK_ENV=.idpk-gcp.env
make cloud-foundation   # once: prints the name servers to set at the registrar
make cloud-up           # cluster, Cloud SQL, IP and record; kubeconfig in .idpk/gcp/
make cloud-gitops       # Argo CD, then the platform in the gcp profile
make status
make cloud-down         # destroys all of it; the foundation stays
make cloud-extend CLOUD_TTL=2   # the cluster now expires in 2 hours
```

`make cloud-plan` shows what `cloud-up` would change.

Measured (2026-12-18, europe-west1-b):

| Step | Time | Mostly |
|---|---|---|
| `make cloud-up` | 10 min 9 s | Cloud SQL (about 10 min; the GKE cluster and its node pool take less) |
| `make cloud-gitops` | 15 min 31 s | Argo CD, then the platform's waves |
| `make cloud-down` | 10 min 24 s | |

## Cost

Measured on 2026-12-18 from the billing report of the demo project, for the whole day: two runs, 3 h 44 min of environment in total (from the audit logs: 09:22 to 10:59 and 11:00 to 13:07 UTC), plus the foundation.

| Service | Cost | |
|---|---|---|
| Compute Engine | €0.56 | two `e2-standard-4` spot nodes and their disks |
| Networking | €0.07 | the load balancer and the static IP (€0.10, €0.03 of it discounted) |
| Cloud SQL | €0.04 | `db-f1-micro`, 10 GB HDD |
| Cloud DNS | €0.01 | both zones and their queries |
| Cloud KMS | €0.00 | |
| Kubernetes Engine | €0.00 | the cluster's €0.34 management fee, covered by GKE's free tier |
| **Total** | **€0.67** | **about €0.18 an hour** |

Without the free tier (a second cluster on the same billing account, or a regional one), add the management fee: about €0.09 an hour. While nothing runs, the foundation costs cents a month.

## What the first run taught

Each of these failed on the first GKE install, and is fixed in the code:

- **`unknown wrapper: gcpckms`.** OpenBao 2.7 dropped its built-in cloud KMS seals for KMS plugins: the configuration declares the plugin, and OpenBao downloads it at start ([docs/openbao.md](../../docs/openbao.md)).
- **`connection refused` to Postgres.** The first `postgres-external` was a selector-less Service with an EndpointSlice holding Cloud SQL's IP. Argo CD excludes EndpointSlices by default, so it never applied it. Now: a private DNS name on the VPC and an `ExternalName` Service.
- **`must be able to SET ROLE "<namespace>_<name>"`.** Cloud SQL's `postgres` isn't a superuser: each database's role is now granted to it ([docs/compositions/postgres-database.md](../../docs/compositions/postgres-database.md)). `createrole_self_grant` was tried first, with no effect on Cloud SQL.
- **OpenBao's `oidc` auth method mounted but not configured, then `path is already in use`.** The first run used Let's Encrypt's staging, to save production's quota. OpenBao fetches Dex's discovery document over HTTPS and doesn't trust staging, so its first configuration failed halfway, and provider-vault didn't record the external name ([#16](https://github.com/idPlatformKit/Orchestrator/issues/16)). Production only now, and `openbao-sso`'s resources get their external names up front, like the Tenant's.
- **New commits not applied.** The root Application keeps retrying the sync it started, on the commit it started with, as long as one of its waves fails. Terminating that operation (`status.operationState.phase: Terminating`) let it start again on the latest commit.
- **kubectl needs `gke-gcloud-auth-plugin`** (prerequisites above).

## A forgotten cluster stops by itself

> **Status:** written, not yet run against a cluster. Checked so far: with no cluster, `make cloud-ttl` found and deleted the two disks earlier `cloud-down`s had left.

A cluster left running costs about €4 a day. `make cloud-up` labels the GKE cluster `idpk-expires` with a Unix time, `CLOUD_TTL` hours later (default 4; `make cloud-up CLOUD_TTL=8`). `make cloud-extend CLOUD_TTL=<hours>` moves it to that many hours from now (with gcloud: OpenTofu ignores later changes of that label).

Every 30 minutes, the `cloud-ttl` workflow (`.github/workflows/cloud-ttl.yaml`) runs `scripts/cloud-stop.sh check`. Past the expiry, it deletes what's billed by the hour:

- the GKE cluster (GKE removes the Gateway's load balancer with it);
- the Cloud SQL instance;
- the wildcard record, then the static IP it points at;
- the disks the cluster's volumes left behind. Every `cloud-down` left OpenBao's 1 GB volume behind until this script; `make cloud-down` now runs it too.

The free parts stay (network, private DNS zone, IAM grants): the next `make cloud-up` re-creates the rest on top of them. `make cloud-ttl` runs the same check from your machine.

**Why not `make cloud-down` in CI.** `tofu destroy` also removes the stack's IAM grants, which needs project IAM admin: a CI identity holding it could grant itself anything. The workflow's identity has a custom role, `idpkCloudTtl`, with only the delete permissions above. It signs in with GitHub's OIDC token through workload identity federation, without a key, and only from the `main` branch of `IDPK_CLOUD_TTL_REPO` (the foundation's provider condition).

Setting it up: `IDPK_CLOUD_TTL_REPO` in `.idpk-gcp.env`, `make cloud-foundation` (prints `ttl_workload_identity_provider`), then four repository variables on that repository: `IDPK_GCP_PROJECT`, `IDPK_GCP_WORKLOAD_IDENTITY_PROVIDER`, `IDPK_DOMAIN`, `IDPK_DNS_ZONE`. Without them, the workflow skips its job.

## Not done yet

- Authentication: GKE doesn't let us configure the API server's authentication like kind does (`local/authentication-config.yaml`). Dex groups for kubectl and the GitHub Actions identity have to go through Google's own mechanisms, or stay local-only. To check.
