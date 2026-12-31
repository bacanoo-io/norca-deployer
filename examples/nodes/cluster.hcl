# Production-style Norca cluster in HCL (same content as cluster.yaml):
# 3 servers and 3 clients (2 Linux with Docker, 1 Windows) in one region.
#
# HCL plans use the same keys as YAML plans. Objects are blocks; a list of
# objects is a repeated block (one "masters" block per server, one "install"
# block per package). Windows paths need doubled backslashes in HCL strings.
#
#   norca-deployer apply -c examples/nodes/cluster.hcl

version = "norca.io/v1alpha1"
kind    = "DeploymentPlan"

# A value that the plan needs in many places can be a variable. A reference is
# always in quotes, for example cluster_cidrs = ["${var.cluster_net}"] below.
# variables {
#   cluster_net = "10.8.0.0/24"
# }

metadata {
  name       = "norca-prod"            # Cluster name; also the CN of the generated CA.
  region     = "eu-central"            # One plan = one region.
  datacenter = "dc1"                   # Default datacenter; nodes may override it.
}

release {
  version = "v0.2.0"
  source  = "official"                 # official | custom-url | local-path | host-package

  # Norca from a Debian package instead (Linux-only clusters); add the
  # package to host_packages:
  # source  = "host-package"
  # package = "norca"
}

cni {
  install = true                       # CNI plugins on the Linux clients.
  version = "v1.9.1"
  source  = "official"
}

upgrade {
  max_parallel_clients = 1             # Clients restarted at the same time.
  health_timeout       = 240           # Seconds a restarted agent has to become healthy.
}

paths {
  linux {
    bin_dir        = "/usr/local/bin"
    config_dir     = "/etc/norca.d"
    data_dir       = "/srv/norca/data"  # Raft data and allocation state on a data partition.
    log_dir        = "/var/log/norca"
    tls_dir        = "/etc/norca.d/tls"
    cni_bin_dir    = "/opt/cni/bin"
    cni_config_dir = "/opt/cni/config"
    apps_dir       = "/opt/norca/apps"
  }
  windows {
    data_dir = "D:\\norca\\data"
    apps_dir = "C:\\norca\\apps"
  }
}

tuning {
  apply_sysctl          = true         # Kernel parameters and bridge modules.
  apply_firewall_rules  = true         # Open 4646-4648.
  open_ephemeral_ports  = true         # Open 20000-32000 on the clients.
  setup_logrotate       = true         # Agent log file with rotation.
  windows_long_paths    = true         # LongPathsEnabled on Windows nodes.
  file_descriptor_limit = 131072       # LimitNOFILE of the agent service.

  firewall {                           # Who may reach the Norca ports (Linux nodes only).
    cluster_cidrs = ["10.8.0.0/24"]                  # RPC and Serf (and allocation ports by default).
    api_cidrs     = ["10.8.0.0/24", "192.0.2.0/24"]  # HTTP API and UI on the servers.
    # ephemeral_cidrs = ["0.0.0.0/0"]  # Allocation ports; default cluster_cidrs. Host mode
                                       # only: allocations in bridge mode are not limited.
    extra_ports {                      # Static workload ports (NATS clients).
      port  = "4222"
      cidrs = ["10.8.0.0/24"]
      roles = ["client"]
    }
    default_deny  = true               # Everything else denied (nftables or ufw); SSH stays open.
  }
}

network {
  bind_address     = "0.0.0.0"
  interface_prefix = "wg"              # Nodes without cluster_address: their address is on the first "wg*" card.
  # If the provider names the cards, take the range of the private network in place of the name:
  # cluster_network = "10.8.0.0/16"

  ports {
    http = 4646
    rpc  = 4647
    serf = 4648
  }

  # dynamic_ports {                    # Allocation port range (default 20000-32000);
  #   min = 21000                      # the firewall opens the same range.
  #   max = 29000
  # }
}

