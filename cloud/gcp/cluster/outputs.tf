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
  }
}
