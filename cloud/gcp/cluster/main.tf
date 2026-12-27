# The on-demand part (`make cloud-up` / `make cloud-down`): network, GKE,
# the shared Cloud SQL instance and the workload identity grants. Nothing
# here survives `make cloud-down`; the foundation (DNS zone, KMS key) does.

data "google_project" "this" {}

data "terraform_remote_state" "foundation" {
  backend = "gcs"
  config = {
    bucket = var.state_bucket
    prefix = "foundation"
  }
}

locals {
  foundation = data.terraform_remote_state.foundation.outputs
  # Workload identity federation for GKE, without Google service accounts:
  # IAM grants roles straight to a Kubernetes ServiceAccount.
  wi_principal = "principal://iam.googleapis.com/projects/${data.google_project.this.number}/locations/global/workloadIdentityPools/${var.project_id}.svc.id.goog/subject"
  ksa = {
    openbao      = "${local.wi_principal}/ns/openbao-system/sa/openbao"
    cert_manager = "${local.wi_principal}/ns/cert-manager/sa/cert-manager"
  }
}

# --- Network ---------------------------------------------------------------
# Nodes get public IPs: no Cloud NAT, which is billed by the hour. Inbound
# traffic only reaches them through the Gateway's load balancer and GKE's
# own firewall rules.

resource "google_compute_network" "idpk" {
  name                    = "idpk"
  auto_create_subnetworks = false
}

resource "google_compute_subnetwork" "nodes" {
  name          = "idpk-nodes"
  network       = google_compute_network.idpk.id
  region        = var.region
  ip_cidr_range = "10.10.0.0/20"
  secondary_ip_range {
    range_name    = "pods"
    ip_cidr_range = "10.20.0.0/16"
  }
  secondary_ip_range {
    range_name    = "services"
    ip_cidr_range = "10.30.0.0/20"
  }
}

# Cloud SQL on a private IP, reached from pods through VPC peering.
resource "google_compute_global_address" "cloudsql" {
  name          = "idpk-cloudsql"
  purpose       = "VPC_PEERING"
  address_type  = "INTERNAL"
  prefix_length = 20
  network       = google_compute_network.idpk.id
}

resource "google_service_networking_connection" "cloudsql" {
  network                 = google_compute_network.idpk.id
  service                 = "servicenetworking.googleapis.com"
  reserved_peering_ranges = [google_compute_global_address.cloudsql.name]
  # Deleting the peering right after the instance often fails ("producer
  # services still using it"); the network's deletion removes it anyway.
  deletion_policy = "ABANDON"
}

# --- GKE ---------------------------------------------------------------------

resource "google_service_account" "nodes" {
  account_id   = "idpk-nodes"
  display_name = "IdPlatformKit GKE nodes (logs and metrics only)"
}

resource "google_project_iam_member" "nodes" {
  for_each = toset([
    "roles/logging.logWriter",
    "roles/monitoring.metricWriter",
    "roles/monitoring.viewer",
    "roles/stackdriver.resourceMetadata.writer",
  ])
  project = var.project_id
  role    = each.value
  member  = "serviceAccount:${google_service_account.nodes.email}"
}

resource "google_container_cluster" "idpk" {
  name       = "idplatformkit"
  location   = var.zone
  network    = google_compute_network.idpk.id
  subnetwork = google_compute_subnetwork.nodes.id

  # The node pool below replaces the default one.
  remove_default_node_pool = true
  initial_node_count       = 1
  deletion_protection      = false

  # When the cloud-ttl workflow stops the cluster (scripts/cloud-stop.sh).
  # `make cloud-extend` moves it with gcloud: OpenTofu leaves it alone.
  resource_labels = {
    idpk-expires = tostring(var.expires_at)
  }
  lifecycle {
    ignore_changes = [resource_labels["idpk-expires"]]
  }

  release_channel {
    channel = "REGULAR"
  }

  ip_allocation_policy {
    cluster_secondary_range_name  = "pods"
    services_secondary_range_name = "services"
  }

  # Dataplane V2 enforces NetworkPolicies (the App composition writes one
  # per app); GKE's default dataplane ignores them.
  datapath_provider = "ADVANCED_DATAPATH"

  workload_identity_config {
    workload_pool = "${var.project_id}.svc.id.goog"
  }

  logging_config {
    enable_components = ["SYSTEM_COMPONENTS"]
  }
  monitoring_config {
    enable_components = ["SYSTEM_COMPONENTS"]
    managed_prometheus {
      enabled = false
    }
  }
}