security {
  tls_enabled            = true
  verify_server_hostname = true
  verify_https_client    = false
  gossip_encryption_key  = "AUTO_GENERATE"

  pki {
    generate_worker_pool_cert  = true                  # certs/client-pool.pem for clients added outside the deployer.
    server_additional_dns_sans = ["norca.example.com"] # Extra DNS names in the server certificates.
    server_additional_ip_sans  = ["10.8.0.100"]        # Extra IP addresses in the server certificates.

    # ca_copies "monitoring" { # A machine outside the plan with a copy of the CA: `pki send-ca` gives it to it.
    #   address = "10.8.0.50"
    #   path    = "/etc/prometheus/norca-ca.pem"
    #   restart = "prometheus"
    #   cli     = false # true: also certs/cli.pem and its key, an operator certificate for verify_https_client.
    # }

    spiffe {                           # SPIFFE IDs in the certificates (for SPIFFE consumers).
      enabled      = true
      trust_domain = "prod.example.com" # Nodes: spiffe://prod.example.com/norca/eu-central/<server|client>/<hostname>
    }
  }

  acl {
    enabled                 = true
    auto_bootstrap          = true
    management_token_output = ".norca-deployer/management-token-eu-central"

    policies {                         # Created after the bootstrap.
      name        = "events-reader"
      description = "Reads the event stream from the system bus"
      rules_file  = "policies/events-reader.hcl"
    }
  }
}

# With a server of the role standby (server_settings.role), autopilot needs a
# target number of voters to promote it when a voter fails:
# autopilot {
#   target_voters          = 3           # The voter-role servers.
#   standby_failover_after = "1m"        # A voter unhealthy this long gives its vote to a standby.
#   standby_cooldown       = "5m"        # The least time between two changes of a standby's vote.
# }

backup {
  enabled  = false                     # Enable after filling in a real destination and age recipient.
  schedule = "0 */2 * * *"
  # prefer_observer = true             # An observer server takes the backups; the leader when none can.

  destination {
    name             = "s3-primary"
    type             = "s3"            # s3 or directory
    endpoint         = "https://s3.example.com:9000"
    bucket           = "norca-backups"
    prefix           = "clusters/eu-central"
    force_path_style = true
    # region         = "us-east-1"
    # ca_file        = "keys/s3-ca.pem"  # The CA of the endpoint, relative to the plan; uploaded to the servers.
    # auth {                             # Without it, the servers find a login by themselves (type "node").
    #   type       = "keys"
    #   access_key = "norca-backup"
    #   secret_key = "!enc:v1:aes-gcm:..." # Of norca-deployer secret encrypt.
    # }
    # auth {                             # Or a profile of an AWS credentials file beside the plan.
    #   type    = "file"
    #   file    = "keys/aws-credentials.enc" # Of norca-deployer secret encrypt --file.
    #   profile = "norca-backup"
    # }
  }

  # destination {                      # The servers write each backup to every destination.
  #   name = "nas"
  #   type = "directory"
  #   path = "/mnt/backup"             # Shared storage of all servers.
  # }

  encryption {                         # validate refuses this one: write your own public key there.
    recipients = ["age1examplerecipientreplacewithyourownpublickeyxxxxxxxxxxxxxxxxxxxxxxxxxx"]
  }

  # signing {                          # Local files, relative to the plan.
  #   key_file     = "keys/backup-signing.pem.enc" # Signs every backup; uploaded to the servers.
  #   trusted_keys = ["keys/backup-signing.pub"]   # Backups of unknown origin need one of these keys.
  # }

  retention {
    keep_hourly  = 24
    keep_daily   = 7
    keep_weekly  = 4
    keep_monthly = 6
  }
}

metrics_store {                        # The same metrics_store block on every server.
  retention          = "14d"           # 1h to 30d, "336h" or "14d".
  max_disk_size      = "4GiB"
  host_retention     = "7d"            # Host statistics, Raft and bus history.
  host_max_disk_size = "1GiB"
}

