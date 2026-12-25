locals {
  # sslip.io is a free DNS service: 1.2.3.4.sslip.io points to 1.2.3.4.
  # That gives us a hostname for HTTPS without buying a domain.
  host = "${google_compute_address.web.address}.sslip.io"
}

# The budget needs the project's number, not its ID.
data "google_project" "this" {}

# ---------- Network ----------

# Our own network. It starts closed: only the firewall rules below let traffic in.
resource "google_compute_network" "main" {
  name                    = "tomato"
  auto_create_subnetworks = false
}

resource "google_compute_subnetwork" "main" {
  name                     = "tomato"
  network                  = google_compute_network.main.id
  region                   = var.region
  ip_cidr_range            = "10.10.0.0/24"
  private_ip_google_access = true # reach Google APIs without the public internet
}

# Cloud SQL runs in a network owned by Google. These two blocks set aside some
# private addresses for it and connect that network to ours, so the database
# never needs a public address.
resource "google_compute_global_address" "sql_range" {
  name          = "tomato-sql"
  network       = google_compute_network.main.id
  purpose       = "VPC_PEERING"
  address_type  = "INTERNAL"
  address       = "10.20.0.0" # clear of our subnet and Docker's own networks
  prefix_length = 20
}

resource "google_service_networking_connection" "sql" {
  network                 = google_compute_network.main.id
  service                 = "servicenetworking.googleapis.com"
  reserved_peering_ranges = [google_compute_global_address.sql_range.name]
}

# Port 80 is open because Caddy uses it to redirect visitors to HTTPS.
resource "google_compute_firewall" "web" {
  name          = "tomato-web"
  network       = google_compute_network.main.id
  source_ranges = ["0.0.0.0/0"]
  target_tags   = ["web"]

  allow {
    protocol = "tcp"
    ports    = ["80", "443"]
  }
}

# SSH only through IAP, Google's login gateway. It checks the Google account
# first and always connects from this address range.
resource "google_compute_firewall" "ssh" {
  name          = "tomato-ssh-iap"
  network       = google_compute_network.main.id
  source_ranges = ["35.235.240.0/20"]
  target_tags   = ["web"]

  allow {
    protocol = "tcp"
    ports    = ["22"]
  }
}

# A fixed address, so the URL survives reboots and VM replacement.
resource "google_compute_address" "web" {
  name   = "tomato"
  region = var.region
}

# ---------- Server ----------

# The VM's own identity. It has no roles, so someone who breaks into the VM
# can't use it to touch the rest of the project.
resource "google_service_account" "vm" {
  account_id   = "tomato-vm"
  display_name = "Tomato VM (no roles)"
}

resource "google_compute_instance" "tomato" {
  name         = "tomato"
  zone         = var.zone
  machine_type = var.machine_type
  tags         = ["web"]

  # Changing the size needs a stop and start; let Terraform do that.
  allow_stopping_for_update = true

  boot_disk {
    initialize_params {
      image = "debian-cloud/debian-12"
      size  = 30
      type  = "pd-balanced"
    }
  }

  network_interface {
    subnetwork = google_compute_subnetwork.main.id
    access_config {
      nat_ip = google_compute_address.web.address
    }
  }

  metadata = {
    enable-oslogin = "TRUE" # SSH access follows Google accounts, not loose key files

    # Set here because the separate metadata_startup_script argument would
    # delete and rebuild the VM each time the script changes.
    startup-script = file("${path.module}/startup.sh")
  }

  service_account {
    email = google_service_account.vm.email
    # Scopes are only an upper limit. With no roles, this still allows nothing.
    scopes = ["cloud-platform"]
  }

  # Google's defaults, written out: record and check that the VM boots untampered.
  shielded_instance_config {
    enable_vtpm                 = true
    enable_integrity_monitoring = true
  }

  scheduling {
    automatic_restart   = true      # start again after a crash
    on_host_maintenance = "MIGRATE" # move to another machine without stopping
  }
}

# ---------- Database ----------

# A deleted Cloud SQL name can't be reused for a week, so add a random ending.
resource "random_id" "db" {
  byte_length = 3
}

