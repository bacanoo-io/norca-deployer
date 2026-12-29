# The plan of the region us-east. Its nodes are in ../inventory/us-east.
#
#   norca-deployer plan  -c examples/inventory/us-east/cluster.hcl   # --offline: without the nodes
#   norca-deployer apply -c examples/inventory/us-east/cluster.hcl

metadata {
  name       = "shop-us-east"
  region     = "us-east"               # The directory that is read below inventory.dir.
  datacenter = "us-east-a"
}

release {
  version = "v0.2.0"
}

security {
  tls_enabled           = true
  gossip_encryption_key = "AUTO_GENERATE"
}

inventory {
  dir = "../inventory"                 # Relative to this file.
}