bus {                                  # The same bus block on every server (the system bus).
  consul_kv_max_bytes = "256MiB"       # Size limit of the Consul KV; its values are encrypted
}                                      # with the keyring.

mtls {                                 # The same mtls block on every server: the CA of native mTLS.
  leaf_cert_ttl = "12h"                # Workload certificates (at least 10m); link certificates of
}                                      # region links take it too, but last 24h at most.

# The seal of the keyring. With shares every server that apply restarts is
# sealed until its share holders unseal it (norca operator unseal); the
# deployer never holds the shares.
# keyring {
#   seal      = "shares"
#   shares    = 5
#   threshold = 3
# }

# Admission webhooks the servers call before they accept a job; the files are
# uploaded into the TLS directory of every server.
# admission {
#   webhooks {
#     name               = "policy"
#     url                = "https://policy.internal:8443/review"
#     exclude_namespaces = ["norca-system"]
#     ca_file            = "certs/policy-ca.pem"
#   }
# }

# Names in /etc/hosts of the Linux nodes, in a section of the deployer (a few
# names; DNS for many):
# hosts {
#   servers = true                     # The servers at their address in the cluster.
#   entries {
#     address = "10.0.5.20"
#     names   = ["db-1", "db-1.example.internal"]
#   }
# }

host_packages {
  update_cache = true
  lock_timeout = 300

  apt {                                # Nodes whose package manager is apt (Debian, Ubuntu).
    repositories {
      name          = "docker"           # -> /etc/apt/sources.list.d/norca-docker.sources
      uri           = "https://download.docker.com/linux/debian"
      suite         = "bookworm"
      components    = ["stable"]
      architectures = ["amd64"]
      key_file      = "keys/docker.asc"  # Signed-By keyring uploaded from the deployer machine.
      pin_priority  = 600
      roles         = ["client"]         # Only on the clients.
    }

    # With release.source host-package: Norca itself as a Debian package.
    # install {
    #   name    = "norca"
    #   version = "0.2.0-1"
    #   hold    = true
    #   # file  = "debs/norca_0.2.0-1_{arch}.deb"   # or a local .deb
    # }
    install {
      name  = "docker-ce"
      roles = ["client"]
    }
    install {
      name  = "docker-ce-cli"
      roles = ["client"]
    }
    install {
      name  = "containerd.io"
      roles = ["client"]
    }
    install {
      name = "chrony"                    # Time sync on every node.
    }
    install {
      name = "nftables"                  # nft, for the firewall of default_deny.
    }
  }

  dnf {                                # Nodes whose package manager is dnf (RHEL, Rocky Linux, AlmaLinux 9+).
    repositories {
      name     = "docker"                # -> /etc/yum.repos.d/norca-docker.repo (gpgcheck=1)
      baseurl  = "https://download.docker.com/linux/rhel/$releasever/$basearch/stable"
      key_file = "keys/docker.asc"       # ASCII-armored.
      priority = 10                      # Lower wins; dnf's default is 99.
      include  = ["containerd.io", "docker-ce", "docker-ce-cli"]
      roles    = ["client"]
    }
    install {
      name  = "docker-ce"
      roles = ["client"]
    }
    install {
      name  = "docker-ce-cli"
      roles = ["client"]
    }
    install {
      name    = "containerd.io"
      version = "1.7.27-3.1.el9"         # [epoch:]version-release; held with versionlock.
      hold    = true
      roles   = ["client"]
    }
    install {
      name = "chrony"
    }
  }

  apk {                                # Nodes whose package manager is apk (Alpine 3.22+).
    install {
      name  = "docker"                   # From the community repository of the node.
      roles = ["client"]
    }
    install {
      name = "chrony"
    }
    install {
      name = "nftables"                  # nft, for the firewall of default_deny.
    }
  }
}