resource "google_container_node_pool" "spot" {
  name     = "spot"
  cluster  = google_container_cluster.idpk.id
  location = var.zone

  initial_node_count = var.node_count.min
  autoscaling {
    min_node_count = var.node_count.min
    max_node_count = var.node_count.max
  }

  node_config {
    machine_type    = var.machine_type
    spot            = true
    disk_type       = "pd-balanced"
    disk_size_gb    = 50
    service_account = google_service_account.nodes.email
    oauth_scopes    = ["https://www.googleapis.com/auth/cloud-platform"]
    workload_metadata_config {
      mode = "GKE_METADATA"
    }
  }
}

# --- Postgres ----------------------------------------------------------------
# One shared instance, the cloud counterpart of the local postgres-server:
# the PostgresDatabase composition creates a database and a role per claim
# in it with provider-sql, as locally. Its admin password comes from the
# installation's SOPS secrets, as a write-only argument: it never lands in
# the state.

resource "google_sql_database_instance" "shared" {
  name                = "idpk-shared"
  database_version    = var.postgres_version
  region              = var.region
  deletion_protection = false

  settings {
    # Shared-core tiers only exist in the Enterprise edition, which isn't
    # the default from Postgres 16 on.
    edition           = "ENTERPRISE"
    tier              = var.postgres_tier
    availability_type = "ZONAL"
    location_preference {
      zone = var.zone
    }
    disk_type       = "PD_HDD"
    disk_size       = 10
    disk_autoresize = false

    ip_configuration {
      ipv4_enabled    = false
      private_network = google_compute_network.idpk.id
    }

    # On-demand demo: data lives as long as the cluster. Backups are #37.
    backup_configuration {
      enabled = false
    }
  }

  depends_on = [google_service_networking_connection.cloudsql]
}

# --- Workload identity grants ------------------------------------------------

# OpenBao's gcpckms seal reads the key's metadata and encrypts with it.
resource "google_kms_crypto_key_iam_member" "openbao" {
  for_each      = toset(["roles/cloudkms.cryptoKeyEncrypterDecrypter", "roles/cloudkms.viewer"])
  crypto_key_id = local.foundation.openbao_seal_key.id
  role          = each.value
  member        = local.ksa.openbao
  depends_on    = [google_container_cluster.idpk]
}

# cert-manager writes the DNS-01 challenges for the wildcard certificate,
# only in the installation's zone.
resource "google_dns_managed_zone_iam_member" "cert_manager" {
  managed_zone = local.foundation.dns_zone_name
  role         = "roles/dns.admin"
  member       = local.ksa.cert_manager
  depends_on   = [google_container_cluster.idpk]
}

# --- Entry point -------------------------------------------------------------
# One static IP for the platform Gateway's load balancer, and one wildcard
# record: every platform service and every app (https://<app>-<namespace>.
# <domain>) is a single label under the installation's domain, so no
# per-name record and no external-dns. The IP is released with the cluster
# (an unused reserved IP is billed too).

resource "google_compute_address" "gateway" {
  name   = "idpk-gateway"
  region = var.region
}

resource "google_dns_record_set" "wildcard" {
  managed_zone = local.foundation.dns_zone_name
  name         = "*.${var.domain}."
  type         = "A"
  ttl          = 300
  rrdatas      = [google_compute_address.gateway.address]
}

# A private DNS name for the instance, visible only from the VPC: the
# platform gives it the local server's in-cluster name with an ExternalName
# Service (platform/postgres-external/), which needs a DNS name. The first
# version used a selector-less Service and an EndpointSlice with the IP:
# Argo CD excludes EndpointSlices by default and never applied it.
resource "google_dns_managed_zone" "internal" {
  name       = "idpk-internal"
  dns_name   = "idpk.internal."
  visibility = "private"
  private_visibility_config {
    networks {
      network_url = google_compute_network.idpk.id
    }
  }
}

resource "google_dns_record_set" "postgres" {
  managed_zone = google_dns_managed_zone.internal.name
  name         = "postgres.idpk.internal."
  type         = "A"
  ttl          = 60
  rrdatas      = [google_sql_database_instance.shared.private_ip_address]
}

resource "google_sql_user" "postgres" {
  instance            = google_sql_database_instance.shared.name
  name                = "postgres"
  password_wo         = var.postgres_password
  password_wo_version = var.postgres_password_version
}
