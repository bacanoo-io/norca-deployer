# Configuration Reference

This page is the reference for the keys of the plan, which is the file that describes a cluster. A plan describes one region. It is a YAML (`.yaml`, `.yml`), HCL (`.hcl`) or JSON (`.json`) file, and all three formats use the same keys. The deployer resolves relative paths in the plan (keys, `.deb` files, scripts, CA files, token files) against the directory of the plan.

Complete examples: [single-node.yaml](../examples/nodes/single-node.yaml), [cluster.yaml](../examples/nodes/cluster.yaml) and their [HCL versions](../examples).

## YAML and HCL

| YAML | HCL |
| --- | --- |
| `metadata:` with nested keys | `metadata { ... }` block |
| `masters:` list of objects | one `masters { ... }` block for each entry |
| `drivers: [docker, exec]` | `drivers = ["docker", "exec"]` |
| `env: {A: "1"}` | `env { A = "1" }` |
| `inline: \|` block text | `inline = <<EOT ... EOT` heredoc |
| `extra: \|` text of a content key | `extra { ... }` block, or `extra = <<EOT ... EOT` |

These are errors:

- an unknown key
- a block that is repeated where only one is allowed
- an attribute that is given twice in one block (`tls_enabled = true`, then `tls_enabled = false`)

A YAML plan is one document. A second document (after `---`) is an error.

## Content and reference keys

The value of some keys is a text in a language of its own: the `stack.hcl` of a Rigger stack, a part of the configuration of the agent, or the rules of an ACL policy. Such a key has the plain name. A key that names a file or a directory ends in `_file` or `_dir`.

| Content | Reference | Text |
| --- | --- | --- |
| `rigger.stack` | `rigger.stack_dir` | A `stack.hcl`. The directory has the `stack.hcl`, own modules and the lock file |
| `security.acl.policies[].rules` | `security.acl.policies[].rules_file` | An ACL policy |
| `server_settings.extra`, `client_settings.extra`, `client_defaults.extra`, `node_scaling.client.extra` | | HCL inside the server or client block of `norca.hcl` |

The scripts keep `inline` and `path`, as in Terraform and Packer.

In YAML and JSON the content is a string (`stack: |`). In an HCL plan it is a string, usually a heredoc, or it is a block with the name of the key. The body of this block is the text:

```hcl
server_settings {
  extra {
    heartbeat_grace = "60s"   # the clients' RPC timeout is about 30s
  }
}
```

The deployer takes the body of the block as it is written, with one level of indentation less. Comments, heredocs, `${...}`, `$${...}` and `%{...}` stay unchanged.

These are errors, which name the plan file and the line:

- a key that is given as a block and as `key = ...`
- a block that is given twice
- a block with labels
- an empty block

For such a block, the whole plan must have HCL2 syntax. HCL v1 accepts a few things that HCL2 does not, such as a shell `${VAR:-default}` in a script that is written in the plan. A plan like that still loads, but the deployer refuses its blocks of text, and the error names the place at which HCL2 stops. In such a plan, write the text as a heredoc string.

## Top level

| Key | Default | Description |
| --- | --- | --- |
| `version` | `norca.io/v1alpha1` | Version of the plan format |
| `kind` | `DeploymentPlan` | Kind of the document |
| `metadata` | | Name of the cluster, region and datacenter |
| `variables` | | Values of your own, which the plan uses as `"${var.name}"` |
| `release` | | The Norca binary to install |
| `cni` | | The CNI plugins |
| `upgrade` | | The rolling restarts |
| `paths` | | The directories for each platform |
| `tuning` | | Kernel, firewall and limits of the service |
| `network` | | Addresses and ports |
| `security` | | TLS, gossip encryption, PKI and ACLs |
| `backup` | | The built-in backups of the servers |
| `autopilot` | | The target number of voters, and the failover times of the standby servers |
| `metrics_store` | | Retentions and disk caps of the metrics history of the servers |
| `bus` | | The system bus of the servers |
| `rebalancer` | | The rebalancer of the leader, which drains the nodes of fragmented pools |
| `mtls` | | The certificate authority of native mTLS on the servers: its trust domain and the lifetimes of its certificates |
| `keyring` | | The seal of the keyring of the servers |
| `admission` | | Admission webhooks, which the servers call before they accept a job or a Variable |
| `autoscaler` | | The built-in autoscaler of the servers and its node scaling |
| `native_service_discovery` | | The default overflow fraction of topology-aware routing on the servers |
| `consul` | | The connection of the agents to the Consul agent of their node, which the deployer does not install. Without this section, the agents do not use Consul |
| `host_packages` | | Packages of the Linux nodes, with one block for each package manager (`apt`, `dnf`, `apk`) |
| `libvirt` | | libvirt, QEMU and KVM on the VM hosts, and live migration between them over TLS |
| `vm` | | The VM driver of Norca on VM hosts, its pools for disks and the cache of images |
| `storage` | | File systems that the deployer makes on empty disks of the Linux nodes and mounts |
| `hosts` | | Names in `/etc/hosts` of the Linux nodes: the servers, and other machines of your own |
| `programs` | | Programs that are one file, which the deployer places on the nodes. It downloads them or takes local files |
| `scripts` | | Scripts that the deployer runs on the nodes (bash or sh on Linux, PowerShell on Windows) |
| `client_defaults` | | Client keys that the deployer merges into every node that runs a client |
| `node_pools` | | Descriptions of node pools |
| `namespaces` | | Namespaces that `apply` creates after the cluster is up. It always creates `norca-system` |
| `node_scaling` | | The bootstrap and the network ranges for the node scaling operator |
| `secrets` | | Secrets and Variables that `apply` writes after the cluster is up |
| `rigger` | | A Rigger stack that is applied after the cluster is up. `rigger.gitops` has GitOps bindings |
| `gitops` | | GitOps bindings, the same as `rigger.gitops` |
| `workbook` | | A workbook of `norca-deployer workbook`, which is applied as the last stage, after the `rigger` section |
| `inventory` | | The servers and the clients |

## metadata

| Key | Default | Description |
| --- | --- | --- |
| `name` | `norca-cluster` | Name of the cluster. It is also the CN of a CA that the deployer generates |
| `region` | `global` | Region of every node in the plan. The name can have letters, digits, `_`, `.` and `-`, and it begins with a letter or a digit. With `security.region_links`, it can have only letters, digits and `-`, the `-` cannot be first or last, and the name has at most 63 characters |
| `datacenter` | `dc1` | Default datacenter of the nodes. `inventory.*.datacenter` overrides it. The name can have letters, digits, `_`, `.` and `-`, and it begins with a letter or a digit |

## variables

A plan often needs one value in many places, such as the network of the nodes. Write the value once in `variables`, and use it as `"${var.name}"`:

```hcl
variables {
  cluster_net = "10.8.0.0/24"
  offices     = ["192.0.2.0/24", "198.51.100.0/24"]
  zone        = "eu1"
  api_port    = 4646
}

network {
  ports {
    http = "${var.api_port}"
  }
}

tuning {
  apply_firewall_rules = true
  firewall {
    cluster_cidrs = ["${var.cluster_net}"]
    api_cidrs     = "${var.offices}"
  }
}

inventory {
  masters {
    hostname = "${var.zone}-server-1"
    host     = "10.8.0.11"
  }
}
```

The same in YAML:

```yaml
variables:
  cluster_net: 10.8.0.0/24
  offices: [192.0.2.0/24, 198.51.100.0/24]
  zone: eu1
  api_port: 4646

network:
  ports: {http: "${var.api_port}"}

tuning:
  apply_firewall_rules: true
  firewall:
    cluster_cidrs: ["${var.cluster_net}"]
    api_cidrs: "${var.offices}"

inventory:
  masters:
    - hostname: "${var.zone}-server-1"
      host: 10.8.0.11
```

In JSON the block is `"variables": {"cluster_net": "10.8.0.0/24"}`, and the reference is `"${var.cluster_net}"` too.

- A variable is a text, a number, `true`, `false`, or a list of these. Its name has letters, digits, `_` and `-`, and begins with a letter or `_`.
- The quotes belong to the reference in every format, also for a number.
- A text that is only a reference takes the value with its type. So it can stand for a number, or for a whole list. A list cannot be an item of another list.
- In a longer text, such as `"${var.zone}-server-1"`, the value must be a text or a number. A number stays as it is written, so `0755` gives `0755`.
- A variable holds a plain value. It cannot use another variable. There are no expressions and no functions, and no value comes from the environment or from the command line.
- `$${var.name}` gives the text `${var.name}`. Every other `${...}` stays as it is, for example `${region}`, or `${HOME}` in a script.

If the plan does not have the variable that a reference names, this is an error, which lists the names that the plan has. A value that does not fit the key is an error too. `norca-deployer validate` warns about a variable that nothing uses.

