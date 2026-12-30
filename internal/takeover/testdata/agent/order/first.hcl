# A directory of configuration between two files. A later value counts.
region     = "eu"
datacenter = "dc1"
name       = "one"
log_level  = "DEBUG"

leave_on_terminate = true

client {
  enabled   = true
  servers   = ["10.0.0.1"]
  meta { rack = "r1" }
  options   = { "driver.allowlist" = "docker" }
  host_volume "data" { path = "/srv/data" }
  server_join {
    retry_join = ["10.0.0.1", "10.0.0.2"]
    retry_interval = "15s"
  }
}

plugin "docker" {
  config {
    allow_privileged = true
    volumes { enabled = true }
  }
}
