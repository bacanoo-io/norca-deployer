# Region ap of the federation: a mirror of the configuration package of the
# origin eu. Same as eu.hcl but for the region, its addresses and the join
# list; see README.md.
#
#   norca-deployer validate -c examples/federation/ap.hcl
#   norca-deployer apply    -c examples/federation/ap.hcl

metadata {
  name       = "norca-ap"
  region     = "ap"
  datacenter = "ap-1"
}

release {
  version = "v0.2.0"
  source  = "official"
}

tuning {
  apply_sysctl         = true
  apply_firewall_rules = true

  firewall {
    cluster_cidrs = ["203.0.113.0/24"]
    api_cidrs     = ["203.0.113.0/24"]
    default_deny  = true
  }
}

security {
  tls_enabled           = true
  gossip_encryption_key = "AUTO_GENERATE"

  pki {
    ca_cert_path = "certs/ca.pem"
    ca_key_path  = "certs/ca.key"

    spiffe {
      enabled      = true
      trust_domain = "fed.example.com"
    }
  }

  acl {
    enabled        = true
    auto_bootstrap = true
  }
}

federation {
  origin  = "eu"
  regions = ["eu", "us", "ap"]
  weight  = 1

  labels = {
    tier = "mirror"
  }

  cidrs = ["192.0.2.0/24", "198.51.100.0/24", "203.0.113.0/24"]

  trusted_keys = ["federation.pub"]

  join = ["192.0.2.10"]  # The server of the origin.
}

rigger {
  sync_registries = ["global"]

  stack {
    rigger {
      name      = "operators"
      namespace = "norca-system"
      region    = "ap"
    }

    module "norca-gitops" {
      source  = "norca/norca-gitops"
      version = "~> 0.2"
    }
  }
}

inventory {
  masters {
    host     = "203.0.113.10"
    hostname = "ap-server"

    connection {
      mode         = "ssh"
      ssh_user     = "devops"
      ssh_key_path = "~/.ssh/norca_deployer"
      become       = true
    }
  }
}