The deployer replaces the variables in the whole plan, whichever node [`--limit`](how-apply-works.md#change-only-some-nodes) selects. So a wrong reference at a node that you did not select is an error too, and a value of `--limit` can be a name that comes from a variable.

In all places together, the variables can bring at most 300,000 items of lists and 16 MiB of text into a plan and the files of its inventory. This is enough for a list of 29 items at each node of a region with 10,000 nodes, because the list in `variables` counts too. A plan above that does not load.

### Where references work

References work in the values of the plan and in the files of its [inventory directory](inventory.md#variables), which use the variables of the plan. They do not work in these places:

| Place | What to do there |
| --- | --- |
| The [content keys](#content-and-reference-keys) `rigger.stack`, `extra` and `rules` | `${var.name}` stays as it is, because the text is in a language of its own. In a stack, for example, `var.` is a word of Rigger. For a stack, use `stack_dir` with `rigger.vars`. In `extra` and `rules`, write the value itself |
| The files that the plan names: scripts, policies, stacks and values files | Give a value to a script with `env`, and to the stack of `stack_dir` with `rigger.vars` |
| The names of keys, and the labels of HCL blocks such as `binding "web"` | Write the name itself. In place of the label, a block can have the key `name`, which takes a reference |

```hcl
rigger {
  stack_dir = "stack"
  vars {
    cluster_net = "${var.cluster_net}"
  }
}

scripts {
  name  = "prepare"
  phase = "pre_install"
  path  = "scripts/prepare.sh"
  env {
    CLUSTER_NET = "${var.cluster_net}"
  }
}
```

A script in the plan (`scripts[].inline`) is an ordinary value, so `${var.name}` is replaced there. A variable of the shell, such as `${name}`, stays.

### Secrets in variables

A variable can hold an `!enc:` value, which needs quotes in YAML. The value stays encrypted until the deployer reads the key with the reference.

Use such a variable only alone, as `"${var.name}"`. In a longer text it is an error, because the deployer reads `!enc:` only at the beginning of a value. The error is the same for `!file:`, `!generate:`, `!nkey-seed:`, `!nkey-public:` and `!env:`. If the `@path` of a secret item is not alone, it names no file either. But there is no error then, because `@` is also an ordinary character.

Some texts have to keep the encrypted value, for example a script that writes a file for a program with a key of its own. Write the encrypted value itself into such a text, and not a reference. To give an encrypted value to a script, use `env`.

If a variable holds a secret without encryption, the outputs of the deployer hide it where the key that uses it is a secret.

### What an error shows

An error about the syntax of a plan, about a key or about a variable names the place and the reason, and shows no value. If you forget a colon or a line, a value can get into another text. So an error does not show these texts:

- a name with characters other than letters, digits, `_`, `-`, `.` and `/`, also where the name is a value, such as the `phase` of a script
- a name in braces without a value in YAML, such as `abc` in `{user: root, abc}`
- a URL that can have a login in it

If a rule refuses another ordinary value, such as a CIDR with a mistake, the error shows this value.

## release

| Key | Default | Description |
| --- | --- | --- |
| `version` | `v0.1.0` | Tag of the release. For `official` and `custom-url`, write it with its `v` (`v1.2.3`) |
| `source` | `official` | Where the Norca binary comes from. `official`: the release archive on GitHub, which the deployer checks against `SHA256SUMS` (Alpine nodes get the `_musl` archive). `custom-url`: the same files in the same layout under `download_base_url`. `local-path`: a binary or an archive from the machine of the operator. `host-package`: a package that `host_packages` installs (apt, dnf or apk) |
| `download_base_url` | GitHub releases of Norca (`official`) | Base URL of the downloads for `official` and `custom-url`. It is required for `custom-url`. A download, and the binary in it, can have at most 1 GiB |
| `local_binary_path` | | File for `local-path`: a binary, or a `.tar.gz` or `.zip` archive. The deployer replaces `{os}` and `{arch}`. It replaces `{musl}` with `_musl` for an Alpine node and with nothing for the others (`norca_{os}_{arch}{musl}`) |
| `checksum_sha256` | | Optional digest that the binary or the archive must match. It is the digest of one file, so it is valid only while the plan needs one file. This is the archive of one platform, or with `local-path` one local file that several platforms share (a static build for glibc and Alpine nodes). A second file is an error that names `checksums_sha256`. The plan can need one for nodes of another architecture, for Alpine nodes next to others, or for an install script with a glibc and an Alpine family. You cannot set this key together with `checksums_sha256` |
| `checksums_sha256` | | Optional digest for each platform. The key of an entry is the platform part of the archive names: `linux_amd64`, `linux_arm64`, `linux_amd64_musl` (the Alpine build), `windows_amd64` and so on. If a platform has no entry, the deployer checks it as if there were no digest at all: against the `SHA256SUMS` of the release, and with `local-path` not at all |
| `package` | `norca` | Name of the package for `host-package`. The package must be installed on every node |

## cni

| Key | Default | Description |
| --- | --- | --- |
| `install` | `true` | Install the CNI reference plugins on the Linux nodes that run a client |
| `version` | `v1.9.1` | Release of the plugins, with its `v` |
| `source` | `official` | Where the plugins come from: `official`, `custom-url` or `local-path` |
| `download_base_url` | GitHub releases of containernetworking/plugins (`official`) | Base URL of the downloads for `official` and `custom-url`. It is required for `custom-url`. A download can have at most 1 GiB |
| `local_archive_path` | | Archive for `local-path`. The deployer replaces `{arch}` |
| `checksum_sha256` | | Optional digest of the archive. Like `release.checksum_sha256`, it is valid only while the plan needs the archive of one architecture |
| `checksums_sha256` | | Optional digest for each architecture: `linux_amd64`, `linux_arm64` and so on. There is no `_musl`, because the plugins work with every C library. The deployer checks an architecture without an entry against the `.sha256` file next to the archive. You cannot set this key together with `checksum_sha256` |

## upgrade

| Key | Default | Description |
| --- | --- | --- |
| `max_parallel_clients` | `1` | How many clients restart at the same time |
| `health_timeout` | `180` | How many seconds a restarted agent has to become healthy. A server with another address has at least 300 seconds |

## paths

`paths.linux` and `paths.windows` take the keys `bin_dir`, `config_dir`, `data_dir`, `log_dir`, `tls_dir`, `cni_bin_dir`, `cni_config_dir`, `apps_dir` and `programs_dir`. [Networking and tuning](networking-and-tuning.md#paths-and-volumes) lists the defaults. A node can override them with `path_overrides`.

## tuning

| Key | Default | Description |
| --- | --- | --- |
| `apply_sysctl` | `false` | Set up the kernel modules and the sysctl parameters (Linux nodes) |
| `apply_firewall_rules` | `false` | Open the ports of the agent on the Linux nodes. The deployer does not manage the firewall of Windows nodes |
| `open_ephemeral_ports` | `false` | Also open the ports of the allocations on the nodes that run a client. This is the range of `network.dynamic_ports`, by default 20000-32000 |
| `firewall.cluster_cidrs` | any | Sources that can reach RPC, Serf and the system bus (the network of the nodes). It is also the default for the `cidrs` of `firewall.extra_ports[]` |
| `firewall.api_cidrs` | any | Sources that can reach the HTTP API and the UI |
| `firewall.leafnode_cidrs` | `api_cidrs` | Sources of the leaf nodes of the system bus. The key is for a plan with `bus.leafnodes` |
| `firewall.ephemeral_cidrs` | `cluster_cidrs` | Sources that can reach the allocation ports |
| `firewall.default_deny` | `false` | Deny other incoming traffic. The nftables table of the deployer does this, or ufw, which the deployer then turns on. SSH stays open |
| `firewall.migrate_cidrs` | the clients of the datacenter | Sources that can reach the direct migration port (`network.ports.alloc_migrate`) of the clients, for each datacenter. The key of an entry must be a datacenter of the plan, and the sources of the entry are for the clients of this datacenter |
| `firewall.extra_ports[]` | | Static ports of workloads that the firewall opens. An entry has the keys `port`, `proto`, `cidrs` and `roles` |
| `setup_logrotate` | `false` | Write the log of the agent into a file in `log_dir`, with rotation |
| `windows_long_paths` | `false` | Set `LongPathsEnabled` and the execution policy on Windows nodes |
| `file_descriptor_limit` | `65536` | `LimitNOFILE` of the systemd unit |
| `cni_mtu_mode` | `auto` | Reserved. The deployer does not apply it yet |

The sources limit who can connect only where the firewall of the node denies other incoming traffic. This is so with `firewall.default_deny`, with a running firewalld, and with an active ufw that denies incoming traffic. On other nodes, the rules of the deployer limit nothing. On a node with nftables or iptables, `apply` warns about that. [Networking and tuning](networking-and-tuning.md#firewall) describes the firewall rules.

## network

| Key | Default | Description |
| --- | --- | --- |
| `bind_address` | | Listen address of the agent: an IP address or a go-sockaddr template (`{{ GetPrivateIP }}`). If it is empty, the agent listens on the address of its node in the cluster. HTTP also listens on `127.0.0.1`, unless the address is a wildcard or `127.0.0.1`. With a wildcard and a network card or a range in the plan, Serf listens only at the address that is found there |
| `dynamic_ports.min` / `dynamic_ports.max` | 20000 / 32000 | Port range of the allocations. With `tuning.open_ephemeral_ports`, the firewall opens the same range. The range must not have a port of the agent (`network.ports`) in it |
| `ports.http` / `ports.rpc` / `ports.serf` | `4646` / `4647` / `4648` | Ports of the agent for HTTP, RPC and Serf |
| `ports.bus` / `ports.bus_cluster` | `4649` / `4650` | Ports of the system bus of the servers, which is a NATS server that is embedded in Norca. The first port is for the consumers, the second one for the routes between the servers |
| `ports.bus_leafnode` | `4652` | Port of the leaf nodes of the system bus. If `bus.leafnodes` is on, the deployer writes the port and opens it |
| `ports.alloc_migrate` | `4651` | Port of the direct migration of allocation data between the clients of a datacenter (`client.alloc_migrate.port`). If the port is not 4651, the deployer writes it. It opens the port only between the clients of one datacenter, see [Networking and tuning](networking-and-tuning.md#firewall) |
| `cluster_network` | | IPv4 range of the network of the cluster, for example `10.8.0.0/16`. The address of each node is the one in this range, whatever its network card is called. The key is for the nodes without `cluster_address`, `cluster_interface` and a `cluster_network` of their own, and for the machines of the node scaling operator. The deployer refuses it beside the keys below that name a card. See [The address of a node](networking-and-tuning.md#the-address-of-a-node) |
| `interface_prefix` | | Beginning of the name of a network card. The address of each node in the cluster is on the first card whose name starts with this text. The key is for the nodes without `cluster_address`, `cluster_interface` and `cluster_network`, see [The address of a node](networking-and-tuning.md#the-address-of-a-node) |
| `interface_suffix` | | End of the name of a network card. The address of each node in the cluster is on the first card whose name ends with this text. The key is for the same nodes as `interface_prefix`. If both are set, only the prefix counts |
| `vpn.enabled` | `false` | Use the names in the `vpn` keys below in the same way as `interface_prefix` and `interface_suffix`. If one of these two is set, it counts instead |
| `vpn.interface_name` | | Exact name of the network card, for example `wg0`. It counts only without `vpn.interface_prefix` and `vpn.interface_suffix` |
| `vpn.interface_prefix` / `vpn.interface_suffix` | | Beginning or end of the name of the network card. If both are set, only the beginning counts |
| `advertise_mode`, `vpn.cidr_filter`, `vpn.fallback_to_default` | | Reserved. The deployer does not apply them yet |

## security

| Key | Default | Description |
| --- | --- | --- |
| `tls_enabled` | `false` | Use TLS for HTTP and RPC. RPC uses mutual TLS. The HTTP API asks for a client certificate only with `verify_https_client` |
| `verify_server_hostname` | `true` | Check the role names in the RPC certificates (`server.<region>.norca`, `client.<region>.norca`). With `false`, any certificate of the cluster CA is accepted as the certificate of a server |
| `verify_https_client` | `false` | Require client certificates on the HTTP API. The deployer then issues `certs/cli.pem` |
| `gossip_encryption_key` | | Key of the gossip encryption: `AUTO_GENERATE`, a base64 key (16, 24 or 32 bytes), an `!enc:` secret, or empty |
| `pki.ca_cert_path`, `pki.ca_key_path` | | Paths of the certificate and the key of an existing CA, which the deployer then uses. Set both or neither. To change the CA of a running cluster, see [A CA of your own](ca-rotation.md#a-ca-of-your-own) |
| `pki.generate_worker_pool_cert` | `false` | Issue `certs/client-pool.pem` |
| `pki.server_additional_dns_sans` | | Extra DNS names in the certificates of the servers |
| `pki.server_additional_ip_sans` | | Extra IP addresses in the certificates of the servers |
| `pki.spiffe.enabled` | `false` | Put SPIFFE IDs (URI SANs) into all certificates |
| `pki.spiffe.trust_domain` | `<metadata.name>.norca` | SPIFFE trust domain of the certificates: lower case letters, digits, `.`, `-` and `_`. The default has the name of the cluster in lower case |
| `pki.distrusted_ca_files` | | PEM files of CA certificates that the servers do not trust anymore, such as a node CA whose key was lost. See [security](security.md#shutting-out-a-node-ca) |
| `pki.ca_copies[]` | | Machines that are no nodes of the plan and have a copy of the cluster CA. `pki send-ca` gives them the CA, and `apply` never changes them. See [Machines outside the plan](ca-rotation.md#machines-outside-the-plan) |
| `pki.ca_copies[].name` | | Name of the machine, once in the list. In HCL it is the label of the block: `ca_copies "monitoring" { ... }` |
| `pki.ca_copies[].address` | | Its address. The address of a node of the plan is an error |
| `pki.ca_copies[].path` | | The CA file on the machine, with its whole path. A client needs it only when the deployer cannot find the files of its agent |
| `pki.ca_copies[].restart` | | A service that restarts after the file changed, if it runs. It does not go with `client`, and `norca` needs `client: true` instead |
| `pki.ca_copies[].client` | `false` | The machine is a client of the cluster that somebody joined by hand. It also gets a certificate, and its agent restarts |
| `pki.ca_copies[].cli` | `false` | The machine also gets `certs/cli.pem` and its key, into the directory of the CA file. The key opens the HTTP API as an operator. Only with `verify_https_client` (see [The certificate of the operator](ca-rotation.md#the-certificate-of-the-operator)) |
| `pki.ca_copies[].cert_path`, `key_path` | | The certificate and the key of such a client, together with `path`. They must be the files that its agent uses |
| `pki.ca_copies[].platform` | `linux` | `linux` or `windows` |
| `pki.ca_copies[].connection` | | As for a node. What is missing comes from the connection that the nodes have in common, without their passwords |
| `acl.enabled` | `false` | Turn the ACLs on |
| `acl.auto_bootstrap` | `false` | Bootstrap the ACLs once and store the token |
| `acl.management_token_output` | `.norca-deployer/management-token-<region>` | File of the management token. The region in the default is `metadata.region` |
| `acl.policies[]` | | ACL policies. An entry has the keys `name`, `description`, `rules` (the policy itself, a block in HCL) or `rules_file`, and `job` (`namespace`, `job_id`, `group`, `task`). See [ACL policies](secrets-and-policies.md#acl-policies). `validate` warns about each ACL policy, because it belongs in `shared/acl/policies/<name>.acl.hcl` of a [workbook](workbook.md#next-to-a-node-plan) |
| `auto_generate_certificates` | | Reserved. If TLS is on, the deployer always generates the certificates |
| `region_links.ca` | | The link CA of region links. With `AUTO_GENERATE`, `apply` creates the link root once in `ca_dir`. With `"<certificate>,<key>"`, you name the files of an existing link root. These paths are relative to the plan, and the key can be encrypted with the master key |
| `region_links.ca_dir` | | With `AUTO_GENERATE`: the directory of the link root, relative to the plan. It has `link-root.pem` and `link-root.key`, and during a rotation also `link-root-next.pem`, `link-root-next.key` and `link-rotation.json`. The plans of every region name the same directory |
| `region_links.rotate_root_percent_left` | a third | With `AUTO_GENERATE`: the limit at which `apply`, `gitops run` or `gitops daemon` prepares the next root. It is the percent of the lifetime of the link root that is left (1 to 99). See [Rotating the link root](multi-region.md#rotating-the-link-root) |
| `region_links.activation_delay` | `720h` | With `AUTO_GENERATE`: how long after its preparation the next link root becomes the root, as a Go duration. Every region must be applied, or run its daemon, within this time |
| `region_links.previous_root_grace` | `1h` | With `AUTO_GENERATE`: how much longer than 24 hours the previous root stays in the link bundles after the switch, as a Go duration. The 24 hours are the longest time that a link certificate lasts |

See [Security](security.md), and for `region_links` also [Region links](multi-region.md#region-links).

## autopilot

This section sets the standby part of the autopilot configuration of the region. The deployer writes it to two places:

- The `autopilot` block of `norca.hcl` on the servers. A new cluster bootstraps with it.
- The autopilot configuration of the running cluster, after the cluster is up. The deployer writes the keys that differ, and the other fields keep their values. A key that you remove from the plan also keeps its last value in the cluster. To stop the promotion of standbys, run `norca operator autopilot set-config -target-voters=0`.

See [Server roles](server-roles.md).

| Key | Default | Description |
| --- | --- | --- |
| `target_voters` | | The number of voters that autopilot keeps: `1`, `3`, `5` or `7`. To keep it, autopilot promotes a standby. The number cannot be more than the number of masters with the role `voter` or `standby`. If the cluster has no target, a standby is never promoted |
| `standby_failover_after` | `1m` (Norca) | How long a voter is unhealthy before a standby takes its vote |
| `standby_cooldown` | `5m` (Norca) | The shortest time between two changes of the vote of a standby |

A plan whose `workbook` has an autopilot file (`operator/<name>.autopilot.hcl`) cannot have this section, because the configuration has one owner.

## backup

This section sets the built-in snapshots of the state of the servers. The deployer writes it into the server block of `norca.hcl`.

| Key | Description |
| --- | --- |
| `enabled` | Turn the backups on |
| `schedule` | The times of the backups, as a cron expression in UTC. The deployer checks it as Norca parses it. Without this key and `interval`, Norca takes a backup every hour |
| `interval` | The time between two backups, such as `30m`, in place of `schedule` |
| `jitter` | The most by which the times of a region move. Regions with one store then do not write to it at the same time |
| `timeout`, `retry_interval` | The longest time of one backup, and the wait after a backup that failed |
| `part_size`, `upload_concurrency` | The size of a part of an upload, such as `16MiB`, and how many parts go at the same time |
| `include_keyring` | `false` leaves the keys of the cluster out of the backups |
| `verify_checksum` | `true` loads each object again after its upload and compares it |
| `browse_cache_ttl`, `approval_ttl` | How long a server keeps a backup in memory that somebody looks into, and how long a full restore waits for its approval |
| `prefer_observer` | The leader asks an observer server (`server_settings.role: observer`) to take the backups. If no observer can, the leader takes them. A `directory` destination must then be shared storage on every server |
| `destination` | Where the servers write the backups. See [Several destinations](#several-destinations) for more than one |
| `destination.name` | Name of the destination. It is required. With a login or a `ca_file` it has only letters, digits, `_`, `.` and `-` |
| `destination.type` | Kind of the destination: `s3` (default) or `directory` |
| `destination.endpoint` | The address of the store: `<host>[:<port>]`, which has https, or a URL with `https://` or `http://`. Without it, the store is Amazon S3. It has no path, and not the bucket |
| `destination.bucket`, `prefix`, `force_path_style` | `bucket` is required for `s3`, and nobody makes it: it must be there |
| `destination.region` | The region of the bucket |
| `destination.ca_file` | Local PEM file (relative to the plan) with the CAs of the `endpoint`. `apply` uploads it to the servers. The servers then trust only these CAs for this destination. Without it, they trust the CAs of their system |
| `destination.auth` | The login of the store. See [The login of a destination](#the-login-of-a-destination) |
| `destination.sse`, `kms_key` | The encryption that the store does itself: `AES256`, or `aws:kms` with the key `kms_key` |
| `destination.prune` | `false` keeps the retention from deleting backups in this destination |
| `destination.encryption.recipients` | The recipients for this destination, in place of `encryption.recipients` |
| `destination.path` | Absolute path of a directory on the servers, for `directory`: `/mnt/backup` on Linux, and `D:\backup` or `\\server\share` on Windows. If the region has more than one server, the path must be the same shared storage on every server, because the leader takes the backups and the leader can change. The deployer refuses the key for `s3` |
| `encryption.recipients` | The age recipients of the backups: public keys that begin with `age1`. At least one is required, because Norca encrypts every backup |
| `signing.key_file` | Local PEM file (relative to the plan) of the private key that signs every backup. The file can be encrypted with the master key (`!enc:`). See [Signed backups](#signed-backups) |
| `signing.trusted_keys` | Local PEM files (relative to the plan) with public keys. If the servers have no record of a backup, they restore it only when one of these keys signed it |
| `retention.keep_hourly`, `keep_daily`, `keep_weekly`, `keep_monthly` | How many snapshots to keep: hourly, daily, weekly and monthly ones |
| `retention.min_keep`, `keep_failed` | How many of the newest backups are never deleted, and how many records of failed backups stay |

The deployer writes a key only if the plan has it. For the others, the servers use the [defaults of Norca](https://bacanoo-io.github.io/norca-doc/docs/configuration/backup/).

`validate` refuses the values with which Norca does not start or cannot take a backup. One wrong destination is enough for that: the servers then take no backup to the other destinations either.

### Several destinations

The servers write every backup to each destination. In HCL, repeat the block `destination`. In YAML, write the list `destinations`:

```hcl
backup {
  enabled  = true
  schedule = "0 */2 * * *"

  destination {
    name   = "aws"
    bucket = "norca-backups"
    region = "eu-central-1"
  }

  destination {
    name = "nas"
    type = "directory"
    path = "/mnt/backup"
  }

  encryption {
    recipients = ["age1..."]
  }
}
```

```yaml
backup:
  enabled: true
  schedule: "0 */2 * * *"
  destinations:
    - {name: aws, bucket: norca-backups, region: eu-central-1}
    - {name: nas, type: directory, path: /mnt/backup}
  encryption: {recipients: [age1...]}
```

### The login of a destination

The block `auth` of an S3 destination says where the login of the store comes from:

| `auth.type` | Keys | Where the login is |
| --- | --- | --- |
| `keys` | `access_key`, `secret_key`, optional `session_token` | In the plan. Encrypt the values with [`secret encrypt`](security.md#encrypted-values) |
| `file` | `file`, optional `profile` (`default`) | In an AWS credentials file beside the plan, which can be [encrypted](security.md#encrypted-files) as a whole |
| `node` | | On the servers: in the environment of the agent, or in the role of the machine. This is the default |

With `keys`, the login is in the plan, or in a variable of the plan:

```hcl
variables {
  backup_secret_key = "!enc:v1:aes-gcm:..."
}

backup {
  enabled  = true
  schedule = "0 */2 * * *"

  destination {
    name             = "minio"
    endpoint         = "https://s3.example.com:9000"
    bucket           = "norca-backups"
    force_path_style = true
    ca_file          = "certs/s3-ca.pem"

    auth {
      type       = "keys"
      access_key = "norca-backup"
      secret_key = "${var.backup_secret_key}"
    }
  }

  encryption {
    recipients = ["age1..."]
  }
}
```

With `file`, the login is a profile of a credentials file:

```yaml
backup:
  enabled: true
  schedule: "0 */2 * * *"
  destination:
    name: aws
    bucket: norca-backups
    region: eu-central-1
    auth: {type: file, file: keys/aws-credentials.enc, profile: norca-backup}
  encryption: {recipients: [age1...]}
```

```bash
norca-deployer secret encrypt --file aws-credentials > keys/aws-credentials.enc
```

With `node`, the servers find the login by themselves, for example in the role of an EC2 machine:

```yaml
backup:
  enabled: true
  schedule: "0 */2 * * *"
  destination:
    name: aws
    bucket: norca-backups
    region: eu-central-1
    auth: {type: node}
  encryption: {recipients: [age1...]}
```

Nobody checks a login of the type `node` before the first backup, because only the servers can find it. To know at once that it works, take a backup after the `apply`:

```bash
norca operator backup save
```

If ACLs are on, the command needs a token with the capability `write` of the `backup` policy. Its output has the state of each destination.

- `apply` reads and decrypts the login on the machine of the operator before it changes a node. If the login is missing or cannot be read, nothing is changed.
- The servers get one file for all destinations, `backup-credentials` in the TLS directory. Only root can read it, and on Windows only the Administrators and SYSTEM. `norca.hcl` names the file and never has a key. A client gets nothing, and a server that becomes a client loses the file.
- The agent reads the file when it first needs the login, and keeps what it read until it stops. So a new login restarts the servers one by one. If a destination gets another name or leaves the plan, its old login stays in the file until all servers are restarted. Then `apply` removes it. If an `apply` stops before that, the next one removes it.
- `apply` deletes `backup-credentials` and the files `backup-<name>-ca.pem` only if their first line says that the deployer wrote them, and only if `norca.hcl` does not name them, also in an [`extra`](#server_settings). Each file that it deletes is a line in its output and in that of `plan`.
- If one of these files is there and the deployer did not write it, `apply` first keeps it in the same directory as `<name>.before-deployer`, with a number behind it if this name is taken. `plan` says so before. The deployer never deletes such a copy, also not in an uninstall. If you do not need it anymore, delete it by hand, because it can have a login.
- If a server has a login for a destination now and the plan has no `auth` for it, `apply` and `plan` warn: an `apply` takes that login away, and the backups can stop. That happens when you remove `auth`, and at the first `apply` after an [import](import.md#the-login-of-the-backups) that found no login. If the servers find a login by themselves, write `auth: {type: node}` to end the warning.
- Of a profile, only `aws_access_key_id`, `aws_secret_access_key` and `aws_session_token` go to the servers. The deployer refuses a profile that gets its login in another way, such as `credential_process` or `role_arn`.
- A `session_token` expires, and the backups stop then. `validate` warns about it, and about a `secret_key` that is not encrypted.

### The rights in the bucket

The login needs these rights. The names are those of a policy of AWS, which MinIO uses too:

| Right | On | What the servers do with it |
| --- | --- | --- |
| `s3:ListBucket` | The bucket | They find what a backup that broke off left. The check of the deployer uses it too |
| `s3:ListBucketMultipartUploads` | The bucket | They find uploads that broke off |
| `s3:GetBucketLocation` | The bucket | They ask for the region of the bucket. With `region`, they do not ask |
| `s3:PutObject` | The objects below the prefix | They write the backups |
| `s3:GetObject` | The objects below the prefix | They read each backup after its upload to verify it, and they restore from it |
| `s3:AbortMultipartUpload` | The objects below the prefix | They end uploads that broke off |
| `s3:DeleteObject` | The objects below the prefix | The retention deletes old backups, and the servers delete what a failed backup left |

If the login must not delete, leave `s3:DeleteObject` out and write `prune: false`. The retention then deletes nothing in this destination, so let a rule of the store delete the old backups. With `sse: aws:kms`, the login also needs `kms:GenerateDataKey` and `kms:Decrypt` for the key.

### The check of a destination

Before `apply` changes a server, each server asks each S3 destination for the name of at most one object below the prefix. The check only reads. It never writes or deletes something in the store, because a new object can start an alarm or a replication there. The request goes through the SSH connection of the server, so it uses the network of the server. The login stays on the machine of the operator for this.

| What the check finds | What `apply` does |
| --- | --- |
| The store answers with the list, also with an empty one | It goes on |
| The store is not reached, its certificate is not trusted, the bucket does not exist, or the login is wrong | It stops, and nothing is changed. If the server has the same destination with the same login already, it only warns: a store that is down does not stop an `apply` that is about something else |
| The store refuses the request (`AccessDenied`) | It warns, because this has two causes. The login is not allowed to list the bucket and can still be good for writing, or the login is wrong: some stores do not say that. Take a backup after the `apply` with `norca operator backup save` to know it at once |
| The SSH server of the node does not open connections (`AllowTcpForwarding no`) | It warns that the store was not checked |
| The clock of the machine of the operator differs too much from that of the store | It warns that the login was not checked |
| No connection, and the service of Norca uses a proxy (`HTTPS_PROXY`) | It warns, because the check does not use the proxy |

- With `auth.type: node`, the deployer has no login. The check then only connects to the store and looks at its certificate.
- `plan` makes the same check. With `--limit`, only the selected servers ask.
- The deployer trusts the CAs of `ca_file` or else those of the server. It cannot read those of a Windows server and uses the ones of the machine of the operator there. If these do not know the CA, it warns.

For a `directory`, the check looks at the path on each server. It writes nothing there. A path that is missing is no fault, because Norca makes it with the first backup: `apply` says nothing, and `plan` has one line that begins with `Note:`. In these cases, `apply` and `plan` warn and go on:

- `/etc/fstab` has a mount for the path or for a directory above it, and it is not mounted now. The backups would go to the disk below it.
- The agent cannot write in the path. If the path is missing, this is about the nearest directory above it that is there.
- The path, or a part of it, is no directory.
- The server does not answer the question about the path within 10 seconds, for example because a file server is down.
- On a Windows server, the drive is not there, or the login of the deployer does not reach the share. The agent uses the account of the machine for a share, so the check cannot tell if the agent can write there.

If the path is on a file system of the [`storage`](storage.md) block that this `apply` mounts, the check does not look at it, because the directory below the mount says nothing about the disk. `plan` has a line that begins with `Note:` for it. The disk is mounted before the agent starts.

### Signed backups

A backup is encrypted for its recipients, but their keys are public. So whoever can write to the destination can put a backup of their own there.

With `signing.key_file`, the servers sign each backup. With `signing.trusted_keys`, the servers refuse a backup that has no record in the region, unless one of these keys signed it. A cluster that is set up again, for example, has no such record. Give the public key of `key_file` in `trusted_keys` too, because the servers trust only the keys of the list.

```yaml
backup:
  enabled: true
  schedule: "0 */2 * * *"
  destination: {name: s3, bucket: norca-backups}
  encryption: {recipients: [age1...]}
  signing:
    key_file: keys/backup-signing.pem.enc
    trusted_keys: [keys/backup-signing.pub]
```

```bash
openssl genpkey -algorithm EC -pkeyopt ec_paramgen_curve:P-256 -out backup-signing.pem
openssl pkey -in backup-signing.pem -pubout -out keys/backup-signing.pub
# The key as a file that can be kept with the plan; remove the plain one afterwards.
norca-deployer secret encrypt --file backup-signing.pem > keys/backup-signing.pem.enc
```

- `apply` reads the files on the machine of the operator and checks them before it changes a node.
- `apply` uploads the private key to every server as `backup-signing-key.pem` in the TLS directory, readable only for root. If the plan does not have a private key anymore, `apply` deletes the uploaded one. The public keys go into `norca.hcl`. A change restarts the servers one by one, as every change of their configuration does.
- The key is an ECDSA, Ed25519 or RSA key in PEM (PKCS#8 or SEC 1), or a key of `norca rigger key generate`. An RSA key must have at least 2048 bits. The deployer refuses a key with a password, because every server then needs the password next to the key, where it protects nothing. On your side, the master key protects the file.
- Whoever has the private key can write backups that the servers trust. Keep it away from the credentials of the destination.
- To replace a key, add the public key of the new one to `trusted_keys`. Keep the old one there as long as backups that it signed may be restored.
- [`norca-deployer restore`](restore.md) builds a region again from a backup after the loss of all servers. It takes a backup only if one of the `trusted_keys` signed it. If the plan has none of these keys, the command needs `--allow-unsigned`.

## metrics_store

This section sets the metrics store of the servers. Every server keeps two stores in its data directory:

- The first store has the history of the task group usage, the cluster capacity, the scheduler and the custom objects.
- The second store has the host metrics, with a retention and a disk cap of its own. The host metrics are the host statistics of the clients (`norca.node.*`), the Raft log and the RPC of the servers (`norca.server.*`) and their system bus (`norca.bus.*`).

The deployer writes the same `metrics_store` block into the server block of `norca.hcl` on every server, so that the servers keep the same history. If this section is missing or sets no key, the deployer writes no block and the defaults of Norca apply.

| Key | Default | Description |
| --- | --- | --- |
| `retention` | `30d` | How long the servers keep the history: `1h` to `30d` (`720h`), as a duration (`168h`), in days (`7d`) or as both (`1d12h`) |
| `max_disk_size` | `4GiB` | Disk cap of the store on each server, as a size (`512MiB`, `4GiB`). Above it, the oldest points go first, before their retention ends |
| `host_retention` | `7d` | How long the servers keep the host metrics, in the range and form of `retention`: `1h` to `30d`, as a duration or in days |
| `host_max_disk_size` | `1GiB` | Disk cap of the store of the host metrics on each server, as a size |

The deployer checks the section as Norca checks the block. A retention outside of the range is an error, and so is a value that is not a size.

If you change a value, the configuration changes and `apply` restarts the servers one by one (see [How apply works](how-apply-works.md)). Norca itself also applies all four values on a configuration reload (`SIGHUP`), without a restart. The [`metrics_store` block](https://bacanoo-io.github.io/norca-doc/docs/configuration/metrics_store) of Norca describes the values.

```yaml
metrics_store:
  retention: 14d
  max_disk_size: 4GiB
  host_retention: 7d
  host_max_disk_size: 1GiB
```

## bus

This section sets the system bus of the servers, which is an embedded NATS. The deployer writes the same `bus` block into the server block of `norca.hcl` on every server. If this section is missing or sets no key, the deployer writes no block and the defaults of Norca apply.

| Key | Default | Description |
| --- | --- | --- |
| `consul_kv_max_bytes` | `256MiB` | Size limit of the bucket on the bus that has the Consul KV of the Consul-compatible API (`512MiB`, `1GiB`). A write beyond the limit fails, and no key is dropped |
| `leafnodes` | `false` | Turn on the leaf node listener of the servers (`ports.bus_leafnode`, 4652). NATS servers outside of the cluster can then attach with an ACL token whose `cdc` rule has `leaf = true`, and they read the changes of the region, one way (see [change data capture](https://bacanoo-io.github.io/norca-doc/docs/features/change-data-capture/#through-a-leaf-node)). With `apply_firewall_rules`, the servers open the port to `firewall.leafnode_cidrs` (default `api_cidrs`) |

The deployer checks that the value of `consul_kv_max_bytes` is a size. At its start, Norca checks whether this size fits into the storage of the bus (4 GiB by default) together with the events, the usage reports, and the logs and the bundles of Rigger. With the defaults of Norca, at most 2560 MiB are left for the Consul KV. With a larger value, the server does not start, and its message names what each part takes. The deployer does not find this fault before the restart.

Do not set a `bus` block in `server_settings.extra` as well, because the server block then has two.

If you change a value, the configuration changes and `apply` restarts the servers one by one (see [How apply works](how-apply-works.md)). The [`bus` block](https://bacanoo-io.github.io/norca-doc/docs/configuration/bus) of Norca describes the values.

```yaml
bus:
  consul_kv_max_bytes: 512MiB
  leafnodes: true
```

## rebalancer

This section sets the rebalancer of the leader. The rebalancer drains the nodes of fragmented pools, so that their work packs onto fewer nodes. With `trigger: blocked`, it drains only nodes whose drain makes room for work that waits.

The deployer writes the same `rebalancer` block into the server block of `norca.hcl` on every server. If this section is missing or sets no key, the deployer writes no block and the defaults of Norca apply, so the rebalancer is off.

| Key | Default | Description |
| --- | --- | --- |
| `enabled` | `false` | Run the rebalancer on the leader. With `false`, the leader plans no new drains, but it still supervises and restores the drains that the rebalancer already started, until none is left |
| `dry_run` | `false` | Publish the decisions of the rebalancer, but start, cancel and restore no drain |
| `interval` | `5m` | How often the rebalancer looks at the pools: a Go duration of at least `30s` |
| `max_concurrent_drains` | `1` | How many rebalance drains can run at the same time: at least 1 |
| `drain_timeout` | `1h` | How long a rebalance drain can take before the rebalancer cancels it: a Go duration greater than 0 |
| `fragmentation_threshold` | `0.5` | The fragmentation from which on the rebalancer works on a pool: `0` to `1`. The key holds back small pools only, because `n` equally used nodes of one size have the fragmentation `1 - 1/n`. It is not used with `trigger: blocked` |
| `min_improvement` | `0.1` | The smallest gain that makes a drain worth starting: `0` to `1`. The gain is how much larger the largest free block of CPU or of memory on one node gets, as a share of the drained node. So `0.1` is a tenth of the node, in a pool of any size. The key is not used with `after_drain: ineligible`, and not with `trigger: blocked` |
| `max_candidate_utilization` | `0.4` | The highest utilization of a node that the rebalancer can drain: `0` to `1`. It must be less than `max_target_utilization` |
| `max_target_utilization` | `0.85` | The highest utilization that a node can reach when it takes over drained work: `0` to `1` |
| `max_score_loss` | `0.5` | The most that one allocation can lose of its score in a drain that the rebalancer plans itself: a number of at least 0. The score is what the scheduler gives the allocation for its own preferences (affinity, spread, not sharing a node with others of its group), without the bin packing part. If one allocation loses more, the rebalancer refuses the drain. A manual move (`norca operator rebalancer move`) only shows this loss and is never refused for it. The number is not limited to 1. `1000000` allows every loss in practice, but `1` does not, because an even spread alone can lose up to 2. Without the key, the default of the agent stays |
| `node_cooldown` | `6h` | How long the rebalancer leaves a node alone after a drain of the rebalancer or of an operator, counted from the start of the drain: a Go duration that is not negative. The cooldown does not follow a shutdown drain of the node itself |
| `node_pools` | all | The node pools on which the rebalancer works |
| `min_pool_nodes` | `3` | The size of the smallest pool on which the rebalancer works: at least 2 nodes |
| `cancel_on_blocked_evals` | `true` | Cancel a rebalance drain at the next pass, if the replacement of an allocation that it moved finds no place |
| `after_drain` | `eligible` | The eligibility of a node after its drain is done: `eligible` or `ineligible`. With `trigger: blocked`, it must be `eligible` |
| `scope` | `datacenter` | Where work can move: `datacenter` or `region` |
| `trigger` | `fragmentation` | What a drain is started for: `fragmentation` or `blocked`. With `fragmentation`, a drain gathers free capacity in a fragmented pool. With `blocked`, a drain only makes room for work of service and batch jobs that waits because the scheduler found no place for it. Work is never moved for blocked work of a lower priority, and nothing is reserved for the blocked work. `fragmentation_threshold` and `min_improvement` are only for `fragmentation`. Every other limit of the table holds with both values |

The deployer checks the keys as the Norca server does, with the same messages, so a bad value fails at plan time. If the value of a duration key is not a duration, this fault is reported alone. All other faults are listed together, in the order of the table.

`max_concurrent_drains` and `min_pool_nodes` are plain numbers, and `0` means that the key is not set. The deployer then writes no key, and the default of Norca applies (`1` and `3`). The deployer refuses a negative `max_concurrent_drains`, and a `min_pool_nodes` that is 1 or less than 0.

When the deployer compares `max_candidate_utilization` with `max_target_utilization`, a key that is not set counts with the default of Norca.

Do not set a `rebalancer` block in `server_settings.extra` as well, because the server block then has two.

To keep a node out of the rebalancer, give it a `norca.rebalance.protect` meta entry (see [Labels](node-labels-and-pools.md#labels-meta-and-node-class)).

If you change a value, the configuration changes and `apply` restarts the servers one by one (see [How apply works](how-apply-works.md)).

```yaml
rebalancer:
  enabled: true
  dry_run: true
  interval: 2m
  node_pools: [web]
  scope: region
```

## mtls

This section sets the certificate authority of native mTLS. The leader of the region signs the workload certificates of the task groups that have an `mtls` service.

The deployer writes the same `mtls` block into the server block of `norca.hcl` on every server. If this section is missing or sets no key, the deployer writes no block and the defaults of Norca apply: the CA runs, with the trust domain `<region>.norca`.

| Key | Default | Description |
| --- | --- | --- |
| `enabled` | `true` (Norca) | Run the CA. With `false`, the servers refuse jobs with an `mtls` block. `false` is an error together with `security.region_links`, because the servers change the link CA only while the CA runs |
| `trust_domain` | `<metadata.region>.norca` (Norca) | SPIFFE trust domain of the workload certificates: lower case letters, digits, `.`, `-` and `_`, at most 255 characters. A change of this key rotates the CA in one step, so the new CA signs at once |
| `leaf_cert_ttl` | `24h` (Norca) | Lifetime of a workload certificate: a Go duration of at least `10m`. Clients renew a certificate after two thirds of its lifetime. The link certificates of region links take this lifetime too, but they never last longer than 24 hours, whatever this key says |
| `ca_cert_ttl` | `43800h` (5 years, Norca) | Lifetime of the CA certificate: a Go duration of at least ten times `leaf_cert_ttl` |
| `ca_activation_delay` | `720h` (Norca) | Time between the preparation of the next CA and its activation: a Go duration that is not negative. `0s` activates the next CA at once |

A lifetime of `0s` means the default of Norca, as it does in Norca itself.

The deployer checks the section as Norca checks the block. These are errors:

- a lifetime or a delay that is not a Go duration
- a `leaf_cert_ttl` under ten minutes
- a `ca_cert_ttl` under ten times `leaf_cert_ttl` (if the plan sets no `leaf_cert_ttl`, the default one counts)

The plan and Norca have three trust domains, and none of them sets another:

- `mtls.trust_domain` is for the workload certificates of the region (`<region>.norca`).
- `security.pki.spiffe.trust_domain` is for the URI SANs of the agent certificates that the deployer issues (`<metadata.name>.norca`, in lower case).
- `<region>.link` is for the link certificates of [region links](multi-region.md#region-links). Norca fixes it.

Do not set an `mtls` block in `server_settings.extra` as well, because the server block then has two. The same holds for `keyring`, `admission`, `autoscaler`, `native_service_discovery`, and for the blocks `rigger` and `secrets`, which the deployer writes from `rigger.server` and `secrets.server`.

If you change a value, the configuration changes and `apply` restarts the servers one by one (see [How apply works](how-apply-works.md)). The [`mtls` block](https://bacanoo-io.github.io/norca-doc/docs/configuration/mtls) of Norca describes the values.

```yaml
mtls:
  leaf_cert_ttl: 12h
  ca_activation_delay: 168h
```

## keyring

This section sets the seal of the keyring of the servers. The seal wraps the root keys of the keyring (Variables, workload identities) and the key of the built-in secret store on the disks of the servers.

The deployer writes the same `keyring` block into the server block of `norca.hcl` on every server. Norca asks for this, because all servers of a region have the same seal. Without this section, the deployer writes no block, and Norca uses the `aead` seal and logs a warning.

| Key | Default | Description |
| --- | --- | --- |
| `seal` | | Kind of the seal: `shares` or `aead`. If the section is set, this key is required. With `shares`, the unseal key is split into shares. With `aead`, the key is stored next to the keyring, so this seal is for development only. The deployer refuses `awskms`, `gcpckms`, `scwkms` and `transit`, because Norca does not implement them yet |
| `shares` | `5` (Norca) | With `shares`: how many shares the first `norca operator keyring rewrap -to shares` makes, 2 to 255 |
| `threshold` | `3` (Norca), or `shares` when that is less | With `shares`: how many shares unseal a server, 2 to `shares` |

The deployer only writes the block. It never holds, prints or enters an unseal share. The master key of the deployer (`secret create-key`) is another key: it encrypts the secrets of the plan on the machine of the operator, and the servers never see it.

With `seal: shares`, these rules hold:

- A new region is uninitialized until `norca operator keyring rewrap -to shares` makes the shares. The block alone does not convert an existing keyring either.
- Every server that `apply` starts or restarts is sealed until its share holders run `norca operator unseal`. A sealed leader refuses Variables, the secret store and mTLS certificates. So the steps after the cluster is up (`secrets`, `node_scaling`, `rigger`, `workbook`) fail until the leader is unsealed. `validate` warns about this.

If you change a value, the configuration changes and `apply` restarts the servers one by one. See the [`keyring` block](https://bacanoo-io.github.io/norca-doc/docs/configuration/keyring) and [Operating the seal](https://bacanoo-io.github.io/norca-doc/docs/operations/seal-unseal) of Norca.

```yaml
keyring:
  seal: shares
  shares: 5
  threshold: 3
```

## admission

This section sets admission webhooks. The servers send a job to each webhook that matches it, before they accept the job. With `resources: [variable]`, they send the write of a Variable in place of a job, before they accept it. For both, set `resources: [job, variable]`.

The deployer writes the same `admission` block into the server block of `norca.hcl` on every server, with one `webhook "<name>"` block for each entry. If this section is missing or has no webhook, the deployer writes no block.

| Key | Default | Description |
| --- | --- | --- |
| `webhooks[].name` | | Name of the webhook, which is the label of its block. It can have letters, digits, `_`, `.` and `-`, and it begins with a letter or a digit. Use each name only once. The name is also a part of the names of the webhook's files on the servers |
| `webhooks[].url` | | URL to which the servers post the review: an absolute `http` or `https` URL. It is required |
| `webhooks[].mode` | `validate` (Norca) | What the webhook does: `validate` or `mutate`. With `mutate`, the webhook can change the job with a JSON patch |
| `webhooks[].timeout` | `5s` (Norca) | Timeout of one call: a Go duration that is not negative |
| `webhooks[].failure_policy` | `fail` (Norca) | What happens when the servers cannot reach the webhook: `fail` refuses the request, and `ignore` accepts it |
| `webhooks[].namespaces`, `exclude_namespaces` | all, none | Namespaces whose requests are sent, and namespaces whose requests are never sent. Both are lists of glob patterns |
| `webhooks[].resources` | `[job]` (Norca) | What is sent: `job`, `variable`. The list takes the place of the default, so with `[variable]` alone no job is sent. A `mutate` webhook cannot have `variable` |
| `webhooks[].variable_paths` | all | Patterns of the paths of the Variables that are sent. The key needs `variable` in `webhooks[].resources` |
| `webhooks[].include_variable_items` | `false` | Send the decrypted items of a Variable. The key needs `variable` in `webhooks[].resources` and an `https` URL (or `http` to a loopback address) |
| `webhooks[].ca_file` | | Local PEM file (relative to the plan) of the CA certificates against which the servers check the certificate of the webhook |
| `webhooks[].cert_file`, `key_file` | | Local PEM files (relative to the plan) of a client certificate and its key for mTLS with the webhook. Set both or neither. The key can be encrypted with the master key (`!enc:`) |
| `webhooks[].tls_server_name` | | Server name that the servers look for in the certificate of the webhook, in place of the host of `url` |

The deployer reads the files on the machine of the operator and checks them before it changes any node. A CA file or a certificate file must have only PEM certificates in it, and the key must be the one of the certificate.

Then the deployer uploads the files to every server, into the TLS directory of its paths (`/etc/norca.d/tls` on Linux). The names are `admission-<name>-ca.pem` and `admission-<name>.pem` (0644), and `admission-<name>-key.pem` (0600). `norca.hcl` names the files there. A changed file restarts the servers one by one, as a changed configuration does. If the plan does not have a webhook anymore, its files are deleted. `decommission` deletes them with the other TLS files.

The deployer checks the section as Norca checks the block, so a mistake shows up in `validate`, and not at the start of a server. The [`admission` block](https://bacanoo-io.github.io/norca-doc/docs/configuration/admission) of Norca describes the values.

```yaml
admission:
  webhooks:
    - name: policy
      url: https://policy.internal:8443/review
      failure_policy: fail
      exclude_namespaces: [norca-system]
      ca_file: certs/policy-ca.pem
      cert_file: certs/norca-admission.pem
      key_file: certs/norca-admission-key.pem
```

## autoscaler

This section sets the built-in autoscaler of the servers. The leader runs the scaling policies of the jobs. With `node_scaling`, it also grows the node groups of the node scaling operator for work that does not fit.

The deployer writes the same `autoscaler` block into the server block of `norca.hcl` on every server. If this section is missing or sets no key, the deployer writes no block and the defaults of Norca apply.

This section is not the top-level [`node_scaling`](#node_scaling) of the plan, which writes the Variables of the node scaling operator. `autoscaler.node_scaling` is the block of the servers that asks for nodes.

| Key | Default (Norca) | Description |
| --- | --- | --- |
| `enabled` | `true` | Run the built-in autoscaler on the leader |
| `default_engine` | `builtin` | The engine of the scaling policies that do not name one: `builtin` or `external` |
| `min_eval_interval`, `default_evaluation_interval` | `10s` | The smallest `evaluation_interval` that a policy can have, and the one of a policy without it: positive Go durations |
| `min_cooldown`, `default_cooldown` | `10s`, `5m` | The smallest `cooldown` that a policy can have, and the one of a policy without it: Go durations that are not negative |
| `settle_timeout`, `hold_warn`, `reported_ttl_max` | `20m`, `10m`, `5m` | Positive Go durations. The page of Norca describes them |
| `client_metrics_interval` | `10s` | The window over which the clients aggregate their usage: at least `1s` |
| `metrics_window` | `5m` | How long the leader keeps the usage. It cannot be shorter than `client_metrics_interval` |
| `eval_workers`, `rate_limit`, `rate_limit_burst` | `10`, `10`, `50` | How many evaluations run at once, how many scaling actions are possible in a second, and their burst: positive numbers |
| `plugin_dir` | | Directory of the external plugins on the servers. A plugin that is not built in needs it |
| `apms[]`, `strategies[]` | | Plugins, each of them an `apm "<name>"` or a `strategy "<name>"` block. An entry has the keys `name`, `driver` (default the name), `args` and `config` (a map of texts), and an APM also has `namespaces`. The built-in APMs are `nomad-apm` and `prometheus`. The built-in strategies are `target-value`, `threshold`, `fixed-value`, `pass-through` and `backlog`. A built-in strategy takes no `config`, an APM with the name `norca` can have only `namespaces`, and a strategy cannot have the name `backlog` |
| `apms[].namespaces` | | The namespaces whose scaling policies can use the source, as names or patterns such as `team-*`. Without this key, all of them can. The list cannot be empty, and `nomad-apm` cannot have it. An APM `norca` with only `namespaces` limits the values of the whole cluster |
| `node_scaling.expander` | `spread` | Which group of a pool grows: `spread`, `fill`, `priority` or `weighted` |
| `node_scaling.interval` | `30s` | How often the leader looks at the blocked work: a Go duration that is not negative |
| `node_scaling.pools[]` | | Keys for one pool, each entry a `pool "<name>"` block: `name`, `expander`, `max_nodes`, `max_step` (not negative), `max_nodes_counts` (`ready` or `spec`), `balance`, `reserve_datacenter_loss` |

The deployer checks the section as Norca checks the block. But a name that is given twice (an APM, a strategy, a pool) is an error here, where Norca keeps the last block.

If you change a value, the configuration changes and `apply` restarts the servers one by one. See the [`autoscaler` block](https://bacanoo-io.github.io/norca-doc/docs/configuration/autoscaler) of Norca and [Node scaling](node-scaling-machines.md).

```yaml
autoscaler:
  settle_timeout: 5m
  apms:
    - name: prometheus
      config:
        address: http://prometheus.service.norca:9090
      namespaces: [operations, "team-*"]
  node_scaling:
    expander: spread
    interval: 30s
    pools:
      - name: workers
        max_nodes: 20
```

## native_service_discovery

This section sets the server side of the native service catalog. The client side is [`client_settings.native_service_discovery`](#client_settings).

The deployer writes the same `native_service_discovery` block into the server block of `norca.hcl` on every server. If this section is missing or sets no key, the deployer writes no block.

| Key | Default | Description |
| --- | --- | --- |
| `default_overflow_fraction` | `0.2` (Norca) | The overflow fraction of topology-aware routing that the servers fill in for `discovery` blocks without one: `0` to `1`. `0` turns the overflow rule off for these blocks. Jobs keep their value until you submit them again |

The [`native_service_discovery` block](https://bacanoo-io.github.io/norca-doc/docs/configuration/native_service_discovery) of Norca describes the value.

```yaml
native_service_discovery:
  default_overflow_fraction: 0.1
```

## consul

Norca does not need Consul. If this section is missing, every agent gets `auto_advertise = false`, so it does not try to register itself in a Consul agent on `127.0.0.1:8500`. With this section, the agents register in the Consul agent of their node, for example the one of the `consul` module.

The servers are always joined through the plan, and never through Consul (`server_auto_join` and `client_auto_join` are always `false`).

| Key | Default | Description |
| --- | --- | --- |
| `address` | `127.0.0.1:8500` | Address of the HTTP API of the local Consul agent |
| `auto_advertise` | `true` | Register the agents as Consul services |
| `token_file` | | Local file (relative to the plan) with the Consul ACL token of the agents. It can be encrypted with the master key (`!enc:`). It is for a Consul whose ACLs deny by default |
| `dns_forwarding` | | The Linux nodes resolve the Consul domain through the local Consul agent, see below |

### consul.dns_forwarding

This section sets conditional forwarding. The DNS interface of the local Consul agent answers the Consul domain, and the resolver that the node has still answers every other name. systemd-resolved also asks Consul for the other names, in parallel, but Consul refuses them.

The deployer configures systemd-resolved or dnsmasq, whichever is already on the node. It never installs one.

The forwarding is for Linux nodes only, so the deployer skips a Windows node with a warning. Alpine nodes (OpenRC) have no systemd-resolved, so they use dnsmasq (see [Alpine: dnsmasq](networking-and-tuning.md#alpine-dnsmasq)). If the plan has `method: systemd-resolved` or `docker: true` together with an Alpine node, this is an error of the plan before anything is changed.

| Key | Default | Description |
| --- | --- | --- |
| `enabled` | `false` | Write the configuration of the resolver. With `false`, or without the block, the deployer deletes the files that an earlier `apply` wrote |
| `address` | `127.0.0.1:8600` | DNS interface of the Consul agent: `host:port` with an IP address (`[::1]:8600` for IPv6) |
| `domain` | `consul` | The domain that is forwarded |
| `method` | `auto` | The resolver that the deployer configures: `auto`, `systemd-resolved` or `dnsmasq`. On Alpine, `auto` takes dnsmasq |
| `docker` | `false` | Containers on the docker bridge resolve the domain too. This works with systemd-resolved only, so not on Alpine. If the deployer changes `/etc/docker/daemon.json` for it, it restarts Docker |

```yaml
consul:
  address: 127.0.0.1:8500
  dns_forwarding:
    enabled: true
    docker: true
```

See [DNS of the hosts: the consul domain](networking-and-tuning.md#dns-of-the-hosts-the-consul-domain).

## host_packages

| Key | Default | Description |
| --- | --- | --- |
| `update_cache` | `true` | Refresh the package index before the deployer installs packages (`apt-get update`, `dnf install --refresh`, `apk add -U`) |
| `lock_timeout` | `300` | How many seconds the deployer waits for the lock of the package manager (apt, apk), or for the other dnf, yum and rpm processes (dnf) |
| `apt.repositories[]` | | APT repositories: `name`, `uri`, `suite`, `components`, `architectures`, `key` or `key_file`, `roles`, `pin_priority`, `pin_packages`, `pin_release`, `auth.username`, `auth.password`. `auth` works only with an `https` `uri`, and its values can have no whitespace, because the `auth.conf` of apt cannot hold it |
| `apt.install[]` | | Packages: `name`, `version` (Debian version), `hold`, `file` (`.deb`), `sha256`, `roles`, `hosts` |
| `dnf.repositories[]` | | dnf repositories: `name`, `baseurl` or `metalink`, `key` or `key_file` (ASCII-armored), `priority` (1-99), `include`, `exclude`, `auth.username`, `auth.password`, `roles`. `auth` works only with an `https` location |
| `dnf.install[]` | | Packages: `name`, `version` (`[epoch:]version-release`), `hold` (versionlock), `file` (`.rpm`), `sha256`, `roles`, `hosts` |
| `apk.repositories[]` | | apk repositories: `name`, `url`, `key_file`, or `key` with `key_name`, `tagged`, `roles`. The key is an RSA public key. `key_name` is the name under which the deployer installs `key`, and a `key_file` keeps the name of its file. apk finds the key by this name, so it must be the name of the key that signs the index, for example `packager-6165ee59.rsa.pub`. A repository that is signed by a key that apk has needs none. There are no credentials, so `auth` is refused |
| `apk.install[]` | | Packages: `name`, `version` (`version-rN`), `hold` (the version in `/etc/apk/world`), `repository` (a tagged repository), `file` (`.apk`), `sha256`, `roles`, `hosts` |

A node takes only the block of its package manager: `apt` on Debian and Ubuntu, `dnf` on RHEL, Rocky Linux and AlmaLinux, `apk` on Alpine.

A key that belongs to the repositories of another block is an error (`suite` in `dnf`, `baseurl` in `apt`, `tagged` in `apt`). So is `repository` in a package of `apt` or `dnf`. The deployer refuses the lists `repositories` and `install` directly under `host_packages`, because they belong in `apt`.

See [Host packages and scripts](host-packages-and-scripts.md).

## programs[]

This section has programs that are one file, such as an exporter or a tool of your own. See [Programs](host-packages-and-scripts.md#programs).

| Key | Default | Description |
| --- | --- | --- |
| `name` | | Name of the program, and of its file on the node. On Windows, `.exe` is added to the file name. The name can have letters, digits, `_`, `.` and `-`, but it cannot begin with `.` or `-`. It must be unique, also without regard to capitals |
| `url` | | Address from which the deployer downloads the file: `https` only, without credentials in it. The file can have at most 1 GiB, and so can the program that `extract` takes out of it |
| `file` | | A file on the machine of the operator, relative to the plan. Set exactly one of `url` and `file` |
| `extract` | | The one file to take out of a `.tar.gz`, `.tgz` or `.zip`. Give its name. If the name is there more than once, give the end of its path in the archive (`bin/tool`). For Windows, you can leave out the `.exe`: `tool` takes `tool.exe`, and it takes `tool` only if there is no `tool.exe`. Without this key, the file is copied as it is |
| `checksum_sha256` | | The SHA-256 of the file of `url` or `file`, if all nodes need the same file. For an archive, it is the digest of the archive and not of the program in it. The deployer checks it for `file` too |
| `checksums_sha256` | | The SHA-256 for each platform (`linux_amd64`, `linux_arm64`, `linux_amd64_musl`, `windows_amd64`). A `url` needs this key or `checksum_sha256` |
| `auth.username`, `auth.password` | | HTTP basic authentication for the host of `url`. The password can be an `!enc:` secret |
| `roles` | all | Only the nodes with these roles get the program: `master`, `client` |
| `hosts` | all | Only these nodes get the program: host addresses or hostnames of nodes of the plan |

The deployer replaces `{os}`, `{arch}` and `{musl}` in `url` and `file`, as it does in `release.local_binary_path`:

- `{os}` becomes `linux` or `windows`.
- `{arch}` becomes `amd64` or `arm64`.
- `{musl}` becomes `_musl` on Alpine nodes, and nothing on the others.

With `{musl}`, the Alpine nodes get a file of their own, which needs its own digest. `validate` cannot know which nodes are Alpine. So if the digest for them is missing, `apply` reports it before it changes any node. Without `{musl}`, the Alpine nodes get the file of the other Linux nodes, which is right for a static program.

The programs go into the `programs_dir` of `paths` (see [Paths and volumes](networking-and-tuning.md#paths-and-volumes)).

## hosts

This section has names for `/etc/hosts` of the Linux nodes. The deployer writes them into a section of its own in that file, and it leaves Windows nodes out. See [Names in /etc/hosts](networking-and-tuning.md#names-in-etchosts).

| Key | Default | Description |
| --- | --- | --- |
| `servers` | `false` | Write every master, with its `hostname` at its [address in the cluster](networking-and-tuning.md#the-address-of-a-node). This address must be an IP address |
| `entries[].address` | | An IPv4 or IPv6 address |
| `entries[].names` | | The host names of the address. A name can be on one line only |

In HCL, every entry is an `entries { ... }` block. If the plan does not have this section, the deployer removes its section from the file on the nodes.

## libvirt

If this section is in the plan, the nodes that it selects become VM hosts. See [libvirt on the hosts](libvirt.md).

| Key | Default | Description |
| --- | --- | --- |
| `roles` | `[client]` | Roles of the nodes that the section selects: `master` or `client`. `client` also selects a server that runs a client (it has `client_settings`) |
| `hosts` | all nodes of the roles | The nodes that the section selects: `host` or `hostname` entries of the inventory |
| `node_pools` | | Node pools whose nodes the section selects too, if they are of the roles. See [Select nodes by their pool](node-labels-and-pools.md#select-nodes-by-their-pool) |
| `daemon` | `true` | Install the libvirt daemon, QEMU and the UEFI firmware |
| `rbd` | `false` | Install the RBD storage backend of libvirt and the RBD block driver of QEMU. The key needs `daemon` |
| `development` | `false` | Install the libvirt headers |
| `enable_crb` | `false` | Enable the CRB repository on the RHEL family. The key needs `development` |
| `disable_guests_service` | `true` | Disable the `libvirt-guests` service |
| `migration.enabled` | `false` | Set up live migration over TLS: certificates, the TLS listener and firewall rules. The key needs `daemon` |
| `migration.interface` | the cluster address | Network card of the migration traffic |
| `migration.port_min`, `migration.port_max` | `49152`, `49215` | The ports that QEMU uses for incoming migrations |
| `migration.cidrs` | the other VM hosts | Sources that can reach port 16514 and the migration ports |
| `migration.ca_cert_path`, `migration.ca_key_path` | the CA of the region | Certificate and key of a libvirt CA of your own. Set both or neither |

## vm

If this section is in the plan, the nodes that it selects run the VM driver of Norca. The section needs [`libvirt`](#libvirt). See [The VM driver](libvirt.md#the-vm-driver).

| Key | Default | Description |
| --- | --- | --- |
| `hosts` | all clients that `libvirt` selects | The nodes that the section selects: `host` or `hostname` entries of the inventory. `libvirt` must select them too |
| `node_pools` | | Node pools whose clients the section selects too. `libvirt` must select them. See [Select nodes by their pool](node-labels-and-pools.md#select-nodes-by-their-pool) |
| `pools[].name` | | Name of the pool, which must be unique. In HCL, a pool is a `pools "name" { ... }` block |
| `pools[].path` | | Directory for the disks of the VMs. The deployer makes it and never deletes it |
| `pools[].reserved` | `10%` | What stays free in the pool: a part (`10%`) or a size (`20GiB`) |
| `pools[].overcommit` | `1.0` | How often Norca promises the rest to disks |
| `image_cache.pool` | the only pool | Pool for the images. With several pools, the key is required |
| `image_cache.max_size` | `50GiB` | How much space the images take |

## storage[]

Each entry is a file system on a disk of its own, for Linux nodes. The deployer formats only a disk that is empty, and no key changes that. See [File systems on disks](storage.md). In HCL, an entry is a `storage "name" { ... }` block.

| Key | Default | Description |
| --- | --- | --- |
| `name` | | Name of the entry, which must be unique |
| `hosts` | all nodes | The nodes that the entry selects: `host` or `hostname` entries of the inventory. An entry without `hosts` and `node_pools` does not go with `node_scaling` |
| `node_pools` | | Node pools whose Linux nodes the entry selects too. See [Select nodes by their pool](node-labels-and-pools.md#select-nodes-by-their-pool) |
| `device` | | The disk, as a link in `/dev/disk/by-id/`. `storage_devices` of a node counts before it, and one of the two is required for each node |
| `filesystem` | `xfs` | `xfs` or `ext4` |
| `mount` | | Absolute path of the directory where the file system is mounted. It must be empty or missing on the node |
| `adopt` | `false` | Take over a file system that is on the disk already. The deployer mounts it and never formats it |

## scripts[]

| Key | Default | Description |
| --- | --- | --- |
| `name` | | Name of the script, which must be unique |
| `phase` | | When the script runs: `pre_install`, `post_packages` or `post_install` |
| `interpreter` | `bash` on Linux, `powershell` on Windows | What runs the script: `bash` or `sh` on Linux nodes, `powershell` (Windows PowerShell 5.1) on Windows nodes. The script is skipped on the nodes of the other platform. A `bash` script on a node without bash is an error. If a script has no `interpreter` and no `families`, it must not select both Linux and Windows nodes |
| `families` | all | Run the script only on nodes of these families: `debian`, `rhel`, `alpine`, `windows`. They must fit the interpreter. `windows` works only with `powershell` or without an interpreter, and the Linux families only with `bash`, with `sh` or without an interpreter. Without an interpreter, a script cannot have `windows` together with a Linux family |
| `path` / `inline` | | The script: a file (relative to the plan), or the text itself. Set exactly one |
| `roles` | all | Run the script only on nodes with these roles: `master`, `client` |
| `hosts` | all | Run the script only on these nodes: host addresses or hostnames of nodes of the plan. Another name is an error |
| `env` | | Environment variables of the script. The values can be `!enc:` secrets |
| `programs` | | Names of [programs](#programs). The digests of these programs on the node are a part of the digest of the script, so the script runs again when one of them changes |
| `timeout` | `600` | How many seconds the script can run. Then the deployer stops it (on Windows with the processes that it started) and the node fails |
| `always` | `false` | Run the script on every `apply` |

## secrets

| Key | Default | Description |
| --- | --- | --- |
| `store` | `builtin` | The store of the secrets: `builtin` or `external`. With `external`, `apply` skips the secrets of the built-in store |
| `bootstrap[]` | | Secrets and Variables that `apply` writes. An entry has the keys `type` (`secret`, `variable`), `path`, `namespace`, `items` and `overwrite`. See [Bootstrap secrets](secrets-and-policies.md) |
| `server` | | The `secrets` block of the servers, see below |

### secrets.server

This section sets the secret store of the servers. The deployer writes its keys as the `secrets` block into the server block of `norca.hcl` on every server. If this section is missing or sets no key, the deployer writes no block and the defaults of Norca apply.

`store` and `bootstrap` are not part of this block. They say what the deployer writes into the store after the cluster is up.

| Key | Default (Norca) | Description |
| --- | --- | --- |
| `audit_file` | | Absolute path of the audit file on each server. The file is append-only and has every read of a value and every change of a secret |
| `audit_rotate_bytes`, `audit_rotate_duration`, `audit_rotate_max_files` | `0`, none, `0` | Rotation of the audit file: by size (in bytes) or by age (a Go duration), and how many rotated files are kept (`0` keeps all). These keys need `audit_file` |
| `vault_fallback` | `true` | Accept jobs with `vault` blocks while the server has no Vault configuration |
| `expiry_warning` | `168h` | How long before the expiry of a secret the leader announces it: a positive Go duration |
| `operator_max_concurrent` | `10` | How many calls to the operator of an operator-backed secret can be in flight: not negative |
| `operator_timeout` | `10s` | The longest time for a request to an operator, with the wait for its turn: a Go duration of at least `1s` |

The deployer checks the section as Norca checks the block. But a rotation key without `audit_file` is an error here, where Norca ignores it. The [`secrets` block](https://bacanoo-io.github.io/norca-doc/docs/configuration/secrets) of Norca describes the values.

```yaml
secrets:
  server:
    audit_file: /var/log/norca/secrets-audit.log
    audit_rotate_duration: 24h
    audit_rotate_max_files: 30
```

## namespaces[]

This section has the namespaces that `apply` creates after the cluster is up, before the secrets and the Rigger stack.

`apply` always creates the namespace `norca-system` of the operator modules (description `Norca operators`). This list adds more namespaces. To manage the description and the meta of `norca-system`, put it into this list.

An existing namespace gets the description and the meta of the plan and keeps its other fields. `apply` never deletes a namespace because of this list. See [Namespaces](secrets-and-policies.md#namespaces).

`validate` warns about each namespace of the list except `norca-system` and `default`. Such a namespace belongs in `shared/namespaces/<name>.namespace.hcl` of a [workbook](workbook.md#next-to-a-node-plan). The first run of the workbook takes the namespace over with `--adopt` (for the `workbook` block of the plan, with `apply --adopt`).

| Key | Default | Description |
| --- | --- | --- |
| `name` | | Name of the namespace: letters, digits and `-`, at most 128 characters. Use each name only once |
| `description` | | Description of the namespace, at most 256 characters |
| `meta` | | Pairs of a key and a value |

## rigger

| Key | Default | Description |
| --- | --- | --- |
| `stack_dir` | | Directory of the stack (`stack.hcl`, `rigger.lock.hcl`), relative to the plan. Its modules can be beside it (`../modules`), but they must be inside the Git checkout of the plan. Without a checkout, they must be inside the directory of the plan |
| `stack` | | The `stack.hcl` itself, written in the plan (a `stack { ... }` block in HCL). You cannot set it together with `stack_dir` |
| `values` | | Values files, relative to the plan, in their order. The key works only with `stack_dir` |
| `vars` | | Variables of the stack, as `name: value`. Each value is a text that is read as a `--var` of `norca rigger`. The variables win over the values files. The key works only with `stack_dir` |
| `prune` | `false` | Destroy the releases that were removed from the stack |
| `pass_nodes` | `false` | Give the nodes of the inventory to the stack as the variable `deployer_nodes`. It is a map by hostname (`address`, `host`, `role`, `node_pool`, ...). The key works only with `stack_dir`, whose `variables.hcl` declares the variable. See [The nodes of the inventory](rigger.md#the-nodes-of-the-inventory) |
| `sync_registries` | | Rigger registries of the cluster that the servers sync before the stack is sent. `global` is the global registry. A stack with modules of a registry needs this key, even though the package holds the modules. The servers take a source as a module of a registry only against the synced index of the global registry or the mirror tag of a registry. While the index of the global registry is not synced, they refuse the stack with HTTP 503 |
| `gitops` | | GitOps bindings, which apply stacks of repositories, see [gitops](#gitops). The section can hold them alone, without `stack` or `stack_dir` |
| `server` | | The `rigger` block of the servers, see below. The section can hold it alone, without `stack` or `stack_dir` |

The stack is applied in the region that its own `rigger` block names. If that block names no region, the stack is applied in the region of the plan.

`stack_dir` is a directory of its own, not the directory of the plan. The deployer packs the stack, and the servers evaluate it. `run_on`, `mode` and `binary` are not keys of the section, and the deployer refuses a plan that has one of them. See [Rigger stacks](rigger.md).

### rigger.server

This section sets the limits of Rigger on the servers, for the Git fetches of GitOps and for the evaluation of modules and stacks. The deployer writes its keys as the `rigger` block into the server block of `norca.hcl` on every server. If this section is missing or sets no key, the deployer writes no block and the defaults of Norca apply.

| Key | Default (Norca) | Description |
| --- | --- | --- |
| `fetch_tree_max_bytes`, `fetch_file_max_bytes`, `fetch_mirror_max_bytes` | `1GiB`, `128MiB`, `1GiB` | The largest size of the files in the tree of one fetched commit, of one file in it, and of one clone or fetch of a mirror: sizes (`512MiB`, `2GiB`) |
| `fetch_tree_max_files` | `100000` | The largest number of files in the tree of one fetched commit |
| `evaluation_max_steps` | `1000000` | The largest number of steps in one evaluation of a module or a stack |
| `evaluation_max_memory` | `1GiB` | The most memory that the process that evaluates the modules and stacks can use: a size |
| `evaluation_max_time` | `60s` | The longest time that one evaluation in that process can take: a Go duration that is not negative |

The deployer checks sizes and numbers as Norca checks them. The [`rigger` block](https://bacanoo-io.github.io/norca-doc/docs/configuration/rigger) of Norca describes the values.

```yaml
rigger:
  server:
    evaluation_max_memory: 512MiB
    evaluation_max_time: 2m
```

## gitops

The GitOps bindings are in `rigger.gitops` or in the top-level `gitops`. A binding is an entry of `bindings` with a `name`, or in HCL a `binding "<name>"` block.

If the plan has both blocks, the daemon runs the bindings and the notifications of the enabled ones. It takes `debounce_duration`, `log_buffer_size` and `node_drift_interval` from the enabled block that sets them. If two enabled blocks set different values, or if both have a notification with the same name, this is an error.

| Key | Default | Description |
| --- | --- | --- |
| `enabled` | `false` | Run the bindings |
| `debounce_duration` | `5s` | The time within which several pushes become one run of the daemon |
| `log_buffer_size` | `200` | How many entries the log of the daemon has |
| `node_drift_interval` | off | How long after the end of a check the daemon compares the installed nodes with the plan again, for example `6h`. It also compares them at its start. The shortest interval is `10m`. With this key, the daemon needs the SSH keys of the nodes and the master key, see [Check the nodes](gitops.md#check-the-nodes) |
| `notifications[]` (`notification "name"` in HCL) | | Outgoing webhooks of the daemon, see [Notifications](gitops.md#notifications) |
| `notifications[].url` | | Where the daemon posts the notification: an http or https URL. It is a secret (`!enc:`, `!file:`) |
| `notifications[].format` | `json` | Form of the message: `json`, `slack` or `mattermost` |
| `notifications[].events` | all | The events that are sent: `applied`, `failed`, `degraded`, `drifted`, `healed`, `image-updated`, `image-failed`, `awaiting-approval`, `rejected`, `node-drifted`. `node-drifted` belongs to no binding, so you cannot set it together with `bindings` |
| `notifications[].bindings` | all | The bindings whose events are sent |
| `bindings[].name` | | Name of the binding. Use each name only once |
| `bindings[].namespace` | `default` | Namespace to which the stack is sent. It is the one of the `rigger` block of the stack |
| `bindings[].region` | the region of the server asked | Region to which the stack is sent. It is the one of the `rigger` block of the stack |
| `bindings[].values` | | Values for the variables of the stack. They win over `values_files` |
| `bindings[].source` | | A published stack in place of a repository: `<namespace>/<name>` in the global registry, `<name>` in another one. See [A published stack](gitops.md#a-published-stack) |
| `bindings[].version` | newest | Version constraint of the published stack |
| `bindings[].registry` | `global` | Registry of the published stack |
| `bindings[].values_files` | | Values files (`*.vars.hcl`) of the fetched subpath, which are merged in their order. `${region}` is the region of the run, and a `?` at the end makes a file optional. A workbook binding cannot have this key. See [values files](gitops.md#registries-values-files-outputs-and-cancel) |
| `bindings[].sync_registries` | | Registries that the servers sync before the plan, in this order. A failed sync stops the run. A stack with modules of a registry needs this key, for the same reason as with `rigger.sync_registries` |
| `bindings[].forgejo`, `gitea`, `github`, `gitlab` | | The repository. Set exactly one of these blocks. Its keys are `url`, `branch` or `ref`, `subpath` (the directory with the `stack.hcl`), `auth_secret`, `ssh_private_key`, `known_hosts`, `ca_cert_pem` and `insecure_skip_verify`. `github` and `gitlab` also have `api_url`, and `gitlab` has `project_path` |
| `bindings[].provider` | the name of the repository block | The forge whose API the binding uses for the archive, the status and the webhook signature: `forgejo`, `gitea`, `github` or `gitlab`. Any provider works with any repository block, because the block gives only the URL, the credentials and the other keys of the repository |
| `bindings[].verify.public_keys` | | Armored PGP public keys. The stack then needs a commit or a tag that is signed with one of them |
| `bindings[].verify.enabled` | `true` | Check the signature. `false` turns the check off and keeps the keys |
| `bindings[].webhook.secret_key` | | Secret of the webhook of the provider. It is required with `webhook` |
| `bindings[].webhook.events` | `push` | The events of the webhook that run the binding: `push`, `release`. `release` needs `filter_tags` |
| `bindings[].webhook.filter_branches` | the `branch` of the binding, else `main` | Patterns of the branches whose pushes run the binding |
| `bindings[].webhook.filter_tags` | | Patterns of the tags that run the binding. Without this key, no tag runs it. After such a push, the binding [follows the tag](gitops.md#the-tag-or-branch-that-a-binding-follows) |
| `bindings[].policy.mode` | `apply` | What a run does: `apply` or `plan-only`. With `apply`, the servers apply the stack. With `plan-only`, they plan it, and the plan is logged. A binding with `apply` needs `verify`, and so does a `plan-only` binding that a webhook or the poll runs. They do not need it if the servers evaluate stacks in a process of their own, and the run asks the servers about that. `validate` warns about it. See [unsigned stacks](gitops.md#unsigned-stacks) |
| `bindings[].policy.prune` | `false` | Uninstall the releases that the stack owns but does not have anymore |
| `bindings[].policy.prune_data` | `false` | With `prune`: also delete the secrets and the secret engines of a namespace that the run deletes, and for a workbook binding also Variables, CSI volumes and Consul KV keys, as `--prune-data` does. See [GitOps](gitops.md#policy) |
| `bindings[].policy.full` | `false` | Send every stack of a run, and do not ask the servers which of them changed since their last apply. See [only the stacks that changed](gitops.md#only-the-stacks-that-changed) |
| `bindings[].policy.poll_interval` | `60s` | How often the daemon looks at the head of the branch or tag: at least `10s`, or `off` for never |
| `bindings[].policy.max_failures` | `3` | After this number of failed runs of a commit in a row, the binding is `Degraded` and waits for a new commit or `gitops resume`. With `0`, no number of failures makes it so |
| `bindings[].policy.drift` | `report` | What happens to a release that drifted: `report` or `heal`. With `heal`, a stack binding that applies sets the release back to its deployed revision. If the volume or auth-method secrets of a release drifted, the release stays as it is and is reported. See [GitOps](gitops.md#status-retries-and-pause) |
| `bindings[].policy.window` | — | Change window, for example `Mon-Fri 07:00-19:00 Europe/Budapest`. Outside of the window a run of the daemon only plans, and a run at the opening of the window applies. `apply` and `gitops run` leave the binding out until then. See [The change window](gitops.md#the-change-window) |
| `bindings[].policy.test` | `off` | When the tests of the releases run: `off` or `after-apply`. With `after-apply`, the tests of the releases that an apply installed or upgraded run after it, and a failed test fails the run. The key is for stack bindings |
| `bindings[].policy.on_test_failure` | `report` | What happens after a failed test: `report` or `rollback`. `rollback` also rolls the upgraded releases back to their revision before the run. It needs `test: after-apply` |
| `bindings[].policy.cancel_on_shutdown` | `false` | Cancel the running operation of the binding when the daemon stops |
| `bindings[].policy.drift_interval` | `5m` | How often the daemon looks at the drift of the releases: at least `1m`, or `off` for never |
| `bindings[].workbook` | | With `workbook {}`, the binding applies a whole workbook, and its `subpath` is the root of the workbook. See [Platform workbook](workbook.md#a-workbook-binding-of-the-gitops-daemon) |
| `bindings[].policy.auto_apply` | every kind | For a workbook binding: the kinds that the plan of a stack can change and still be applied by the run. `[]` allows no kind |
| `bindings[].policy.heal` | | For a workbook binding: the kinds whose drift is healed. If the volume or auth-method secrets of a release drifted, the daemon heals the release with a new apply of its stack from the last good commit. See [Platform workbook](workbook.md#a-workbook-binding-of-the-gitops-daemon) |

A binding and its `policy` take no other key. See [GitOps](gitops.md).

## workbook

This section names a workbook of `norca-deployer workbook` (see [Platform workbook](workbook.md)). `apply` applies it as its last stage, after the `rigger` section and the GitOps bindings. It does this through the first server, with the management token. If the first server runs on Windows, this stage fails. Then put a Linux server first in `inventory.masters`, or apply the workbook with `norca-deployer workbook apply`.

| Key | Default | Description |
| --- | --- | --- |
| `path` | | The root of the workbook, which is the directory of its `workbook.hcl`, relative to the plan. It is required |
| `config` | | A startup configuration of the workbook commands, relative to the plan. `apply` uses its `values` block and its `limits` |
| `region` | `metadata.region` | The region of the stacks |
| `mode` | `apply` | What the stage does with the stacks: `apply` or `plan-only`. With `plan-only`, it plans them and applies nothing |
| `prune` | `false` | Allow deletes |
| `prune_jobs`, `prune_data` | `false` | With `prune`: also allow the deletes of jobs, which are purged (`prune_jobs`), and of Variables, CSI volumes, Consul KV keys and the secrets of a deleted namespace (`prune_data`) |

Two tools never own one object. So the stage stops before anything is sent if the workbook also has one of these objects of the plan:

- an ACL policy of `security.acl.policies`
- a secret or a Variable of `secrets.bootstrap`
- a namespace of `namespaces`, or `norca-system`
- a node pool of `node_pools`
- the stack of the `rigger` section

With `prune: true`, `apply` also deletes the namespaces that the workbook does not have anymore. If such a namespace still has secrets or secret engines, `apply` deletes it only when both `prune` and `prune_data` are `true` in the plan. It then deletes the secrets and the engines with the namespace, and you cannot restore them. With `prune` alone, the stage is blocked at the plan, before anything of the workbook is applied, and it names each such namespace.

## node_scaling

A node scaling operator (`norca-nodescaler` of `norca-platform`) creates nodes by itself, and the deployer does not install these nodes. The operator signs the certificate of each new node with the node CA of the region and hands the machine a bootstrap.

With `node_scaling.enabled`, the deployer writes two Variables after `apply`, which have what the operator needs:

- The Variable `nodescaler/bootstrap/<region>` has the cluster CA (`ca`), the node CA and its key (`node_ca`, `node_ca_key`, from `pki issue-node-ca`), and the template of the agent configuration of a scaled node (`agent_config`). It also has the trust domain, the validity and the paths of the files. With `machine`, it also has the place of `norca-join` (`join_binary`) and the install script (`install_script`).
- The Variable `nodescaler/network/<region>` has `cluster_cidrs` and `api_cidrs` of `tuning.firewall`. The operator checks the network of a node group against them.

| Key | Default | Description |
| --- | --- | --- |
| `enabled` | `false` | Write the Variables |
| `namespace` | `norca-system` | Namespace of the Variables. It must be the one from which the `nodescaler-operator` module reads them (its `variables_namespace`, by default the namespace of its job). The bootstrap holds the key of the node CA, so give read access to the operator only |
| `validity` | `60d` | How long a node certificate is valid, in days (`60d`) or hours (`720h`). It ends with the node CA at the latest |
| `client` | | Client keys of a scaled node (drivers, `enable_raw_exec`, `extra`, reserved resources, host networks). They count before `client_defaults` |
| `machine` | | What a scaled machine needs on its disk, see below |

A Variable is written again only when its items changed since the last `apply`.

### node_scaling.machine

`node_scaling.machine` describes the install script of a scaled machine (`norca-deployer node-scaling install-script`). See [Machines of the node scaling operator](node-scaling-machines.md). The deployer checks the block even when `enabled` is `false`, because you can build an image before the operator runs.

| Key | Default | Description |
| --- | --- | --- |
| `install` | `image` | When the install script runs: `image` or `boot`. With `image`, it runs when the image of the provider is built. With `boot`, `apply` writes the script into the bootstrap Variable (item `install_script`), and the bootstrap of the operator runs it at the first boot. `boot` needs a release and CNI plugins that the machine can download (not `local-path`). The clients cannot get an APT or dnf repository with `auth`, because its password would be in the user data of every machine. A repository with `roles: [master]` is no problem |
| `arch` | `amd64` | Architecture of the machines: `amd64`, `arm64`, `arm` or `386`. The script of the bootstrap Variable is for this one. `install-script --arch` overrides it |
| `join_binary` | `/usr/local/bin/norca-join` | Where `norca-join` is on the machines. The deployer writes it into the bootstrap Variable (item `join_binary`) only when the key is set |
| `join_download` | | From where the script downloads `norca-join`. Without this key, the script only checks that the binary is there |
| `join_download.source` | `url` | Kind of the download: `url` or `official`. With `url`, it is the file of `url`, which is checked against `checksum_sha256`. With `official`, it is the release `version` of norca-platform |
| `join_download.url` | | With source `url`: the address of the binary (http or https) |
| `join_download.checksum_sha256` | | With source `url`: the SHA-256 of that file. It is required |
| `join_download.version` | | With source `official`: the release of norca-platform (`v0.1.0`). The script downloads `norca-join_<version>_linux_<arch>` for `arch` (`amd64` or `arm64`). When the deployer writes the script, it reads the digest of this file from `norca-platform_<version>_SHA256SUMS` of the release. The binary is static, so the same file works on Alpine and on the glibc distributions |
| `join_download.download_base_url` | `https://github.com/bacanoo-io/norca-platform/releases/download` | With source `official`: where the releases are, as `<base>/v<version>/<file>`. A mirror keeps that layout |

This example uses a release of norca-platform:

```yaml
node_scaling:
  enabled: true
  machine:
    install: image
    join_download:
      source: official
      version: v0.1.0
```

This example uses a file of your own:

```yaml
node_scaling:
  enabled: true
  machine:
    install: image
    join_binary: /usr/local/bin/norca-join
    join_download:
      url: https://downloads.example.com/norca-join/v0.3.0/norca-join_linux_amd64
      checksum_sha256: 9f2c...  # 64 hex characters
```

With `official`, the deployer refuses `url` and `checksum_sha256`, because the release gives both. It also refuses an `arch` for which the release has no build (`arm`, `386`). For these, use `url` with a build of your own.

A `url` is the build for `node_scaling.machine.arch`. If you run `install-script --arch` for another architecture, the command refuses it.

### The template of a scaled node

The template is the configuration of a client of the plan, without the parts that belong to one node. These rules hold for it:

- The name, datacenter, pool, class and meta come from the node group. The meta of `client_defaults` is not used.
- The agent finds its address itself, because the address of a machine that does not exist yet is not known. It takes its private address, or with `network.cluster_network` the one in this range (see [The address of a scaled machine](node-scaling-machines.md#the-address-of-a-scaled-machine)).
- The host volumes (`native_app_volumes`, `custom_host_volumes`) are those of an inventory client. The install script of the machine creates the volume directories.
- With `tuning.setup_logrotate`, the log file of the agent is also the one of an inventory client.
- Consul is not set up on a scaled node. Its agent gets a `consul` block that turns the Consul integration off, so it does not advertise itself and does not join through Consul. The install script of the machine sets up `consul.dns_forwarding`.

Node scaling needs `security.tls_enabled` and `metadata.region`.

If the region has no node CA, the deployer does not write the bootstrap, and `apply` says so in a warning. Any other error of the bootstrap Variable fails the `apply` before anything is written. Examples are a node CA key that cannot be read, a failed download for the install script of `install: boot`, and a Variable over the 64 KiB that Norca takes.

```shell
norca-deployer pki issue-node-ca -c cluster.yaml --region eu
norca-deployer apply -c cluster.yaml
```

```yaml
node_scaling:
  enabled: true
  validity: 60d
  client:
    drivers: [docker, exec]
```

## inventory

`inventory` has four lists:

- `inventory.masters` has the servers, at least one.
- `inventory.clients` has the dedicated clients.
- `inventory.decommission` has the nodes to remove.
- `inventory.bastions` has the machines through which the deployer reaches the others (see below).

In place of these lists, `inventory.dir` can name a directory with the machines. The path is relative to the plan. The plans of all regions can share the directory, because each plan reads only the files of its own region and the defaults that the regions have in common. See [Inventory directory](inventory.md).

Each entry of a server or a client has these keys:

| Key | Default | Description |
| --- | --- | --- |
| `host` | | SSH address of the node. It is required and must be unique |
| `hostname` | | Name of the node, which must be unique |
| `platform` | `linux` | Platform of the node: `linux` or `windows` |
| `arch` | `amd64` | Architecture of the node: `amd64`, `arm64`, `arm` or `386` |
| `cluster_address` | | Address that the other nodes use for this node. It counts before `cluster_interface` or `cluster_network` of the node, the keys of `network` for a range or a card, and `host`, in this order. See [The address of a node](networking-and-tuning.md#the-address-of-a-node) |
| `cluster_interface` | | Exact name of the network card that has this address, for example `wg0`. The deployer reads the address from the card |
| `cluster_network` | | IPv4 range in which this address is, for example `10.8.0.0/16`. The deployer reads the address from the machine. A node has only one of `cluster_interface` and `cluster_network` |
| `datacenter` | `metadata.datacenter` | Datacenter of the node |
| `connection` | | How the deployer connects to the node, see below |
| `server_settings` | | Keys of a server, for servers only |
| `client_settings` | | Keys of a client. On a server, they also run a client on that node |
| `path_overrides` | | Paths for this node |
| `host_facts` | detected | Values in place of what the deployer detects on a Linux node, see below |
| `libvirt` | | `migration_interface` or `migration_address` (one of them) of a VM host that the `libvirt` block selects. See [libvirt on the hosts](libvirt.md#the-libvirt-block-on-a-node) |
| `storage_devices` | | The disks of this node for entries of `storage`, by the name of the entry: `vms: /dev/disk/by-id/...`. See [File systems on disks](storage.md#the-disk) |

### host_facts

Before the deployer changes anything, it connects to every node of the plan and finds out what the node is:

- the family of its operating system (`/etc/os-release`: `ID`, then `ID_LIKE`)
- its package manager
- its init system
- how commands get root

`apply` prints one line for each node (`Host: debian 12 (debian family), amd64, systemd, apt`), and the installed list keeps it. If the deployer cannot work with a node, the node fails before anything is changed on it, and the error says what the deployer found.

Set a key of `host_facts` only when the detection is wrong. The deployer takes the value as it is and prints it (`package manager none (from the plan; detected apt)`).

| Key | Values | Description |
| --- | --- | --- |
| `family` | `debian`, `rhel`, `alpine` | The family of the operating system. Ubuntu is `debian` |
| `package_manager` | `apt`, `dnf`, `apk`, `none` | The package manager. `none` is for a system without one, and `host_packages` for the node are then an error |
| `init` | `systemd`, `openrc` | The init system that runs the agent |

### decommission

This list has the nodes that `apply` takes out of the cluster and uninstalls. See [Adding and removing nodes](adding-and-removing-nodes.md).

| Key | Default | Description |
| --- | --- | --- |
| `hostname` / `host` | | The node. If it is in the installed list, one of the two keys is enough, and with a `hostname` only this name counts. A node that was installed without a `hostname` needs both keys, see [A node without a hostname](adding-and-removing-nodes.md#a-node-without-a-hostname) |
| `role` | from the installed list | Role of the node: `master` or `client`. It is required for a node that is not in the list |
| `connection` and other node keys | from the installed list | The keys of the node. They are required for a node that is not in the list. Each key that the entry sets under `connection` counts, and the others are those of the installed node. The node keys that the entry does not set (`platform`, `arch`, paths) are also those of the installed node, and `path_overrides` are joined key by key. For a node that is not in the list, they are the defaults of a node. For `bastion` and `forward_port` see [Adding and removing nodes](adding-and-removing-nodes.md#a-node-behind-a-bastion) |
| `drain_deadline` | `600` | How many seconds the allocations of a client have to move |
| `purge_data` | `false` | Also delete `data_dir`, `log_dir` and `apps_dir`. The [programs](#programs) are deleted in both cases |
| `unreachable` | `false` | Take a machine that is gone for good out of the cluster without a connection to it. The deployer uninstalls nothing and remembers the machine as removed. Without this key, a node that cannot be reached fails the `apply`. You cannot set it together with `purge_data` |

### connection

| Key | Default | Description |
| --- | --- | --- |
| `mode` | `ssh` | How the deployer reaches the node: `ssh`, or `local` for the machine of the operator itself |
| `ssh_user` | | SSH user |
| `ssh_port` | `22` | SSH port on the node, also with a `bastion` or a `forward_port`. The firewall rules of the node keep it open |
| `bastion` | | Name of the [bastion](#bastions) through which the deployer reaches the node. `""` is a direct connection, also when the defaults of an [inventory directory](inventory.md) have a bastion |
| `forward_port` | | Port of the bastion that leads to the SSH server of the node. The deployer connects to this port and does not log in to the bastion |
| `ssh_key_path` | | File of the private key (`~` is expanded). It is relative to the plan, or to the file of the [inventory directory](inventory.md#paths-and-secrets) in which it is written. With `ssh_agent`, it can be the file of a public key, which selects this key of the agent |
| `ssh_private_key` | | The private key itself. It can be an `!enc:` secret. It counts before a private key in `ssh_key_path`, which is then not used |
| `ssh_key_passphrase` | | Passphrase of the key. It can be an `!enc:` secret |
| `ssh_agent` | `false` | Sign with the keys of the [SSH agent](#ssh-agent-and-certificates) on the machine of the operator |
| `ssh_certificate_path` | | File of a [user certificate](#ssh-agent-and-certificates) (`~` is expanded), relative in the same way as `ssh_key_path`. Its key comes from `ssh_key_path`, `ssh_private_key` or the SSH agent |
| `ssh_password` | | SSH password. It can be an `!enc:` secret |
| `become` | `false` | Run the commands as root with `sudo` or `doas`. The key is for Linux only, and you do not need it if `ssh_user` is root |
| `become_method` | detected | The program for `become`: `sudo` or `doas`. The key needs `become: true`. Without this key, the deployer uses `sudo` if the node has it, and `doas` if not |
| `become_password` | | Password for sudo. It can be an `!enc:` secret. The deployer gives it to sudo on stdin, and never to the command itself. You cannot set it with `doas`, which does not read a password |
| `host_key_checking` | `tofu` | How the deployer checks the host key: `tofu`, `strict` or `off` |
| `known_hosts_file` | | Known hosts file (`~` is expanded), relative in the same way as `ssh_key_path`. With `strict`, the key of the node must be in this file or in `.norca-deployer/known_hosts`, where `tofu` records the keys. So if you change from `tofu` to `strict`, the recorded keys stay trusted until you delete their lines. `tofu` reads this file too. A `@cert-authority` line trusts the host certificates that its authority signed, and the connection then asks for the certificate. With `tofu`, a host certificate of an authority that is not in the file is trusted by its key, which is recorded as a plain key |

#### SSH agent and certificates

For the login, the deployer tries what `connection` has in this order: the certificate, the private key, the keys of the SSH agent, the password.

##### The SSH agent

An SSH agent is a program on the machine of the operator that holds private keys and signs with them. The deployer never sees such a key. If a key is on a hardware token, this is the only way to use it.

The agent is only for the logins of the deployer. It is not passed on to a node or a bastion.

In this example, the agent has the key of a token, and `ssh_key_path` names the file of its public key:

```hcl
connection {
  ssh_user     = "deploy"
  ssh_agent    = true
  ssh_key_path = "~/.ssh/token.pub"
}
```

The deployer uses the agent that the variable `SSH_AUTH_SOCK` names. On Windows, the variable can name a pipe or a Unix socket. Without the variable, the deployer uses the agent of OpenSSH there, which is the service `OpenSSH Authentication Agent`. The sockets that Git Bash and Cygwin make for their own `ssh-agent` do not work with other Windows programs. If one of them set the variable, clear it.

##### The keys that are tried

If `ssh_key_path` names the file of a public key, the deployer tries only this key of the agent, and the certificates for this key that the agent has. Without it, the deployer tries all keys of the agent in their order. If the agent does not sign with a key, the deployer goes on with the next one.

An SSH server ends the connection after some wrong keys, by default after six. So select the key if the agent has many. The error of a refused login says how many keys were tried.

If `ssh_key_path` names a private key, the deployer uses this key itself, before the keys of the agent. The private key file of a token holds no key that the deployer can use, so name the public one, as in the example.

The deployer tries certificates in the agent like the keys of the agent. They need no `ssh_certificate_path`.

##### A token that needs a touch

Such a token needs a touch for each login: for each node and each bastion, in each run of a command. The agent asks for the touches one after the other.

If the agent gives the deployer no answer for 15 seconds (10 seconds in `status`), the logins that wait for it fail. A login also fails when the agent has its question for four times as long and answers only others. The error speaks of a touch only at the login that the agent worked for. The errors of the logins behind it say that the agent still had the questions of other logins.

An SSH server also ends a login that takes too long, by default after two minutes with OpenSSH, and `apply` logs in to all nodes at the same time. So such a token is good for a few nodes. For more nodes, use a key that needs no touch, or a certificate. With [`--limit`](how-apply-works.md#change-only-some-nodes), a command logs in to fewer clients, but still to all servers.

##### Many nodes

The deployer asks the agent at most 4 questions at the same time. An agent answers one after the other, so more questions make nothing faster, and other programs use the agent too. While a login waits for its turn or for the agent, its own time limit stands still. So a token that needs half a second for each signature needs about 50 seconds for 100 nodes.

If the connection to a bastion breaks during a run, the new login asks the agent again. The nodes behind the bastion wait for this login only within their own time limits. If the agent does not answer in that time, their error names the bastion and the agent.

##### User certificates

A user certificate is a public key that an SSH CA signed. The nodes trust the CA (`TrustedUserCAKeys` in the configuration of their SSH server), so nobody copies a key to each node, and the right to log in ends by itself. Tools like Vault give out such certificates for some hours. With a CA of your own, this command makes the file `~/.ssh/deploy-cert.pub`, which is valid for eight hours:

```bash
ssh-keygen -s user_ca -I deployer -n deploy -V +8h ~/.ssh/deploy.pub
```

```hcl
connection {
  ssh_user             = "deploy"
  ssh_key_path         = "~/.ssh/deploy"
  ssh_certificate_path = "~/.ssh/deploy-cert.pub"
}
```

- Name the `ssh_user` as a principal of the certificate (`-n`). A node can also map another name to this user, for example with `AuthorizedPrincipalsFile` in the configuration of its SSH server. The deployer cannot see that, so another name gives a warning and no error.
- The certificate needs its key. A certificate without `ssh_key_path`, `ssh_private_key` or `ssh_agent` is an error of `validate`.
- The deployer does not take the file `<key>-cert.pub` by itself. You must name it in `ssh_certificate_path`.
- The deployer reads the file again for each new connection, so another tool can renew the certificate during a long run. The new certificate must be for the same key. A connection that is open stays open after the end of the certificate.
- A certificate for a [bastion](#bastions) needs the extension `permit-port-forwarding`. `ssh-keygen` sets it, unless a flag like `-O clear` takes it away.
- If a bastion refused a certificate, the deployer does not ask it again in the same run. A new certificate then needs a new run.

##### Checks before the first connection

Before `apply` and `plan` connect to a machine, they look at each login that has an agent or a certificate. They check these things:

- The files are there.
- The agent answers and has the selected key.
- The certificate is a user certificate, belongs to the key and did not end yet.

If one login fails such a check, the command ends with an error that names the node or the bastion, and nothing was changed.

[`status`](status.md) and the [check of the nodes](gitops.md#check-the-nodes) by `gitops daemon` do the same checks, but they go on after a failed one. They connect neither to a node whose login cannot work nor to a node behind a bastion whose login cannot work. They show such a node as not reached, with the reason, and read the other nodes.

With [`--limit`](how-apply-works.md#change-only-some-nodes), `apply`, `plan` and `status` look only at the logins of the selected nodes, of all servers, and of the bastions in front of them. The deployer does not check the certificates inside an agent ahead.

If the machines may refuse a certificate, the command gives a warning and goes on. These are the reasons for a warning:

- The certificate ends within 10 minutes.
- It is not valid yet. The clock of the machine of the operator can be behind, so the node decides.
- It does not name the `ssh_user`.
- It is for a bastion and does not allow port forwarding.

Each warning comes once, with the name of the first node or bastion for which it is true. If a machine then refuses the login, the error gives the reason again.

### bastions

A bastion is a machine whose SSH the deployer can reach, while it cannot reach the nodes behind it directly. Each entry of `inventory.bastions` describes one bastion. In HCL, the name is the label of the block. In YAML, it is the key `name` of a list item.

```hcl
inventory {
  bastions "us-east" {
    host              = "bastion.us-east.example.com"
    ssh_user          = "jump"
    ssh_key_path      = "~/.ssh/jump"
    host_key_checking = "strict"
    known_hosts_file  = "known_hosts"
  }

  masters {
    hostname = "us-east-server-1"
    host     = "10.1.0.11"
    connection {
      ssh_user = "deploy"
      become   = true
      bastion  = "us-east"
    }
  }
}
```

| Key | Default | Description |
| --- | --- | --- |
| `name` | | Name that `connection.bastion` of a node uses. It is required and must be unique |
| `host` | | Address of the bastion. It is required |
| `ssh_port` | `22` | SSH port of the bastion |
| `ssh_user`, `ssh_key_path`, `ssh_private_key`, `ssh_key_passphrase`, `ssh_agent`, `ssh_certificate_path`, `ssh_password` | | The login to the bastion, as in [`connection`](#connection). In an [inventory directory](inventory.md#bastions), a bastion without a login of its own takes the key, the agent and the certificate of the nodes from their defaults, but never their user or their password |
| `host_key_checking`, `known_hosts_file` | `tofu` | The check of the host key of the bastion, as in [`connection`](#connection) |

#### How a node uses a bastion

A node uses a bastion in one of two ways:

| `connection` of the node | What the deployer does |
| --- | --- |
| `bastion = "us-east"` | It logs in to the bastion and opens the connection to `host` and `ssh_port` of the node from there, as `ssh -J` does. The bastion needs a user, and a key, the SSH agent or a password. Its SSH server must allow TCP forwarding (`AllowTcpForwarding`). If the login has a certificate, the certificate must allow it too (`permit-port-forwarding`) |
| `bastion = "us-east"` and `forward_port = 2201` | It connects to port 2201 of the bastion, which leads to the node. It does not log in to the bastion, so the bastion needs only `host`. Each node has a port of its own |

- `host` stays the address of the node itself. It names the node in the output, and the other nodes use it.
- The connection to the node is encrypted from end to end. The bastion never sees the credentials of a node, and a node never sees those of the bastion.
- All nodes of a run share one session with the bastion. The deployer opens it before it changes any node. If the login fails, it is tried only once and reported once, and all nodes behind the bastion count as unreachable. If only clients or leaving nodes need the bastion, a warning says so at the start, and the servers are still set up.
- If the session breaks during a run, the commands on these nodes fail, and the error names the bastion. The next `apply` continues.
- If a node behind the bastion does not answer anymore, its commands end after two to three minutes, and the error names the node. The deployer does not cut a command that runs for long without output.
- Only the SSH connections of the deployer to the nodes go through the bastion. For the API of the cluster, [`workbook`](workbook.md) and [`gitops`](gitops.md) have `proxy` blocks.

#### What validate refuses

`validate` refuses these plans:

- a name that is not in `bastions`
- a `forward_port` without a `bastion`
- two nodes with the same port of a bastion
- a `forward_port` that is the SSH port of a node without a `bastion`, or the SSH port of a bastion
- a `bastion` with `mode: local`
- a bastion that needs a login and has no user or no credentials

A bastion with only a `host` may be a router, so its port 22 can lead to a node.

The deployer checks the [host keys](security.md#host-keys-behind-a-bastion) in both ways of using a bastion. Two regions whose nodes have the same private addresses [need a directory for each plan](multi-region.md#one-plan-per-region).

### server_settings

| Key | Default | Description |
| --- | --- | --- |
| `role` | `voter` | Role of the server in the Raft cluster: `voter`, `standby` or `observer`. A `standby` gets a vote only when a voter fails, with [`autopilot.target_voters`](#autopilot). An `observer` never votes. See [Server roles](server-roles.md) |
| `bootstrap_expect` | number of masters with the role `voter` | Number of voters with which a new cluster starts. It must equal the number of masters with the role `voter` |
| `raft_multiplier` | `1` | Multiplier of the Raft timing: `1` to `10` |
| `log_level` | `INFO` | Log level of the agent: `TRACE`, `DEBUG`, `INFO`, `WARN`, `ERROR` or `OFF`, in capital or small letters |
| `worker_shutdown_timeout` | `30s` (the agent default) | How long the server waits for its scheduling workers when it shuts down, so that the evaluations that they hold go back to the broker at once: a duration such as `45s`, or `0` for no wait. The deployer refuses a negative value. It writes the key as `worker_shutdown_timeout` of the server block |
| `extra` | | HCL that the deployer adds inside the server block (an `extra { ... }` block in HCL), after the blocks that the plan writes. If the plan has a section for a block (`backup`, `metrics_store`, `bus`, `rebalancer`, `mtls`, `keyring`, `admission`, `autoscaler`, `native_service_discovery`, `rigger.server`, `secrets.server`), the block belongs in that section. The same block in `extra` too is a second block, which the agent refuses or reads in place of the first |

### client_settings

| Key | Default | Description |
| --- | --- | --- |
| `drivers` | `[docker, exec]` | Task drivers of the client, as `driver.allowlist`. For a name that is no built-in driver of Norca (`docker`, `exec`, `exec2`, `java`, `qemu`, `raw_exec`), `validate` gives a warning. This is fine for a driver plugin |
| `enable_raw_exec` | `false` | Turn on the `raw_exec` plugin |
| `raw_exec_allowed_devices` | | Devices that `raw_exec` tasks can use, beyond the default ones and the devices of their `device` requests (cgroups v2 filters them): paths under `/dev`, for example `[/dev/fuse]` for FUSE mounts, or `["*"]`. The deployer writes the key as `allowed_devices` of the `raw_exec` plugin |
| `driver_options` | | What jobs can ask of the drivers `docker`, `exec`, `java`, `qemu` and `exec2`, such as privileged containers or devices of the node. See [Driver options](#driver-options) |
| `network_interface` | | Network card for the addresses of the allocations |
| `gc_disk_usage_threshold` | | Threshold of the garbage collection of allocations: the disk usage in percent that the client tries to keep |
| `max_kill_timeout` | `30s` (the agent default), `5m` on a node that the [`vm`](#vm) block selects | The longest `kill_timeout` that a task of the client gets: a Go duration such as `45s`. The deployer refuses a value that is no duration. It writes the key as `max_kill_timeout` of the client block. If you set it in `extra` as well, this is an error, because the agent refuses a key that the client block has twice. The stop timeout of the service with `drain_on_shutdown.force` uses this key |
| `native_app_volumes.enable_defaults` | `false` | Set up host volumes for native applications under `apps_dir` |
| `custom_host_volumes[]` | | Host volumes of your own. An entry has the keys `name`, `path` (absolute), `read_only`, `owner` and `mode` |
| `node_class` | | Class of the node, which jobs read as `${node.class}` |
| `node_pool` | `default` | Node pool of the node. `libvirt`, `vm` and `storage` can [select nodes by it](node-labels-and-pools.md#select-nodes-by-their-pool) |
| `meta` | | Labels of the node, which jobs read as `${meta.<key>}` |
| `host_networks[]` | | Host networks. An entry has the keys `name`, `interface` or `cidr`, and `reserved_ports` |
| `reserved` | | Resources that the client keeps free for the node: `cpu`, `memory`, `disk`, `reserved_ports` |
| `drain_on_shutdown` | | Drain of the node when its service stops with SIGINT. A restart by the deployer does not drain the node. The keys are `deadline` (default 1h, `"0"` for no limit), `force` and `ignore_system_jobs`. The block also sets `leave_on_interrupt` and the stop timeout of the service. You cannot set it on a master, and it has no effect on Windows. See [Draining on shutdown](node-labels-and-pools.md#draining-on-shutdown) |
| `alloc_migrate.mode` | `auto` (the agent default) | How the client takes the `ephemeral_disk { migrate = true }` data of an allocation that migrates: `auto`, `direct` or `relay`. With `direct`, the data comes only from the client of the previous node, in the same datacenter. With `relay`, it comes through the servers. The deployer writes the key as `client { alloc_migrate { mode } }`, only when it is set |
| `native_service_discovery.default_healthy_only` | `false` (Norca) | Return only healthy instances to the service lookups of the workloads of the client, unless a lookup asks otherwise |
| `usage.enabled` | `true` (Norca) | Report the usage of the task groups of the client and of its host on the system bus |
| `usage.app_metrics` | `true` (Norca) | Read the metrics endpoints of the allocations of the client (the `metrics` block of a job) |
| `usage.app_scrape_timeout` | `2s` (Norca) | How long one read of a metrics endpoint can take: a positive Go duration |
| `bus.enabled` | `true` (Norca) | Let the client use the system bus of the servers |
| `dns` | | The built-in DNS server of the client. The keys are `enabled`, `bind` (`host:port`, default `127.0.0.1:8600`), `domain` (`norca`), `consul_compat`, `recursors`, `ttl` (`5s`) and `namespaces` (`[default]`). See [Client blocks of Norca](#client-blocks-of-norca) |
| `extra` | | HCL that the deployer adds inside the client block (an `extra { ... }` block in HCL), after the blocks that the plan writes. A block of the keys above belongs in its key, not in `extra`. The deployer refuses `options` in it, because it writes the `options` of the client itself, and the agent does not start with two |
| `cni_subnet`, `cni_plugins` | | Reserved. The deployer does not support them yet and does not apply them. So `validate` refuses a plan that sets one of them in `client_settings`, `client_defaults` or `node_scaling.client` |

`client_defaults` takes the same keys. See [Node labels, pools and resources](node-labels-and-pools.md).

#### Client blocks of Norca

`native_service_discovery`, `usage`, `bus` and `dns` become blocks of the same names in the client block of `norca.hcl`. The deployer writes them on every node that runs a client, and on the machines of the node scaling operator (`node_scaling.client`).

If a node sets one of these blocks, it takes the whole block in place of the one of `client_defaults`. In an [inventory directory](inventory.md#which-value-counts), the blocks are joined key by key instead. For a block without a key, the deployer writes nothing, and the defaults of Norca apply.

The deployer checks the `dns` keys as Norca checks them:

- `bind` is `host:port`.
- `domain` is a DNS name.
- `ttl` is a Go duration that is not negative.
- `namespaces` has names or glob patterns, and the first one is a name.
- You cannot set `consul_compat` together with the domain `consul`.

The `token` of the `dns` block is not a key of the plan. Without it, the DNS server reads the catalog with the identity of the node itself.

See the [`client` block](https://bacanoo-io.github.io/norca-doc/docs/configuration/client) and the [`dns` block](https://bacanoo-io.github.io/norca-doc/docs/configuration/dns) of Norca.

```yaml
client_defaults:
  native_service_discovery:
    default_healthy_only: true
  usage:
    app_scrape_timeout: 3s
  dns:
    enabled: true
    recursors: [1.1.1.1]
```

#### Driver options

By default, Norca refuses what gives a job power over the node on which it runs. `driver_options` says what the jobs of a client can ask for, with one block for each driver. `docker`, `exec`, `java` and `qemu` become the `plugin` block of the driver in `norca.hcl`.

These permissions are for every job that can be placed on the node. So give them to the clients of a node pool of their own, whose jobs you trust, and not in `client_defaults`.

| Key | Default of Norca | What it gives a job |
| --- | --- | --- |
| `docker.allow_privileged` | `false` | Power over the whole node: privileged containers, the namespaces of the node and of other allocations, every device, and containers without their protections (`seccomp`, AppArmor) |
| `docker.allow_devices` | `[]` | The listed devices of the node. An entry is the absolute path of a device, or of a directory for all devices in it. It cannot be a pattern, and it cannot have a `:` with a path in the container or with permissions. A disk gives a job all data on it, and `/dev` gives as much as `allow_privileged` |
| `docker.allow_seccomp_profiles` | `[]` | Containers with the listed seccomp profiles. Such a profile can allow system calls that the profile of Docker refuses, up to all of them, and nothing checks what a profile allows. An entry is the absolute path of one file on the node, without patterns, and a job names the same path (`seccomp=/etc/norca/seccomp/web.json`). The file and the directories above it must belong to root, with no link among them, and nobody else may write to them. The deployer does not put the file there. Use a [script](host-packages-and-scripts.md) or the image of the machine for that |
| `docker.allow_credential_specs` | `[]` | On Windows, containers with the listed credential specs, and with each spec the domain account that it names. The job can reach what that account can reach in the domain. An entry is the value that a job gives after `credentialspec=`: `file://web.json` for a file in the `CredentialSpecs` directory of Docker, `registry://web` for a value of the registry. It cannot be a pattern. The deployer does not put the specs there. A job can bring a spec of its own (`raw://`) only with `allow_privileged` |
| `docker.allow_caps` | the default capabilities of a container | The Linux capabilities that a container can have. `sys_admin`, `sys_module`, `sys_ptrace` or `all` give power over the node |
| `docker.allow_runtimes` | `[runc, nvidia]` | The runtimes of the Docker daemon that a job can name in `runtime`. A runtime runs as root on the node, and one that isolates less than `runc` gives a job that much more. The list takes the place of the default, so a task with a GPU needs the GPU runtime (`nvidia`) in it |
| `docker.allow_log_drivers` | every log driver | A limit, not a permission: the log drivers of Docker that a job can choose in `logging`, such as `json-file`. The Docker daemon itself, as root, connects to the place that the options of a driver name. Without the list, a job can choose every driver. With it, `logging` with options needs the `type` too |
| `docker.verify_image_access` | `false` | A limit, not a permission: with `true`, each start of a task asks the registry whether the credentials of the task can have the image. If the task has no credentials, those of the node (`docker.auth`) count. Without this key, a job can run every image that another job pulled to the node, also a private one. With it, a task does not start while the registry cannot be reached, and it does not start with an image that is given by its ID |
| `docker.auth.config_file`, `docker.auth.helper` | none | Every image that these credentials can pull, for the tasks that give no `auth` of their own. These are also images to which the author of the job has no access. See [Registry credentials](#registry-credentials) |
| `docker.volumes.enabled` | `false` | Every file of the node: a job can mount any path into its container and write there |
| `exec.allow_caps`, `java.allow_caps` | the default capabilities of the driver | The Linux capabilities that a task can ask for with `cap_add`, as for `docker` |
| `exec.allow_host_pid_mode`, `java.allow_host_pid_mode` | `false` | The processes of the node: a task with `pid_mode = "host"` sees them all, with their arguments, and can signal those of its user. With it, a task of `root` still reaches much of the node. So allow the two together only to jobs that you trust as the node itself |
| `exec.allow_host_ipc_mode`, `java.allow_host_ipc_mode` | `false` | The shared memory and the semaphores of the node: a task with `ipc_mode = "host"` can read and change those that its user can |
| `qemu.image_paths` | none | The images in these directories, and in the directories below them, beside those in the allocation. An entry is an absolute path, without patterns. With this key, each task has to name the `format` of its image (`raw`, `vdi`, `vhdx` or `vpc`), and QEMU gets no environment variables of the job. A task with `args` is then refused, unless `args_allowlist` is set too |
| `qemu.args_allowlist` | every argument | A limit, not a permission: the options of QEMU that a job can give in `args`, such as `-smp`. Without this key, a job can give QEMU any option, and so any file or device that QEMU can open |
| `exec2.allow_root` | `false` | Tasks with `user = "root"`. The sandbox stays, but the files that it opens to a task are open with the rights of root |

- The deployer does not write a key that is not set, and the default of Norca then applies. An empty list is another value than no key. With `allow_caps: []`, there are no capabilities at all. With `allow_runtimes: []`, a job can name no runtime and gets the default one of the daemon, so a task with a GPU does not start. The deployer refuses `args_allowlist: []` and `allow_log_drivers: []`, because Norca reads an empty list there as "every one".
- If a node sets the block of a driver, it takes that whole block in place of the one of `client_defaults`, and the other drivers keep theirs. So a node refuses what the defaults allow with `allow_privileged: false`, or with an empty block (`docker: {}`), and it gets no permission that its own block does not name. The same is true for a limit: a `qemu` block of the node without `args_allowlist` allows every argument again, and a `docker` block without `allow_log_drivers` allows every log driver. In an [inventory directory](inventory.md#which-value-counts), the blocks are joined key by key instead, so a node refuses there with the key itself (`allow_privileged: false`).
- `validate` checks paths and the names of capabilities, because an agent does not start with a plugin configuration that is wrong. `net_raw`, `NET_RAW` and `CAP_NET_RAW` are the same name. `validate` cannot check the kernel. If the kernel of a node does not know a capability in `allow_caps` of `exec` or `java`, the agent of the node does not start.
- If a driver is not in `drivers`, the deployer does not write its options, and `validate` warns about them. On Windows, the deployer does not write `allow_devices` and `allow_seccomp_profiles`, and on Linux it does not write `allow_credential_specs`. These also give a warning.
- The deployer writes `exec2.allow_root` as the client option `user.checked_drivers`, without `exec2` in it.

```yaml
inventory:
  clients:
    - host: 10.0.1.20
      client_settings:
        node_pool: devices
        drivers: [docker, exec]
        driver_options:
          docker:
            allow_devices: [/dev/ttyUSB0, /dev/snd]
            volumes: {enabled: true}
          exec:
            allow_caps: [net_bind_service, net_raw]
```

##### Registry credentials

`docker.auth` has the credentials with which the Docker driver of a node pulls the images of private registries. Use an account that can only pull, and only what every job of the node may have, because `verify_image_access` does not keep a job from the images that these credentials can pull.

```yaml
client_defaults:
  driver_options:
    docker:
      auth: {config_file: keys/docker.json.enc}
```

```bash
# A config.json with the credentials in it, in a directory of its own.
docker --config ./docker-pull login registry.example.com
norca-deployer secret encrypt --file docker-pull/config.json > keys/docker.json.enc
```

- `config_file` is a local file (relative to the plan) in the form of the `config.json` of Docker. It can be encrypted with the master key (`!enc:`). `apply` reads it on the machine of the operator and checks it before it changes a node. Then it uploads the file as `docker-auth.json` into the TLS directory of the nodes whose client runs Docker, readable only for root. `norca.hcl` has only the path of the file. If the keys of a node do not name such a file anymore, `apply` deletes the uploaded one after the agent runs with the new configuration.
- The driver reads the file for each image that it pulls, so an `apply` with new credentials does not restart the agent.
- Look into the file before you use it. If Docker keeps its credentials in a store of the desktop, `config.json` has only the name of that store in `credsStore`, and the node then needs the program of the store. `credHelpers` and `credsStore` name helpers that must be on the node.
- `helper` is the name of a credential helper on the node: `ecr-login` for the program `docker-credential-ecr-login`, which must be in the `PATH` of the agent. It runs as root. The deployer does not install it. With both keys, the driver asks the helper for the registries for which the file has no credentials.
- The machines of the node scaling operator get no file of the plan. So the deployer does not write `config_file` for them, and `validate` warns. Give `node_scaling.client` a `docker` block of its own, with the `helper` of an image that has one.

### node_pools[]

| Key | Description |
| --- | --- |
| `name` | Name of the pool. It cannot be `all` or `default`, because Norca does not let its own pools change |
| `description` | Description of the pool |
| `meta` | Meta of the pool |

`validate` warns about each pool, because it belongs in `shared/node-pools/<name>.pool.hcl` of a [workbook](workbook.md#next-to-a-node-plan). The first run of the workbook takes the pool over with `--adopt` (for the `workbook` block of the plan, with `apply --adopt`).
