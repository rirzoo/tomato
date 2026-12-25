output "ip" {
  value = google_compute_address.web.address
}

output "url" {
  value = "https://${local.host}"
}

output "vm_name" {
  value = google_compute_instance.tomato.name
}

output "zone" {
  value = google_compute_instance.tomato.zone
}

output "db_private_ip" {
  value = google_sql_database_instance.tomato.private_ip_address
}

output "db_instance" {
  value = google_sql_database_instance.tomato.name
}
