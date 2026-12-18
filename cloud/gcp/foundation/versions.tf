terraform {
  required_version = ">= 1.10"
  required_providers {
    google = {
      source  = "hashicorp/google"
      version = "~> 7.0"
    }
  }
  # The bucket is created by `make cloud-state-bucket`, before this stack:
  # its name comes from -backend-config (cloud/gcp/README.md).
  backend "gcs" {
    prefix = "foundation"
  }
}

provider "google" {
  project               = var.project_id
  region                = var.region
  user_project_override = true
  billing_project       = var.project_id
}
