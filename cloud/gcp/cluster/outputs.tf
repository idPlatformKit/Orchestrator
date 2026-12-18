output "cluster" {
  value = {
    name     = google_container_cluster.idpk.name
    location = google_container_cluster.idpk.location
  }
}

output "get_credentials" {
  description = "Points kubectl at the cluster."
  value       = "gcloud container clusters get-credentials ${google_container_cluster.idpk.name} --zone ${var.zone} --project ${var.project_id}"
}

output "postgres" {
  description = "The shared instance, for provider-sql's admin connection."
  value = {
    instance   = google_sql_database_instance.shared.name
    private_ip = google_sql_database_instance.shared.private_ip_address
    host       = trimsuffix(google_dns_record_set.postgres.name, ".")
  }
}

# What the root Application needs in the gcp profile (bootstrap/apps,
# `gcp:`), written by `make cloud-gitops`.
output "root_values" {
  value = {
    profile = "gcp"
    domain  = var.domain
    gcp = {
      project      = var.project_id
      region       = var.region
      dnsZone      = local.foundation.dns_zone_name
      gatewayIP    = google_compute_address.gateway.address
      postgresHost = trimsuffix(google_dns_record_set.postgres.name, ".")
      kmsKeyRing   = local.foundation.openbao_seal_key.key_ring
      kmsCryptoKey = local.foundation.openbao_seal_key.crypto_key
    }
  }
}
