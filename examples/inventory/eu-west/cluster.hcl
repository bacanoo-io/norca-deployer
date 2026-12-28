# The plan of the region eu-west. Its nodes are in ../inventory/eu-west.
#
#   norca-deployer apply -c examples/inventory/eu-west/cluster.hcl

metadata {
  name       = "shop-eu-west"
  region     = "eu-west"
  datacenter = "eu-west-a"
}

release {
  version = "v0.2.0"
}

security {
  tls_enabled           = true
  gossip_encryption_key = "AUTO_GENERATE"
}

inventory {
  dir = "../inventory"
}
