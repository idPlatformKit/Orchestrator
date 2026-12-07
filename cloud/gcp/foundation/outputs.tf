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