storage "norca-data" {                 # A file system on an empty disk of its own (Linux nodes).
  hosts      = ["norca-server-01", "norca-server-02", "norca-server-03"]
  # node_pools = ["storage"]           # Also the nodes of these node pools, for many machines.
  filesystem = "xfs"                   # xfs (default) or ext4.
  mount      = "/srv/norca"            # data_dir (paths above) is in it.
  # adopt    = true                    # Mount a file system that is on the disk already. A disk that
                                       # is not empty is never formatted, whatever the plan says.
}

# libvirt {                            # VM hosts: libvirt, QEMU and KVM on these clients.
#   hosts = ["norca-worker-01"]
#   # node_pools = ["kvm"]             # Also the clients of these node pools (vm and storage too).
# }
#
# vm {                                 # The VM driver of Norca on them.
#   pools "local" {
#     path     = "/var/lib/norca-vms"  # Directory for the disks of the VMs. It is never deleted.
#     reserved = "10%"                 # Stays free.
#   }
#   image_cache {
#     max_size = "100GiB"
#   }
# }

scripts {
  name     = "docker-log-limits"
  phase    = "post_packages"           # After Docker is installed.
  roles    = ["client"]
  families = ["debian", "rhel"]        # systemctl: not on Alpine.
  inline = <<EOT
cat > /etc/docker/daemon.json <<'EOF'
{"log-driver": "json-file", "log-opts": {"max-size": "50m", "max-file": "3"}}
EOF
systemctl restart docker
EOT
}

scripts {
  name        = "windows-firewall"
  phase       = "pre_install"
  interpreter = "powershell"           # Windows PowerShell 5.1: the Windows client only.
  path        = "scripts/windows-firewall.ps1"
  env {
    CLUSTER_CIDRS    = "10.8.0.0/24"
    AGENT_PORTS      = "4646,4647"
    ALLOCATION_PORTS = "20000-32000"
  }
}

secrets {                              # Written after the cluster is up, before the Rigger stack.
  store = "builtin"                    # external: secrets come from an external store (skipped here).

  # NATS user passwords (generated once, kept in .norca-deployer/generated/).
  bootstrap {
    path  = "nats/users/app"
    items = { password = "!generate:nats-app" }
  }
  bootstrap {
    path  = "nats/users/ops"
    items = { password = "!generate:nats-ops" }
  }
  # bootstrap {
  #   path      = "apps/mailer"
  #   items     = { user = "mailer", password = "!enc:v1:aes-gcm:...", ca = "@certs/smtp-ca.pem" }
  #   overwrite = true
  # }
  # bootstrap {
  #   type  = "variable"
  #   path  = "nomad/jobs/billing"
  #   items = { api_url = "https://billing.example.com" }
  # }
  # bootstrap {                          # A token the operator modules read: in their namespace.
  #   type      = "variable"
  #   path      = "providers/dns-eu"
  #   namespace = "norca-system"
  #   items     = { token = "!enc:v1:aes-gcm:..." }
  # }
}

# A Rigger stack, applied after the secrets: the base services of the cluster
# as modules. The stack.hcl is written in the plan, as the body of the stack
# block (or stack_dir = "<directory>" for a stack with files of its own). Its
# lock file is kept in .norca-deployer/rigger-stack/, so the versions stay from
# one apply to the next.
rigger {
  sync_registries = ["global"]         # The servers sync the global registry before the stack.
  # prune         = true               # Uninstall the releases that were removed from the stack.

  stack {
    rigger {
      name   = "base"                  # Recorded in every release as its owner.
      region = "eu-central"            # The region of this plan (metadata.region).
    }

    module "cache" {                   # The release "cache": one Redis server.
      source  = "norca/redis"          # A module of the global registry, by a version constraint.
      version = "~> 0.4"

      values = {                       # Variables of the module.
        datacenters = ["dc1", "dc2"]
        node_pool   = "apps"           # The clients are in the pool "apps" (client_defaults); jobs
                                       # without node_pool only run in the pool "default".
        memory      = 256
      }
    }

    # NATS cluster (JetStream) for the applications.
    module "nats" {
      source  = "norca/nats"
      version = "~> 2.0"

      values = {
        datacenters       = ["dc1", "dc2"]
        node_pool         = "apps"
        count             = 1          # One server per client node (distinct_hosts): use 3 for HA
                                       # on 3 or more Linux clients with Docker.
        jetstream_enabled = true
        auth_mode         = "userpass" # Users in accounts, passwords from the secrets above.
        users = [
          {
            name            = "app"
            publish_allow   = ["app.>", "$JS.API.>"]
            subscribe_allow = ["app.>", "_INBOX.>"]
          },
          {
            name    = "ops"
            account = "SYS"            # nats server report, raft peer-remove.
          },
        ]
        # tls_enabled = true           # TLS: put tls_ca/tls_cert/tls_key into the Variable
                                       # nomad/jobs/nats (a secrets entry of type variable).
      }
    }
  }
}

