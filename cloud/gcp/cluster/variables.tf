variable "project_id" {
  type = string
}

variable "state_bucket" {
  description = "The bucket holding both stacks' state: this stack reads the foundation's outputs from it."
  type        = string
}

variable "region" {
  type    = string
  default = "europe-west1"
}

variable "zone" {
  description = "One zone: a zonal cluster's management fee is covered by GKE's free tier, a regional one's isn't."
  type        = string
  default     = "europe-west1-b"
}

variable "machine_type" {
  description = "The platform alone uses about 7 GiB of memory on kind (46 pods): two e2-standard-4 leave room for tenants."
  type        = string
  default     = "e2-standard-4"
}

variable "node_count" {
  description = "Minimum and maximum nodes of the spot node pool."
  type        = object({ min = number, max = number })
  default     = { min = 2, max = 3 }
}

variable "postgres_version" {
  description = "Same major as the local profile (platform/postgres-server/values.yaml, # postgres-version)."
  type        = string
  default     = "POSTGRES_18"
}

variable "postgres_tier" {
  description = "Shared-core: the smallest and cheapest tier, not covered by Cloud SQL's SLA. A demo, not production."
  type        = string
  default     = "db-f1-micro"
}

variable "domain" {
  description = "The installation's domain (IDPK_DOMAIN): platform services at https://<name>.<domain>. Inside the foundation's zone."
  type        = string
}

variable "postgres_password" {
  description = "The postgres user's password: the installation's postgres-admin-conn value, decrypted by `make cloud-up`. Write-only, never stored."
  type        = string
  sensitive   = true
  ephemeral   = true
}

variable "postgres_password_version" {
  description = "Bump to send a new postgres_password: write-only arguments are only sent when their version changes."
  type        = number
  default     = 1
}

variable "expires_at" {
  description = "Unix time after which the cloud-ttl workflow stops the cluster. Set by make cloud-up (now + CLOUD_TTL hours)."
  type        = number
}
