# No defaults here: these are private or differ per account.

variable "project" {
  description = "Google Cloud project ID (must already exist, with billing on)"
  type        = string
}

variable "billing_account" {
  description = "Billing account ID, like 000000-000000-000000"
  type        = string
}

variable "alert_email" {
  description = "Where downtime and budget alerts are sent"
  type        = string
}

# Pass it as the environment variable TF_VAR_db_password, not in a file.
variable "db_password" {
  description = "Password for the Postgres user"
  type        = string
  sensitive   = true # hide it in terminal output
  ephemeral   = true # never write it to the state or plan file
}

variable "region" {
  description = "Mumbai, close to the users"
  type        = string
  default     = "asia-south1"
}

variable "zone" {
  description = "Data centre inside the region"
  type        = string
  default     = "asia-south1-a"
}

variable "machine_type" {
  description = "VM size (e2-standard-2 = 2 CPUs, 8 GB memory)"
  type        = string
  default     = "e2-standard-2"
}

variable "db_tier" {
  description = "Database size (db-custom-1-3840 = 1 CPU, 3.75 GB memory)"
  type        = string
  default     = "db-custom-1-3840"
}

variable "budget_inr" {
  description = "Budget in rupees for the whole contest period"
  type        = number
  default     = 18000
}
