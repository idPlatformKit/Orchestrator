output "name_servers" {
  description = "Set these as the domain's name servers at the registrar (once)."
  value       = google_dns_managed_zone.installation.name_servers
}

output "dns_zone_name" {
  value = google_dns_managed_zone.installation.name
}

output "openbao_seal_key" {
  description = "For OpenBao's gcpckms seal."
  value = {
    project    = var.project_id
    region     = var.region
    key_ring   = google_kms_key_ring.openbao.name
    crypto_key = google_kms_crypto_key.openbao_seal.name
    id         = google_kms_crypto_key.openbao_seal.id
  }
}

output "ttl_workload_identity_provider" {
  description = "The cloud-ttl workflow's repository variable IDPK_GCP_WORKLOAD_IDENTITY_PROVIDER."
  value       = var.ttl_repository == "" ? "" : google_iam_workload_identity_pool_provider.github[0].name
}
