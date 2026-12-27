# The foundation stays when the cluster is destroyed (`make cloud-down`):
# the DNS zone (its name servers are set at the registrar once), the KMS key
# that seals OpenBao (Cloud KMS never deletes a key ring) and the budget.
# Together they cost cents a month: a zone is $0.20, a key version $0.06.

locals {
  services = [
    "cloudkms.googleapis.com",
    "compute.googleapis.com",
    "container.googleapis.com",
    "dns.googleapis.com",
    "servicenetworking.googleapis.com",
    "sqladmin.googleapis.com",
    "billingbudgets.googleapis.com",
    "iam.googleapis.com",
    "iamcredentials.googleapis.com",
    "sts.googleapis.com",
  ]
}

resource "google_project_service" "this" {
  for_each = toset(local.services)
  service  = each.value
  # Turning an API off on destroy would break what other stacks still hold.
  disable_on_destroy = false
}

resource "google_dns_managed_zone" "installation" {
  name        = replace(var.dns_zone, ".", "-")
  dns_name    = "${var.dns_zone}."
  description = "IdPlatformKit installation zone. Records are written by external-dns and cert-manager (DNS-01)."
  dnssec_config {
    state = "on"
  }
  depends_on = [google_project_service.this]
}

# OpenBao's seal: the gcpckms seal replaces the local profile's static key
# (docs/openbao.md). The key never leaves KMS; OpenBao reaches it with
# workload identity (cluster stack).
resource "google_kms_key_ring" "openbao" {
  name       = "idpk-openbao"
  location   = var.region
  depends_on = [google_project_service.this]
}

resource "google_kms_crypto_key" "openbao_seal" {
  name     = "seal"
  key_ring = google_kms_key_ring.openbao.id
  purpose  = "ENCRYPT_DECRYPT"
  # Destroying this key makes every OpenBao storage it sealed unreadable.
  lifecycle {
    prevent_destroy = true
  }
}

resource "google_billing_budget" "monthly" {
  count           = var.billing_account == "" ? 0 : 1
  billing_account = var.billing_account
  display_name    = "IdPlatformKit ${var.project_id}"
  budget_filter {
    projects = ["projects/${data.google_project.this.number}"]
  }
  amount {
    specified_amount {
      units = tostring(var.monthly_budget)
    }
  }
  dynamic "threshold_rules" {
    for_each = [0.5, 0.9, 1.0]
    content {
      threshold_percent = threshold_rules.value
    }
  }
  depends_on = [google_project_service.this]
}

data "google_project" "this" {}

# --- The cloud-ttl workflow's identity ---------------------------------------
# A forgotten cluster costs about EUR 4 a day. The ttl_repository's cloud-ttl
# workflow (main branch only) signs in with GitHub's OIDC token, no key, and
# can only delete what's billed by the hour (scripts/cloud-stop.sh). A full
# `tofu destroy` would also need to remove IAM grants: project IAM admin,
# which no CI identity should hold.

resource "google_iam_workload_identity_pool" "github" {
  count                     = var.ttl_repository == "" ? 0 : 1
  workload_identity_pool_id = "github"
  display_name              = "GitHub Actions"
  depends_on                = [google_project_service.this]
}

resource "google_iam_workload_identity_pool_provider" "github" {
  count                              = var.ttl_repository == "" ? 0 : 1
  workload_identity_pool_id          = google_iam_workload_identity_pool.github[0].workload_identity_pool_id
  workload_identity_pool_provider_id = "github"
  display_name                       = "GitHub Actions OIDC"
  attribute_mapping = {
    "google.subject"       = "assertion.sub"
    "attribute.repository" = "assertion.repository"
    "attribute.ref"        = "assertion.ref"
  }
  attribute_condition = "assertion.repository == '${var.ttl_repository}' && assertion.ref == 'refs/heads/main'"
  oidc {
    issuer_uri = "https://token.actions.githubusercontent.com"
  }
}

resource "google_project_iam_custom_role" "cloud_ttl" {
  count       = var.ttl_repository == "" ? 0 : 1
  role_id     = "idpkCloudTtl"
  title       = "IdPlatformKit cloud TTL"
  description = "Stops an expired on-demand cluster: deletes what's billed by the hour, nothing else."
  permissions = [
    "container.clusters.get",
    "container.clusters.delete",
    "container.operations.get",
    "cloudsql.instances.get",
    "cloudsql.instances.delete",
    "compute.addresses.get",
    "compute.addresses.delete",
    "compute.disks.list",
    "compute.disks.delete",
    "compute.regionOperations.get",
    "compute.zoneOperations.get",
    "dns.managedZones.list",
    "dns.resourceRecordSets.list",
    "dns.resourceRecordSets.delete",
    "dns.changes.create",
    "dns.changes.get",
  ]
}

resource "google_project_iam_member" "cloud_ttl" {
  count   = var.ttl_repository == "" ? 0 : 1
  project = var.project_id
  role    = google_project_iam_custom_role.cloud_ttl[0].id
  member  = "principalSet://iam.googleapis.com/${google_iam_workload_identity_pool.github[0].name}/attribute.repository/${var.ttl_repository}"
}
