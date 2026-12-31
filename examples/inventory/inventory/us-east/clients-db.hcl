clients {
  hostname = "us-east-db-1"
  host     = "10.1.0.31"

  storage_devices {
    data = "/dev/disk/by-id/nvme-Example_SSD_1TB_S4EV0011"
  }

  client_settings {
    node_pool = "storage"              # Over the pool of the defaults.
    drivers   = ["exec"]               # A list replaces the one of the defaults.
    meta {
      disk = "nvme"                    # Joined with the meta of the defaults.
    }
  }
}
