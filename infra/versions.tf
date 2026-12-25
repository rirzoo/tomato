terraform {
  # 1.11 is the first version that can send a password without saving it in state.
  required_version = ">= 1.11"

  required_providers {
    google = {
      source  = "hashicorp/google"
      version = "~> 8.12" # any 8.x from 8.12 on, never 9
    }
    random = {
      source  = "hashicorp/random"
      version = "~> 3.9"
    }
  }

  # No backend block, so state is a local file. One person runs this from one laptop.
}

# The login comes from the GOOGLE_OAUTH_ACCESS_TOKEN environment variable.
provider "google" {
  project = var.project
  region  = var.region
  zone    = var.zone

  # The budgets API rejects a personal login unless we name the project making the calls.
  user_project_override = true
  billing_project       = var.project
}
