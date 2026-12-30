datacenter = "dc2"
client {
  servers = ["10.0.0.2"]
  meta { zone = "a", rack = "r2" }
  host_volume "data" { read_only = true }
  host_volume "logs" { path = "/srv/logs" }
  server_join { retry_join = ["10.0.0.3"] }
}
