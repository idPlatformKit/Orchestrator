variable "project_id" {
  description = "The installation's GCP project, created beforehand with billing linked."
  type        = string
}

variable "region" {
  description = "Region of the KMS key ring, close to the cluster's zone."
  type        = string
  default     = "europe-west1"
}

variable "dns_zone" {
  description = "The DNS name delegated to Cloud DNS (the registrar points its NS records at the zone's name servers), e.g. idpk.xyz."
  type        = string
}

variable "billing_account" {
  description = "Billing account ID, for the budget alert. Empty: no budget (not recommended)."
  type        = string
  default     = ""
}

variable "monthly_budget" {
  description = "Monthly budget in the billing account's currency: alerts at 50, 90 and 100 %."
  type        = number
  default     = 20
}

variable "ttl_repository" {
  description = "GitHub repository (owner/name) whose cloud-ttl workflow may stop the cluster, through workload identity federation. Empty: no TTL identity."
  type        = string
  default     = ""
}
