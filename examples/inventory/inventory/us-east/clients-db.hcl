clients {
  hostname = "us-east-db-1"
  host     = "10.1.0.31"

  client_settings {
    node_pool = "storage"              # Over the pool of the defaults.
    drivers   = ["exec"]               # A list replaces the one of the defaults.
    meta {
      disk = "nvme"                    # Joined with the meta of the defaults.
    }
  }
}
