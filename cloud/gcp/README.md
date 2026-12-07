# Cloud profile: GCP

The infrastructure the platform runs on in the cloud ([#38](https://github.com/idPlatformKit/Orchestrator/issues/38)), in OpenTofu. Crossplane can't create the cluster it runs on, so this part is outside it.

> **Status: written and validated (`tofu validate`), not applied yet.** Nothing here has run against a real project. This README will give measured times and costs once it has.

## Two stacks

| Stack | Holds | Lifetime | Cost while idle |
|---|---|---|---|
| `foundation/` | the installation's DNS zone, the KMS key sealing OpenBao, a budget alert | created once, kept | cents a month (a zone is $0.20, a key version $0.06) |
| `cluster/` | VPC, zonal GKE cluster with a spot node pool, one shared Cloud SQL Postgres instance (private IP), workload identity grants | `make cloud-up` / `make cloud-down` | nothing once destroyed |

Why the split: the registrar points the domain at the zone's name servers once, and Cloud KMS never deletes a key ring. Both have to outlive the cluster.

Both stacks keep their state in one GCS bucket (`<project>-idpk-tfstate`, versioned), created by `make cloud-state-bucket`.

## Choices

- **Zonal GKE Standard.** GKE's free tier covers the management fee of one zonal or Autopilot cluster per billing account. A regional cluster's fee isn't covered.
- **Spot nodes**, two `e2-standard-4` by default (up to three). The platform alone uses about 7 GiB of memory on kind (46 pods).
- **No Cloud NAT.** Nodes have public IPs, and NAT is billed by the hour.
- **Dataplane V2.** The App composition writes NetworkPolicies, and GKE's default dataplane doesn't enforce them.
- **Cloud SQL**, `db-f1-micro`, Enterprise edition (shared-core tiers don't exist in Enterprise Plus, the default from Postgres 16 on), HDD, no backups, private IP through VPC peering. The `PostgresDatabase` composition keeps creating a database and a role per claim in it with provider-sql, as on the local shared server.
  - The admin password isn't set by OpenTofu, because it would land in the state. It comes from the installation's SOPS secrets ([docs/secrets.md](../../docs/secrets.md)).
- **Workload identity without Google service accounts.** IAM grants roles straight to Kubernetes ServiceAccounts (`principal://…/ns/<ns>/sa/<sa>`):
  - OpenBao (`openbao-system/openbao`): encrypt and decrypt with its seal key;
  - cert-manager and external-dns: admin of the installation's zone only, plus `dns.reader` on the project (both list zones on start).

  No key file exists anywhere.

## Prerequisites

`brew install opentofu && brew install --cask gcloud-cli`, then:

```sh
gcloud auth login && gcloud auth application-default login
gcloud projects create <project-id>
gcloud billing projects link <project-id> --billing-account <billing-account-id>
```

In `.idpk.env`:

```sh
IDPK_GCP_PROJECT=<project-id>
IDPK_GCP_BILLING_ACCOUNT=<billing-account-id>   # for the budget alert
IDPK_DNS_ZONE=idpk.xyz                          # the domain delegated to Cloud DNS
```

## Use

```sh
make cloud-foundation   # once: prints the name servers to set at the registrar
make cloud-up           # cluster, Cloud SQL, grants; then points kubectl at the cluster
make cloud-down         # destroys all of it; the foundation stays
```

`make cloud-plan` shows what `cloud-up` would change.

## Not done yet

- Installing the platform on the cluster: the gcpckms seal for OpenBao, external-dns, a Let's Encrypt `ClusterIssuer` (DNS-01, wildcard), the Envoy Gateway behind a load balancer instead of the fixed ClusterIP, and provider-sql's admin connection to Cloud SQL.
- A TTL that destroys a forgotten cluster.
- Authentication: GKE doesn't let us configure the API server's authentication like kind does (`local/authentication-config.yaml`). Dex groups for kubectl and the GitHub Actions identity have to go through Google's own mechanisms, or stay local-only. To check.
- The measured cost of an hour of demo.