# Defaults for every node that runs a client; the node's own settings win.
client_defaults {
  node_pool = "apps"
  meta = {
    environment = "production"
  }
  reserved {
    cpu            = 200
    memory         = 512
    reserved_ports = "22"
  }
  drain_on_shutdown {
    deadline = "30m"
  }
  # raw_exec_allowed_devices = ["/dev/fuse"]   # Devices raw_exec tasks may use beyond the default ones.

  # What the jobs may ask of the drivers. Each gives a job power over the node:
  # better in the client_settings of the nodes of a pool of their own.
  # driver_options {
  #   docker {
  #     allow_privileged = false               # true: power over the whole node.
  #     allow_devices    = ["/dev/ttyUSB0"]    # Devices, or directories with devices.
  #     allow_caps       = ["net_raw"]         # In place of the default list; [] for none.
  #     allow_runtimes   = ["runc"]            # Runtimes a job may name; the default is ["runc", "nvidia"].
  #
  #     allow_seccomp_profiles = ["/etc/norca/seccomp/web.json"]   # Files on the node that a job may name.
  #     allow_credential_specs = ["file://web.json"]   # Windows: domain accounts that a job may use.
  #     allow_log_drivers      = ["json-file", "local"]            # Without it a job may choose every one.
  #     verify_image_access    = true          # Ask the registry at each start whether the task may have the image.
  #     auth {
  #       config_file = "keys/docker.json.enc"   # Credentials for registries (config.json of Docker).
  #     }
  #     volumes {
  #       enabled = true                       # Mounts of any path of the node.
  #     }
  #   }
  #   exec {                                   # java has the same keys.
  #     allow_caps          = ["net_bind_service"]
  #     allow_host_pid_mode = false            # true: the processes of the node.
  #     allow_host_ipc_mode = false            # true: the shared memory of the node.
  #   }
  #   qemu {
  #     image_paths    = ["/srv/images"]
  #     args_allowlist = ["-smp"]              # Without it a job may give every option.
  #   }
  #   exec2 {
  #     allow_root = false                     # true: tasks with the user root.
  #   }
  # }
}

node_pools {
  name        = "apps"
  description = "Linux application nodes"
  meta        = { owner = "platform" }
}
node_pools {
  name        = "windows"
  description = "Windows nodes for native .exe workloads"
}

# Namespaces created after the cluster is up, before the secrets and the
# Rigger stack. norca-system, the namespace of the operator modules, is always
# created; this adds more. A namespace is never deleted.
namespaces {
  name        = "apps"
  description = "Applications of the teams"
  meta        = { owner = "platform" }
}

