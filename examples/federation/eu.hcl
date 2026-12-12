# Region eu of a federation of three regions in the regional mode: eu is the
# origin, which publishes the configuration package; us and ap mirror it.
# The three plans (eu.hcl, us.hcl, ap.hcl) are in one directory and differ
# in the region, the addresses and the join list only; see README.md.
#
#   norca-deployer validate -c examples/federation/eu.hcl
#   norca-deployer apply    -c examples/federation/eu.hcl

metadata {
  name       = "norca-eu"
  region     = "eu"
  datacenter = "eu-1"
}

release {
  version = "v0.2.0"
  source  = "official"
}

tuning {
  apply_sysctl         = true
  apply_firewall_rules = true

  firewall {
    # The own network of the region: the Raft, Serf LAN and API ports.
    cluster_cidrs = ["192.0.2.0/24"]
    api_cidrs     = ["192.0.2.0/24"]
    default_deny  = true
  }
}

security {
  tls_enabled           = true
  gossip_encryption_key = "AUTO_GENERATE"

  pki {
    # The CA of the federation: the same files in every plan (the regions
    # must trust each other). Put them in certs/ next to the plans.
    ca_cert_path = "certs/ca.pem"
    ca_key_path  = "certs/ca.key"

    spiffe {
      enabled      = true
      trust_domain = "fed.example.com"  # Written out and the same in every region.
    }
  }

  acl {
    enabled        = true
    auto_bootstrap = true  # The region bootstraps its own ACLs.
  }
}

federation {
  origin  = "eu"
  regions = ["eu", "us", "ap"]
  weight  = 1

  labels = {
    tier = "primary"
  }

  # The networks of the regions, open to Serf WAN, RPC and the bus leaf port
  # of the servers.
  cidrs = ["192.0.2.0/24", "198.51.100.0/24", "203.0.113.0/24"]

  # The public key the packages are signed with (federation.pub of
  # rigger key generate, next to the plans). With it apply writes the
  # configuration binding of the region, the Binding federation of
  # norca-system, which applies the package.
  trusted_keys = ["federation.pub"]

  # The first region has no one to join; the other plans join this server.
}

# The operator norca-gitops runs the configuration binding. Its module
# registers the kind of the Binding, so apply writes the binding after the
# stack. It serves every namespace (namespace = "*", the default),
# norca-system included.
rigger {
  sync_registries = ["global"]

  stack {
    rigger {
      name      = "operators"
      namespace = "norca-system"
      region    = "eu"
    }

    module "norca-gitops" {
      source  = "norca/norca-gitops"
      version = "~> 0.2"
    }
  }
}

inventory {
  masters {
    host     = "192.0.2.10"
    hostname = "eu-server"

    connection {
      mode         = "ssh"
      ssh_user     = "devops"
      ssh_key_path = "~/.ssh/norca_deployer"
      become       = true
    }
  }
}
