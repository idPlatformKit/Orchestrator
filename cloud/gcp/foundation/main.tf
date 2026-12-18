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