resource "google_sql_database_instance" "tomato" {
  name             = "tomato-${random_id.db.hex}"
  region           = var.region
  database_version = "POSTGRES_17"

  # Two locks against deletion: this one stops Terraform, and the one in
  # settings stops everyone, including the web console.
  deletion_protection = true

  settings {
    # Must be written out: Postgres 17 otherwise gets ENTERPRISE_PLUS, which
    # costs more and doesn't offer our small size.
    edition           = "ENTERPRISE"
    tier              = var.db_tier
    availability_type = "ZONAL" # one copy; a standby would double the cost

    disk_type             = "PD_SSD"
    disk_size             = 10
    disk_autoresize       = true
    disk_autoresize_limit = 30 # GB, so runaway growth can't run up the bill

    deletion_protection_enabled = true

    location_preference {
      zone = var.zone # same zone as the VM, for fast queries
    }

    ip_configuration {
      ipv4_enabled    = false # no public address
      private_network = google_compute_network.main.id
      ssl_mode        = "ENCRYPTED_ONLY"
    }

    # Times are UTC. 21:00 UTC is 02:30 in India.
    backup_configuration {
      enabled    = true
      start_time = "21:00"
    }

    maintenance_window {
      day  = 7 # Sunday
      hour = 21
    }
  }

  lifecycle {
    # The disk grows by itself. Without this, Terraform would try to shrink it
    # back to 10 GB, which means replacing the database.
    ignore_changes = [settings[0].disk_size]
  }

  # Terraform can't see that the private connection has to exist first.
  depends_on = [google_service_networking_connection.sql]
}

resource "google_sql_database" "tomato" {
  name     = "tomato"
  instance = google_sql_database_instance.tomato.name
}

resource "google_sql_user" "tomato" {
  name     = "tomato"
  instance = google_sql_database_instance.tomato.name

  # "wo" means write-only: sent to Google, never saved in the state file.
  # Terraform therefore can't notice a new password. Raise the version to send it.
  password_wo         = var.db_password
  password_wo_version = 1

  # Postgres refuses to drop a user that owns tables, which would block a
  # teardown. Skip that step; the user goes when the instance goes.
  deletion_policy = "ABANDON"
}

# ---------- Alerts ----------

resource "google_monitoring_notification_channel" "email" {
  display_name = "Tomato alerts"
  type         = "email"
  labels = {
    email_address = var.alert_email
  }
}

# Google opens our health page from several parts of the world every 5 minutes.
resource "google_monitoring_uptime_check_config" "health" {
  display_name = "tomato-health"
  period       = "300s"
  timeout      = "10s"

  http_check {
    path         = "/health"
    port         = 443
    use_ssl      = true
    validate_ssl = true # a broken or expired certificate also counts as down
  }

  monitored_resource {
    type = "uptime_url"
    labels = {
      project_id = var.project
      host       = local.host
    }
  }
}

resource "google_monitoring_alert_policy" "down" {
  display_name          = "Tomato is down"
  combiner              = "OR" # required, though we have only one condition
  notification_channels = [google_monitoring_notification_channel.email.id]

  conditions {
    display_name = "Health check failing from 2 or more regions"

    condition_threshold {
      filter = join(" AND ", [
        "metric.type = \"monitoring.googleapis.com/uptime_check/check_passed\"",
        "metric.labels.check_id = \"${google_monitoring_uptime_check_config.health.uptime_check_id}\"",
        "resource.type = \"uptime_url\"",
      ])

      # Take each region's latest result and count the failures. One failing
      # region may be a network problem elsewhere, so alert at more than 1.
      aggregations {
        alignment_period     = "1200s"
        per_series_aligner   = "ALIGN_NEXT_OLDER"
        cross_series_reducer = "REDUCE_COUNT_FALSE"
        group_by_fields      = ["resource.label.*"]
      }
      comparison      = "COMPARISON_GT"
      threshold_value = 1
      duration        = "60s"

      trigger {
        count = 1
      }
    }
  }
}

# This only sends emails. It does not stop spending.
resource "google_billing_budget" "contest" {
  billing_account = var.billing_account
  display_name    = "Tomato contest"

  budget_filter {
    projects = ["projects/${data.google_project.this.number}"]

    # Count the cost before free credit. Otherwise the credit makes the bill
    # look like zero and no alert is ever sent.
    credit_types_treatment = "EXCLUDE_ALL_CREDITS"

    # One total for the whole contest, not a new budget each month.
    custom_period {
      start_date {
        year  = 2026
        month = 12
        day   = 23
      }
      end_date {
        year  = 2027
        month = 1
        day   = 31
      }
    }
  }

  amount {
    specified_amount {
      currency_code = "INR" # must match the billing account's currency
      units         = tostring(var.budget_inr)
    }
  }

  threshold_rules {
    threshold_percent = 0.5
  }
  threshold_rules {
    threshold_percent = 0.8
  }

  # Billing admins get the email by default; this adds our alert address.
  all_updates_rule {
    monitoring_notification_channels = [google_monitoring_notification_channel.email.id]
  }
}