inventory {
  masters {
    host            = "203.0.113.10"
    hostname        = "norca-server-01"
    cluster_address = "10.8.0.10"      # Address the other nodes use (VPN); or: cluster_interface = "wg0"
                                       # (you name the card), cluster_network = "10.8.0.0/16" (the provider does).

    storage_devices {                  # The disks of this node for storage (ls -l /dev/disk/by-id/).
      norca-data = "/dev/disk/by-id/nvme-Example_SSD_1TB_S4EV0001"
    }

    connection {
      mode         = "ssh"
      ssh_user     = "devops"
      ssh_key_path = "~/.ssh/norca_deployer"
      become       = true              # sudo for a non-root user.
    }

    server_settings {
      bootstrap_expect = 3
      raft_multiplier  = 1
      log_level        = "INFO"
      # worker_shutdown_timeout = "30s" # Wait for the scheduling workers on shutdown; 0 = no wait.
      # role           = "voter"         # voter (default), standby or observer.
    }
  }

  masters {
    host            = "203.0.113.11"
    hostname        = "norca-server-02"
    cluster_address = "10.8.0.11"

    storage_devices {
      norca-data = "/dev/disk/by-id/nvme-Example_SSD_1TB_S4EV0002"
    }

    connection {
      mode         = "ssh"
      ssh_user     = "devops"
      ssh_key_path = "~/.ssh/norca_deployer"
      become       = true
    }

    server_settings {
      bootstrap_expect = 3
    }
  }

  masters {
    host            = "203.0.113.12"
    hostname        = "norca-server-03"
    cluster_address = "10.8.0.12"
    arch            = "arm64"          # Each node gets the binary of its architecture.

    storage_devices {
      norca-data = "/dev/disk/by-id/nvme-Example_SSD_1TB_S4EV0003"
    }

    connection {
      mode         = "ssh"
      ssh_user     = "devops"
      ssh_key_path = "~/.ssh/norca_deployer"
      become       = true
    }

    server_settings {
      bootstrap_expect = 3
    }
  }

  clients {
    host            = "203.0.113.20"
    hostname        = "norca-worker-01"
    cluster_address = "10.8.0.20"

    connection {
      mode              = "ssh"
      ssh_user          = "devops"
      ssh_key_path      = "~/.ssh/norca_deployer"
      become            = true
      host_key_checking = "strict"     # The host key must already be known.
      known_hosts_file  = "~/.ssh/known_hosts"
    }

    client_settings {
      network_interface       = "wg0"
      drivers                 = ["docker", "exec"]
      gc_disk_usage_threshold = 85
      node_class              = "general"
      meta = {
        rack    = "r1"
        storage = "ssd"
      }

      host_networks {
        name           = "public"
        interface      = "eth0"
        reserved_ports = "22"
      }

      native_app_volumes {
        enable_defaults = true         # native-apps-bin/work/config/data under apps_dir.
      }

      custom_host_volumes {
        name      = "shared-data"
        path      = "/srv/shared"
        read_only = false
        owner     = "1000:1000"
        mode      = "0750"
      }
    }
  }

  clients {
    host            = "203.0.113.21"
    hostname        = "norca-worker-02"
    cluster_address = "10.8.0.21"
    datacenter      = "dc2"            # Another datacenter of the region.

    connection {
      mode         = "ssh"
      ssh_user     = "devops"
      ssh_key_path = "~/.ssh/norca_deployer"
      become       = true
    }

    client_settings {
      network_interface = "wg0"
      drivers           = ["docker", "exec"]
      node_class        = "general"
      meta = {
        rack    = "r2"
        storage = "hdd"
      }
    }

    path_overrides {                   # Paths for this node only.
      data_dir = "/data/norca"
    }
  }

  clients {
    host            = "203.0.113.30"
    hostname        = "norca-win-01"
    platform        = "windows"        # PowerShell, for scripts too; host packages are skipped.
    cluster_address = "10.8.0.30"

    connection {
      mode         = "ssh"
      ssh_user     = "Administrator"   # No become on Windows.
      ssh_key_path = "~/.ssh/norca_deployer"
    }

    client_settings {
      drivers         = ["raw_exec"]
      enable_raw_exec = true
      node_pool       = "windows"
      node_class      = "windows"

      native_app_volumes {
        enable_defaults = true
      }

      # extra {                        # Settings the deployer does not model, inside the client block.
      #   max_kill_timeout = "60s"
      # }
    }
  }
}

# Multi-region: every region is its own cluster, with a plan of its own
# (its own directory: its own CA, gossip key and tokens). See the
# multi-region documentation.
