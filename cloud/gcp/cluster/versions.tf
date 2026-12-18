terraform {
  required_version = ">= 1.10"
  required_providers {
    google = {
      source  = "hashicorp/google"
      version = "~> 7.0"
    }
  }
  backend "gcs" {
    prefix = "cluster"
  }
}

provider "google" {
  project = var.project_id
  region  = var.region
}
