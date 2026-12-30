# Configuration Reference

A plan describes one region. It is a YAML (`.yaml`, `.yml`) or HCL (`.hcl`) file; both use the same keys. Relative paths in the plan (keys, `.deb` files, scripts, CA files, token files) are resolved against the directory of the plan.

Complete examples: [single-node.yaml](../examples/nodes/single-node.yaml), [cluster.yaml](../examples/nodes/cluster.yaml) and their [HCL versions](../examples).

## YAML and HCL

| YAML | HCL |
| --- | --- |
| `metadata:` with nested keys | `metadata { ... }` block |
| `masters:` list of objects | one `masters { ... }` block per entry |
| `drivers: [docker, exec]` | `drivers = ["docker", "exec"]` |
| `env: {A: "1"}` | `env { A = "1" }` |
| `inline: \|` block text | `inline = <<EOT ... EOT` heredoc |
| `extra: \|` text of a content key | `extra { ... }` block, or `extra = <<EOT ... EOT` |

An unknown key, a block repeated where only one is allowed, and an attribute given twice in one block (`tls_enabled = true`, then `tls_enabled = false`) are errors. A YAML plan is one document: a second one (after `---`) is an error.

## Content and reference keys

A key whose value is a text in a language of its own (the `stack.hcl` of a Rigger stack, settings of the agent, the rules of an ACL policy) has the plain name. A key that names a file or a directory ends in `_file` or `_dir`.

| Content | Reference | Text |
| --- | --- | --- |
| `rigger.stack` | `rigger.stack_dir` | A `stack.hcl` (a directory: `stack.hcl`, own modules, lock file) |
| `security.acl.policies[].rules` | `security.acl.policies[].rules_file` | An ACL policy |
| `server_settings.extra`, `client_settings.extra`, `client_defaults.extra`, `node_scaling.client.extra` | | HCL inside the server or client block of `norca.hcl` |

The scripts keep `inline` and `path`, as in Terraform and Packer.

In YAML and JSON the content is a string (`stack: |`). In an HCL plan it is a string, usually a heredoc, or a block of the key, whose body is the text:

```hcl
server_settings {
  extra {
    heartbeat_grace = "60s"   # the clients' RPC timeout is about 30s
  }
}
```

The body of the block is taken as it is written, one level of indentation less: comments, heredocs, `${...}`, `$${...}` and `%{...}` stay unchanged. The key given as a block and as `key = ...`, a block given twice, a block with labels and an empty block are errors that name the plan file and the line. A block needs the whole plan to be HCL2 syntax; HCL v1 accepts a few things HCL2 does not, such as a shell `${VAR:-default}` in a script written in the plan. Such a plan still loads, but its blocks of text are refused with the place HCL2 stops at; write the text as a heredoc string there.

## Top level

| Key | Default | Description |
| --- | --- | --- |
| `version` | `norca.io/v1alpha1` | Plan format version |
| `kind` | `DeploymentPlan` | Document kind |
| `metadata` | | Cluster name, region, datacenter |
| `variables` | | Values of your own, which the plan uses as `"${var.name}"` |
| `release` | | Norca binary to install |
| `cni` | | CNI plugins |
| `upgrade` | | Rolling restart settings |
| `paths` | | Directory layout per platform |
| `tuning` | | Kernel, firewall, service limits |
| `network` | | Addresses and ports |
| `security` | | TLS, gossip, PKI, ACLs |
| `backup` | | Built-in server backups |
| `autopilot` | | The target number of voters and the failover times of standby servers |
| `metrics_store` | | Retentions and disk caps of the metrics history of the servers |
| `bus` | | Settings of the system bus of the servers |
| `rebalancer` | | The rebalancer of the leader: drains the nodes of fragmented pools |
| `mtls` | | The certificate authority of native mTLS on the servers: its trust domain and the lifetimes of its certificates |
| `keyring` | | The seal of the keyring of the servers |
| `admission` | | Admission webhooks the servers call before they accept a job or a Variable |
| `autoscaler` | | The built-in autoscaler of the servers and its node scaling |
| `native_service_discovery` | | The default overflow fraction of topology-aware routing on the servers |
| `consul` | | A Consul agent on every node; without it the agents do not use Consul |
| `host_packages` | | Packages of the Linux nodes, one block per package manager (`apt`, `dnf`, `apk`) |
| `libvirt` | | libvirt, QEMU and KVM on the VM hosts, and live migration between them over TLS |
| `hosts` | | Names in `/etc/hosts` of the Linux nodes: the servers and hosts of your own |
| `programs` | | Programs that are one file, placed on the nodes: downloaded by the deployer, or local files |
| `scripts` | | Scripts run on the nodes (bash or sh on Linux, PowerShell on Windows) |
| `client_defaults` | | Client settings merged into every node that runs a client |
| `node_pools` | | Node pool descriptions |
| `namespaces` | | Namespaces created after the cluster is up; `norca-system` is always created |
| `node_scaling` | | The bootstrap and the network ranges for the node scaling operator |
| `secrets` | | Secrets and Variables written after the cluster is up |
| `rigger` | | A Rigger stack applied after the cluster is up; `rigger.gitops` holds GitOps bindings |
| `gitops` | | GitOps bindings, the same as `rigger.gitops` |
| `workbook` | | A workbook of `norca-deployer workbook` applied as the last stage, after the `rigger` section |
| `inventory` | | Servers and clients |

## metadata

| Key | Default | Description |
| --- | --- | --- |
| `name` | `norca-cluster` | Cluster name; the CN of a generated CA |
| `region` | `global` | Region of every node in the plan: letters, digits, `_`, `.` and `-` (not first). With `security.region_links` only letters, digits and `-`, not first or last, at most 63 characters |
| `datacenter` | `dc1` | Default datacenter; `inventory.*.datacenter` overrides it. Letters, digits, `_`, `.` and `-` (not first) |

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

- **A variable** is a text, a number, `true`, `false`, or a list of these. Its name has letters, digits, `_` and `-`, and begins with a letter or `_`.
- **The quotes belong to the reference** in every format, also for a number.
- **A text that is only a reference** takes the value with its type. So it can stand for a number, or for a whole list. A list cannot be an item of another list.
- **In a longer text**, such as `"${var.zone}-server-1"`, the value must be a text or a number. A number stays as it is written: `0755` gives `0755`.
- **A variable holds a plain value.** It cannot use another variable. There are no expressions and no functions, and no value comes from the environment or from the command line.
- **`$${var.name}` gives the text `${var.name}`.** Every other `${...}` stays as it is, for example `${region}`, or `${HOME}` in a script.

A reference to a variable that the plan does not have is an error, which lists the names that it has. A value that does not fit the key is an error too. `norca-deployer validate` warns about a variable that nothing uses.

Whichever node [`--limit`](how-apply-works.md#change-only-some-nodes) selects, the variables are replaced in the whole plan. So a wrong reference at a node that you did not select is an error too, and a value of `--limit` can be a name that comes from a variable.

In all places together, the variables can give a plan and the files of its inventory 300,000 items of lists and 16 MiB of text, which is 29 items for each node of a region with 10,000 nodes. A plan above that does not load.

### Where references work

They work in the values of the plan and in the files of its [inventory directory](inventory.md#variables), which use the variables of the plan. They do not work in these places:

| Place | What to do there |
| --- | --- |
| The [content keys](#content-and-reference-keys) `rigger.stack`, `extra` and `rules` | `${var.name}` stays as it is, because the text is in a language of its own: in a stack, `var.` is a word of Rigger. For a stack, use `stack_dir` with `rigger.vars`. In `extra` and `rules`, write the value itself |
| The files that the plan names: scripts, policies, stacks and values files | Give a script a value with `env`, and the stack of `stack_dir` with `rigger.vars` |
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

A variable can hold an `!enc:` value, which needs quotes in YAML. It stays encrypted until the key with the reference is read. Use such a variable only alone, as `"${var.name}"`: in a longer text it is an error, because the deployer reads `!enc:` only at the beginning of a value. Some texts have to keep the encrypted value, for example a script that writes a file for a program with a key of its own. Write the encrypted value itself into such a text, and not a reference. The error is the same for `!file:`, `!generate:`, `!nkey-seed:`, `!nkey-public:` and `!env:`. The `@path` of a secret item names a file only alone too, but there is no error, because `@` is also an ordinary character. A script gets an encrypted value with `env`. A secret without encryption is hidden in the outputs of the deployer where the key that uses it is a secret.

An error about the syntax of a plan, about a key or about a variable names the place and the reason, and shows no value. A forgotten colon or line can put a value into another text, so an error does not show these texts:

- a name with characters other than letters, digits, `_`, `-`, `.` and `/`, also where the name is a value, such as the `phase` of a script
- a name in braces without a value in YAML, such as `abc` in `{user: root, abc}`
- a URL that can have a login in it

A rule that refuses another ordinary value, such as a CIDR with a mistake, shows this value.

## release

| Key | Default | Description |
| --- | --- | --- |
| `version` | `v0.1.0` | Release tag with its `v` (`v1.2.3`) for `official` and `custom-url` |
| `source` | `official` | `official`: GitHub release archive verified with `SHA256SUMS` (Alpine nodes get the `_musl` archive). `custom-url`: same layout under `download_base_url`. `local-path`: binary or archive from the operator machine. `host-package`: the binary comes from a package installed by `host_packages` (apt, dnf or apk) |
| `download_base_url` | GitHub releases of Norca (`official`) | Base URL for `official` / `custom-url`; required for `custom-url`. A download, and the binary in it, can have 1 GiB at most |
| `local_binary_path` | | File for `local-path`: a binary or a `.tar.gz` / `.zip` archive; `{os}` and `{arch}` are replaced, and `{musl}` is `_musl` for an Alpine node and empty for the others (`norca_{os}_{arch}{musl}`) |
| `checksum_sha256` | | Optional digest the artifact must match. It is the digest of one file, so it is valid only while the plan needs one file: the archive of one platform, or with `local-path` one local file that several platforms share (a static build for glibc and Alpine nodes). A second file (nodes of another architecture, Alpine nodes next to others, an install script with a glibc and an Alpine family) is an error that names `checksums_sha256`. Not together with `checksums_sha256` |
| `checksums_sha256` | | Optional digest per platform, keyed by the platform part of the archive names: `linux_amd64`, `linux_arm64`, `linux_amd64_musl` (the Alpine build), `windows_amd64`, ... A platform without an entry is checked as without any digest: with the `SHA256SUMS` of the release (with `local-path`, not at all) |
| `package` | `norca` | Package name for `host-package`; it must be installed on every node |

## cni

| Key | Default | Description |
| --- | --- | --- |
| `install` | `true` | Install the CNI reference plugins on Linux nodes that run a client |
| `version` | `v1.9.1` | Plugins release, with its `v` |
| `source` | `official` | `official`, `custom-url` or `local-path` |
| `download_base_url` | GitHub releases of containernetworking/plugins (`official`) | For `official` / `custom-url`; required for `custom-url`. A download can have 1 GiB at most |
| `local_archive_path` | | Archive for `local-path`; `{arch}` is replaced |
| `checksum_sha256` | | Optional digest of the archive; valid only while the plan needs the archive of one architecture, as `release.checksum_sha256` |
| `checksums_sha256` | | Optional digest per architecture: `linux_amd64`, `linux_arm64`, ... (no `_musl`: the plugins serve every C library). A missing one is checked with the `.sha256` file next to the archive. Not together with `checksum_sha256` |

## upgrade

| Key | Default | Description |
| --- | --- | --- |
| `max_parallel_clients` | `1` | Clients restarted at the same time |
| `health_timeout` | `180` | Seconds a restarted agent has to become healthy |

## paths

`paths.linux` and `paths.windows` take `bin_dir`, `config_dir`, `data_dir`, `log_dir`, `tls_dir`, `cni_bin_dir`, `cni_config_dir`, `apps_dir` and `programs_dir`. The defaults are listed in [Networking and tuning](networking-and-tuning.md#paths-and-volumes). A node can override them with `path_overrides`.

## tuning

| Key | Default | Description |
| --- | --- | --- |
| `apply_sysctl` | `false` | Kernel modules and sysctl parameters (Linux) |
| `apply_firewall_rules` | `false` | Open the agent ports (Linux nodes; Windows is not managed) |
| `open_ephemeral_ports` | `false` | Also open 20000-32000 on nodes running a client |
| `firewall.cluster_cidrs` | any | Sources for RPC and Serf (the node network) |
| `firewall.api_cidrs` | any | Sources for the HTTP API and UI |
| `firewall.leafnode_cidrs` | `api_cidrs` | Sources of the leaf nodes of the system bus (with `bus.leafnodes`) |
| `firewall.ephemeral_cidrs` | `cluster_cidrs` | Sources for the allocation ports |
| `firewall.default_deny` | `false` | Deny other incoming traffic (the nftables table of the deployer, or ufw turned on); SSH stays open |
| `firewall.migrate_cidrs` | the clients of the datacenter | Per datacenter (a key must be a datacenter of the plan): sources of the direct migration port (`network.ports.alloc_migrate`) of its clients |
| `firewall.extra_ports[]` | | Static workload ports: `port`, `proto`, `cidrs`, `roles` |
| `setup_logrotate` | `false` | Agent log file in `log_dir` with rotation |
| `windows_long_paths` | `false` | `LongPathsEnabled` and execution policy on Windows |
| `file_descriptor_limit` | `65536` | `LimitNOFILE` of the systemd unit |
| `cni_mtu_mode` | `auto` | Reserved; not applied yet |

See [Networking and tuning](networking-and-tuning.md#firewall) for the firewall rules.

## network

| Key | Default | Description |
| --- | --- | --- |
| `bind_address` | | Listen address: an IP address or a go-sockaddr template (`{{ GetPrivateIP }}`); empty: the address of each node in the cluster; HTTP also listens on `127.0.0.1` unless the address is a wildcard or `127.0.0.1` |
| `dynamic_ports.min` / `dynamic_ports.max` | 20000 / 32000 | Allocation port range; the firewall opens the same range. It must not hold a port of the agent (`network.ports`) |
| `ports.http` / `ports.rpc` / `ports.serf` | `4646` / `4647` / `4648` | Agent ports |
| `ports.bus` / `ports.bus_cluster` | `4649` / `4650` | Ports of the system bus of the servers (NATS embedded in Norca): consumers, and the routes between the servers |
| `ports.bus_leafnode` | `4652` | Port of the leaf nodes of the system bus, written and opened with `bus.leafnodes` |
| `ports.alloc_migrate` | `4651` | Port of the direct migration of allocation data between the clients of a datacenter (`client.alloc_migrate.port`, written when not 4651); opened between the clients of one datacenter only, see [Networking and tuning](networking-and-tuning.md#firewall) |
| `cluster_network` | | The IPv4 range of the cluster network, for example `10.8.0.0/16`: the address of each node is the one of the machine in this range. For nodes without `cluster_address`, `cluster_interface` and `cluster_network` of their own, and for the machines of the node scaling operator. Not beside the keys for a card below; see [The address of a node](networking-and-tuning.md#the-address-of-a-node) |
| `interface_prefix` | | The address of each node in the cluster is on the first interface whose name starts with this. For nodes without `cluster_address`, `cluster_interface` and `cluster_network`; see [The address of a node](networking-and-tuning.md#the-address-of-a-node) |
| `interface_suffix` | | Same, matching the end of the name |
| `vpn.enabled` | `false` | Use the interface settings below in the same way, when neither of the two above is set |
| `vpn.interface_name` | | Exact interface name (e.g. `wg0`) |
| `vpn.interface_prefix` / `vpn.interface_suffix` | | Interface name match |
| `advertise_mode`, `vpn.cidr_filter`, `vpn.fallback_to_default` | | Reserved; not applied yet |

## security

| Key | Default | Description |
| --- | --- | --- |
| `tls_enabled` | `false` | mTLS for HTTP and RPC |
| `verify_server_hostname` | `true` | Check the role names of the RPC certificates (`server.<region>.norca`, `client.<region>.norca`); `false` accepts any certificate of the cluster CA as a server's |
| `verify_https_client` | `false` | Require client certificates on the HTTP API; issues `certs/cli.pem` |
| `gossip_encryption_key` | | `AUTO_GENERATE`, a base64 key (16/24/32 bytes), an `!enc:` secret, or empty |
| `pki.ca_cert_path`, `pki.ca_key_path` | | Use an existing CA; set both or neither |
| `pki.generate_worker_pool_cert` | `false` | Issue `certs/client-pool.pem` |
| `pki.server_additional_dns_sans` | | Extra DNS names in server certificates |
| `pki.server_additional_ip_sans` | | Extra IP addresses in server certificates |
| `pki.spiffe.enabled` | `false` | SPIFFE IDs (URI SANs) in all certificates |
| `pki.spiffe.trust_domain` | `<metadata.name>.norca` | SPIFFE trust domain |
| `pki.distrusted_ca_files` | | PEM files of CA certificates the servers no longer trust (a node CA whose key was lost); see [security](security.md#shutting-out-a-node-ca) |
| `acl.enabled` | `false` | Enable ACLs |
| `acl.auto_bootstrap` | `false` | Bootstrap once and store the token |
| `acl.management_token_output` | `.norca-deployer/management-token-<region>` | Token file (the region is `metadata.region`) |
| `acl.policies[]` | | `name`, `description`, `rules` (the policy; a block in HCL) or `rules_file`, `job` (`namespace`, `job_id`, `group`, `task`); see [ACL policies](secrets-and-policies.md#acl-policies). `validate` warns about each one: it belongs in `shared/acl/policies/<name>.acl.hcl` of a [workbook](workbook.md#next-to-a-node-plan) |
| `auto_generate_certificates` | | Reserved; certificates are always generated when TLS is on |
| `region_links.ca` | | The link CA of region links: `AUTO_GENERATE` (`apply` creates the link root once in `ca_dir`), or `"<certificate>,<key>"`, the files of an existing link root (relative to the plan; the key may be encrypted with the master key) |
| `region_links.ca_dir` | | With `AUTO_GENERATE`: the directory of the link root (`link-root.pem`, `link-root.key`, and during a rotation `link-root-next.pem`, `link-root-next.key` and `link-rotation.json`), relative to the plan. The plans of every region name the same directory |
| `region_links.rotate_root_percent_left` | a third | With `AUTO_GENERATE`: the percent of the lifetime of the link root left (1 to 99) when `apply` or `gitops daemon` prepares the next root ([Rotating the link root](multi-region.md#rotating-the-link-root)) |
| `region_links.activation_delay` | `720h` | With `AUTO_GENERATE`: how long after its preparation the next link root becomes the root (a Go duration). Every region must be applied, or run its daemon, within it |
| `region_links.previous_root_grace` | `1h` | With `AUTO_GENERATE`: added to the 24 hours a link certificate lasts at most, after the switch, before the previous root leaves the link bundles (a Go duration) |

See [Security](security.md) and, for `region_links`, [Region links](multi-region.md#region-links).

## autopilot

The standby part of the autopilot configuration of the region. It goes into the `autopilot` block of `norca.hcl` on the servers, which a new cluster bootstraps with, and after the cluster is up into the autopilot configuration of the running cluster: the keys that differ are written, the other fields keep their values. See [Server roles](server-roles.md).

| Key | Default | Description |
| --- | --- | --- |
| `target_voters` | | Voters autopilot keeps by promoting a standby: `1`, `3`, `5` or `7`, at most the masters with the role `voter` or `standby`. Without it a standby is never promoted |
| `standby_failover_after` | `1m` (Norca) | How long a voter is unhealthy before a standby takes its vote |
| `standby_cooldown` | `5m` (Norca) | The least time between two changes of a standby's vote |

A plan whose `workbook` has an autopilot file (`operator/<name>.autopilot.hcl`) cannot have this section: the configuration has one owner.

## backup

Built-in snapshots of the server state, written to the server block of `norca.hcl`.

| Key | Description |
| --- | --- |
| `enabled` | Turn backups on |
| `schedule` | Cron expression (UTC), checked as Norca parses it |
| `prefer_observer` | The leader asks an observer server (`server_settings.role: observer`) to take the backups; the leader takes them when no observer can. A `directory` destination must then be shared storage on every server |
| `destination.name` | Destination name (required) |
| `destination.type` | `s3` (default) or `directory` |
| `destination.endpoint`, `bucket`, `prefix`, `force_path_style` | S3 settings; `bucket` is required for `s3` |
| `destination.path` | Absolute directory on the servers for `directory`; refused for `s3` |
| `encryption.recipients` | age recipients; at least one (Norca encrypts every backup) |
| `signing.key_file` | Local PEM file (relative to the plan) of the private key that signs every backup; the file may be encrypted with the master key (`!enc:`). See [Signed backups](#signed-backups) |
| `signing.trusted_keys` | Local PEM files (relative to the plan) with public keys. A backup that the servers have no record of is restored only when one of these keys signed it |
| `retention.keep_hourly`, `keep_daily`, `keep_weekly`, `keep_monthly` | Snapshots to keep |

### Signed backups

A backup is encrypted for its recipients, but their keys are public: who can write to the destination can put a backup of their own there. With `signing.key_file` the servers sign each backup, and with `signing.trusted_keys` they refuse a backup without a record in the region, as in a cluster that is set up again, unless one of the keys signed it. Give the public key of `key_file` in `trusted_keys` too: the servers trust only the keys of the list.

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

- `apply` reads the files on the machine of the deployer and checks them before it changes a node. The private key is uploaded to every server as `backup-signing-key.pem` in the TLS directory, readable for root only, and removed when the plan has none any more. The public keys go into `norca.hcl`. A change restarts the servers one by one, as every change of their configuration.
- The key is one in PEM, ECDSA, Ed25519 or RSA with at least 2048 bits (PKCS#8 or SEC 1), or one of `norca rigger key generate`. A key with a password is refused: every server would need the password next to the key, where it protects nothing. The master key protects the file on your side.
- Who has the private key can write backups that the servers trust. Keep it away from the credentials of the destination.
- To replace a key, add the public key of the new one to `trusted_keys` and keep the old one there as long as backups that it signed may be restored.
- The deployer does not restore backups. `norca operator backup restore-bootstrap`, which builds a new cluster from one, takes a file with the public keys as `-trusted-keys`.

## metrics_store

The metrics store of the servers: the history of the task group usage, the cluster capacity, the scheduler and the custom objects that every server keeps in its data directory, and in a second store with its own retention and disk cap the host metrics: the host statistics of the clients (`norca.node.*`), the Raft log and the RPC of the servers (`norca.server.*`) and their system bus (`norca.bus.*`). The deployer writes the same `metrics_store` block into the server block of `norca.hcl` on every server, so that the servers keep the same history. Without this section, or with no key set, no block is written and the defaults of Norca apply.

| Key | Default | Description |
| --- | --- | --- |
| `retention` | `30d` | How long the history is kept: `1h` to `30d` (`720h`), as a duration (`168h`) or in days (`7d`) |
| `max_disk_size` | `4GiB` | Disk cap of the store on each server (`512MiB`, `4GiB`); above it the oldest points go first, before their retention |
| `host_retention` | `7d` | How long the host metrics are kept, in the range and form of `retention` |
| `host_max_disk_size` | `1GiB` | Disk cap of the store of the host metrics on each server |

The plan is checked like Norca checks the block: a retention outside the range or a size that is not one is an error. A changed value is a changed configuration: `apply` restarts the servers one by one ([How apply works](how-apply-works.md)). Norca itself also applies all four values on a configuration reload (`SIGHUP`) without a restart. See the [`metrics_store` block](https://bacanoo-io.github.io/norca-doc/docs/configuration/metrics_store) of Norca.

```yaml
metrics_store:
  retention: 14d
  max_disk_size: 4GiB
  host_retention: 7d
  host_max_disk_size: 1GiB
```

## bus

Settings of the system bus of the servers (the embedded NATS). The deployer writes the same `bus` block into the server block of `norca.hcl` on every server. Without this section, or with no key set, no block is written and the defaults of Norca apply.

| Key | Default | Description |
| --- | --- | --- |
| `consul_kv_max_bytes` | `256MiB` | Size limit of the bucket of the Consul KV of the Consul-compatible API on the bus (`512MiB`, `1GiB`). A write beyond it fails; no key is dropped |
| `leafnodes` | `false` | Turn on the leaf node listener of the servers (`ports.bus_leafnode`, 4652): NATS servers outside the cluster attach with an ACL token whose `cdc` rule has `leaf = true` and read the changes of the region, one way ([change data capture](https://bacanoo-io.github.io/norca-doc/docs/features/change-data-capture/#through-a-leaf-node)). With `apply_firewall_rules` the servers open the port to `firewall.leafnode_cidrs` (default `api_cidrs`) |

The plan checks that the value is a size. Whether it fits into the storage of the bus (4 GiB by default) together with the events and the usage reports is checked by Norca at start, which names what each takes. **Do not set a `bus` block in `server_settings.extra` as well**: the server block would have two. A changed value is a changed configuration: `apply` restarts the servers one by one ([How apply works](how-apply-works.md)). See the [`bus` block](https://bacanoo-io.github.io/norca-doc/docs/configuration/bus) of Norca.

```yaml
bus:
  consul_kv_max_bytes: 512MiB
  leafnodes: true
```

## rebalancer

The rebalancer of the leader, which drains the nodes of fragmented pools so that their work packs onto fewer nodes, or, with `trigger: blocked`, only nodes whose drain makes room for work that waits. The deployer writes the same `rebalancer` block into the server block of `norca.hcl` on every server. Without this section, or with no key set, no block is written and the defaults of Norca apply: the rebalancer is off.

| Key | Default | Description |
| --- | --- | --- |
| `enabled` | `false` | Run the rebalancer on the leader; `false` stops the planning, while the drains the rebalancer already started are still supervised and restored until none is left |
| `dry_run` | `false` | Publish the decisions without starting, canceling or restoring any drain |
| `interval` | `5m` | How often the pools are looked at (a Go duration, at least `30s`) |
| `max_concurrent_drains` | `1` | How many rebalance drains may run at the same time (at least 1) |
| `drain_timeout` | `1h` | How long a rebalance drain may take before it is canceled (a Go duration, greater than 0) |
| `fragmentation_threshold` | `0.5` | The fragmentation from which on a pool is rebalanced, `0` to `1`. It holds back small pools only: `n` equally used nodes of one size have `1 - 1/n`. Not used with `trigger: blocked` |
| `min_improvement` | `0.1` | The smallest gain that makes a drain worth starting, `0` to `1`: how much larger the largest free block of CPU or of memory on one node gets, as a share of the drained node (`0.1` is a tenth of it), in a pool of any size. Not used with `after_drain: ineligible` and with `trigger: blocked` |
| `max_candidate_utilization` | `0.4` | The highest utilization of a node that may be drained, `0` to `1`; must be less than `max_target_utilization` |
| `max_target_utilization` | `0.85` | The highest utilization a node may reach by taking over drained work, `0` to `1` |
| `max_score_loss` | `0.5` | A drain the rebalancer plans itself is refused when one of its allocations would lose more than this of the score the scheduler gives it for its own preferences (affinity, spread, not sharing a node with others of its group), the bin packing part left out. A manual move (`norca operator rebalancer move`) only shows the loss and is never refused for it. A number of at least 0, not limited to 1: `1000000` allows every loss in practice, `1` does not, as an even spread alone can lose up to 2. Without the key the default of the agent stays |
| `node_cooldown` | `6h` | How long a node is left alone after a drain of the rebalancer or an operator, counted from its start; not after a node's own shutdown drain (a Go duration, not negative) |
| `node_pools` | all | The node pools that are rebalanced |
| `min_pool_nodes` | `3` | The smallest pool that is rebalanced (at least 2) |
| `cancel_on_blocked_evals` | `true` | Cancel a rebalance drain, at the next pass, when the replacement of an allocation it moved finds no place |
| `after_drain` | `eligible` | The eligibility of a node once its drain is done: `eligible` or `ineligible`; must be `eligible` with `trigger: blocked` |
| `scope` | `datacenter` | Where work may move: `datacenter` or `region` |
| `trigger` | `fragmentation` | What a drain is started for: `fragmentation`, to gather free capacity in a fragmented pool, or `blocked`, only to make room for work of service and batch jobs that waits because the scheduler found no place for it. Work is never moved for blocked work of a lower priority, and nothing is reserved for it. Every other limit of the table holds with both |

The plan checks the keys as the Norca server does, with the same messages, so that a bad value fails at plan time. A duration that is not one is reported alone; every other fault is listed, in the order of the table. `max_concurrent_drains` and `min_pool_nodes` are plain numbers, and **`0` means not set**: the deployer writes no key, and the default of Norca applies (`1` and `3`). The plan refuses a negative `max_concurrent_drains` and a `min_pool_nodes` of 1 or less than 0. A key that is not set is compared at the default of Norca (`max_candidate_utilization` against `max_target_utilization`). **Do not set a `rebalancer` block in `server_settings.extra` as well**: the server block would have two. A node is kept out of the rebalancer with a `norca.rebalance.protect` meta entry ([Labels](node-labels-and-pools.md#labels-meta-and-node-class)). A changed value is a changed configuration: `apply` restarts the servers one by one ([How apply works](how-apply-works.md)).

```yaml
rebalancer:
  enabled: true
  dry_run: true
  interval: 2m
  node_pools: [web]
  scope: region
```

## mtls

The certificate authority of native mTLS: the leader of the region signs the workload certificates of the task groups that have an `mtls` service. The deployer writes the same `mtls` block into the server block of `norca.hcl` on every server. Without this section, or with no key set, no block is written and the defaults of Norca apply: the CA runs, with the trust domain `<region>.norca`.

| Key | Default | Description |
| --- | --- | --- |
| `enabled` | `true` (Norca) | Run the CA. With `false` the servers refuse jobs with an `mtls` block. `false` is an error together with `security.region_links`: the servers change the link CA only while the CA runs |
| `trust_domain` | `<metadata.region>.norca` (Norca) | SPIFFE trust domain of the workload certificates: lower case letters, digits, `.`, `-` and `_`, at most 255 characters. **A change rotates the CA in one step**: the new CA signs at once |
| `leaf_cert_ttl` | `24h` (Norca) | Lifetime of a workload certificate, a Go duration of at least `10m`. Clients renew a certificate after two thirds of its lifetime. **The link certificates of region links take it too, but never last longer than 24 hours**, whatever this key says |
| `ca_cert_ttl` | `43800h` (5 years, Norca) | Lifetime of the CA certificate; at least ten times `leaf_cert_ttl` |
| `ca_activation_delay` | `720h` (Norca) | Time between the preparation of the next CA and its activation; `0s` activates it at once. Not negative |

A lifetime of `0s` is the default of Norca, as in Norca. The plan is checked like Norca checks the block: a key that is not a Go duration, a `leaf_cert_ttl` under ten minutes and a `ca_cert_ttl` under ten times `leaf_cert_ttl` (the default one when the plan sets none) are errors.

Three trust domains are in play, and none of them sets another:

- `mtls.trust_domain`: the workload certificates of the region (`<region>.norca`).
- `security.pki.spiffe.trust_domain`: the URI SANs of the agent certificates the deployer issues (`<metadata.name>.norca`).
- `<region>.link`: the link certificates of [region links](multi-region.md#region-links), fixed by Norca.

A changed value is a changed configuration: `apply` restarts the servers one by one ([How apply works](how-apply-works.md)). **Do not set an `mtls` block in `server_settings.extra` as well**; this holds for every section below. See the [`mtls` block](https://bacanoo-io.github.io/norca-doc/docs/configuration/mtls) of Norca.

```yaml
mtls:
  leaf_cert_ttl: 12h
  ca_activation_delay: 168h
```

## keyring

The seal of the keyring of the servers: it wraps the root keys of the keyring (Variables, workload identities) and the key of the built-in secret store on their disks. The deployer writes the same `keyring` block into the server block of `norca.hcl` on every server, as Norca asks: all servers of a region have the same seal. Without this section no block is written, and Norca uses the `aead` seal and logs a warning.

| Key | Default | Description |
| --- | --- | --- |
| `seal` | | `shares` (the unseal key is split into shares) or `aead` (the key is stored next to the keyring; for development only). Required when the section is set. `awskms`, `gcpckms`, `scwkms` and `transit` are refused: Norca does not implement them yet |
| `shares` | `5` (Norca) | With `shares`: the shares the first `norca operator keyring rewrap -to shares` makes, 2 to 255 |
| `threshold` | `3` (Norca), or `shares` when that is less | With `shares`: the shares that unseal a server, 2 to `shares` |

**The deployer only writes the block. It never holds, prints or enters an unseal share**, and its master key (`secret create-key`) is another key: it encrypts the secrets of the plan on the machine of the deployer, and the servers never see it. With `seal: shares`:

- A new region is uninitialized until `norca operator keyring rewrap -to shares` makes the shares; the block alone converts no keyring either.
- **Every server `apply` starts or restarts is sealed until its share holders run `norca operator unseal`.** A sealed leader refuses Variables, the secret store and mTLS certificates, so the steps after the cluster is up (`secrets`, `node_scaling`, `rigger`, `workbook`) fail until the leader is unsealed. `validate` warns about it.

A changed value is a changed configuration: `apply` restarts the servers one by one. See the [`keyring` block](https://bacanoo-io.github.io/norca-doc/docs/configuration/keyring) and [Operating the seal](https://bacanoo-io.github.io/norca-doc/docs/operations/seal-unseal) of Norca.

```yaml
keyring:
  seal: shares
  shares: 5
  threshold: 3
```

## admission

Admission webhooks: the servers send a job (and with `resources: [variable]` a Variable write) to each webhook that matches it before they accept it. The deployer writes the same `admission` block into the server block of `norca.hcl` on every server, a `webhook "<name>"` block per entry. Without this section, or with no webhook, no block is written.

| Key | Default | Description |
| --- | --- | --- |
| `webhooks[].name` | | Name of the webhook (the label of its block): letters, digits, `_`, `.` and `-`, not first; each name once. It names the files of the webhook on the servers |
| `webhooks[].url` | | The absolute `http` or `https` URL the review is posted to; required |
| `webhooks[].mode` | `validate` (Norca) | `validate` or `mutate` (the webhook may change the job with a JSON patch) |
| `webhooks[].timeout` | `5s` (Norca) | Timeout of one call, a Go duration, not negative |
| `webhooks[].failure_policy` | `fail` (Norca) | `fail` refuses the request when the webhook cannot be reached; `ignore` accepts it |
| `webhooks[].namespaces`, `exclude_namespaces` | all, none | Namespaces (glob patterns) whose requests are sent, and those that never are |
| `webhooks[].resources` | `[job]` (Norca) | `job`, `variable`; a `mutate` webhook cannot have `variable` |
| `webhooks[].variable_paths` | all | Patterns of the Variable paths sent; needs `variable` |
| `webhooks[].include_variable_items` | `false` | Send the decrypted items of a Variable; needs `variable` and an `https` URL (or `http` to a loopback address) |
| `webhooks[].ca_file` | | Local PEM file (relative to the plan) of the CA certificates that check the certificate of the webhook |
| `webhooks[].cert_file`, `key_file` | | Local PEM files (relative to the plan) of a client certificate and its key for mTLS with the webhook; both or neither. The key may be encrypted with the master key (`!enc:`) |
| `webhooks[].tls_server_name` | | Server name checked in the certificate of the webhook, in place of the host of `url` |

The files are read on the machine of the deployer and uploaded to every server, into the TLS directory of its paths (`/etc/norca.d/tls` on Linux): `admission-<name>-ca.pem` and `admission-<name>.pem` (0644), and `admission-<name>-key.pem` (0600); `norca.hcl` names them there. They are checked before any node is changed: a CA or certificate file must hold PEM certificates only, and the key must be the one of the certificate. A changed file restarts the servers one by one, as a changed configuration does, and the files of a webhook the plan no longer has are removed. `decommission` removes them with the other TLS files. The plan is checked like Norca checks the block, so a mistake shows up in `validate`, not at the start of a server. See the [`admission` block](https://bacanoo-io.github.io/norca-doc/docs/configuration/admission) of Norca.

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

The built-in autoscaler of the servers: the leader runs the scaling policies of the jobs and, with `node_scaling`, grows the node groups of the node scaling operator for work that does not fit. The deployer writes the same `autoscaler` block into the server block of `norca.hcl` on every server. Without this section, or with no key set, no block is written and the defaults of Norca apply. This section is not the top-level [`node_scaling`](#node_scaling) of the plan, which writes the Variables of the node scaling operator; `autoscaler.node_scaling` is the block of the servers that asks for nodes.

| Key | Default (Norca) | Description |
| --- | --- | --- |
| `enabled` | `true` | Run the built-in autoscaler on the leader |
| `default_engine` | `builtin` | `builtin` or `external`: the engine of scaling policies that do not name one |
| `min_eval_interval`, `default_evaluation_interval` | `10s` | The least `evaluation_interval` of a policy, and the one of a policy without it; positive Go durations |
| `min_cooldown`, `default_cooldown` | `10s`, `5m` | The least `cooldown` of a policy, and the one of a policy without it; not negative |
| `settle_timeout`, `hold_warn`, `reported_ttl_max` | `20m`, `10m`, `5m` | Positive Go durations; see the Norca page |
| `client_metrics_interval` | `10s` | The window the clients aggregate their usage over; at least `1s` |
| `metrics_window` | `5m` | How long the leader keeps the usage; not shorter than `client_metrics_interval` |
| `eval_workers`, `rate_limit`, `rate_limit_burst` | `10`, `10`, `50` | Evaluations at once, scaling actions per second and their burst; positive |
| `plugin_dir` | | Directory of external plugins on the servers; required by a plugin that is not built in |
| `apms[]`, `strategies[]` | | Plugins, a block `apm "<name>"` or `strategy "<name>"` each: `name`, `driver` (default the name), `args`, `config` (a map of texts), and for an APM `namespaces`. The built-in APMs are `nomad-apm` and `prometheus`, the built-in strategies `target-value`, `threshold`, `fixed-value`, `pass-through` and `backlog`; a built-in strategy takes no `config`, an APM with the name `norca` can have only `namespaces`, and `backlog` is no strategy name |
| `apms[].namespaces` | | The namespaces whose scaling policies may use the source, as names or patterns such as `team-*`; without it all may. It can't be empty, and not be set for `nomad-apm`. An APM `norca` with only `namespaces` limits the values of the whole cluster |
| `node_scaling.expander` | `spread` | `spread`, `fill`, `priority` or `weighted`: which group of a pool grows |
| `node_scaling.interval` | `30s` | How often the blocked work is looked at; a Go duration, not negative |
| `node_scaling.pools[]` | | Per pool, a block `pool "<name>"` each: `name`, `expander`, `max_nodes`, `max_step` (not negative), `max_nodes_counts` (`ready` or `spec`), `balance`, `reserve_datacenter_loss` |

The plan is checked like Norca checks the block. A name given twice (an APM, a strategy, a pool) is an error, where Norca would keep the last block. A changed value is a changed configuration: `apply` restarts the servers one by one. See the [`autoscaler` block](https://bacanoo-io.github.io/norca-doc/docs/configuration/autoscaler) of Norca and [Node scaling](node-scaling-machines.md).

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

The server side of the native service catalog. The deployer writes the same `native_service_discovery` block into the server block of `norca.hcl` on every server; without this section, or with no key set, no block is written. The client side is [`client_settings.native_service_discovery`](#client_settings).

| Key | Default | Description |
| --- | --- | --- |
| `default_overflow_fraction` | `0.2` (Norca) | The overflow fraction of topology-aware routing that the servers fill in for `discovery` blocks without one, `0` to `1`; `0` turns the overflow rule off for them. Jobs keep their value until they are submitted again |

See the [`native_service_discovery` block](https://bacanoo-io.github.io/norca-doc/docs/configuration/native_service_discovery) of Norca.

```yaml
native_service_discovery:
  default_overflow_fraction: 0.1
```

## consul

**Norca does not need Consul.** Without this section every agent gets `auto_advertise = false`, so it does not try to register itself in a Consul agent on `127.0.0.1:8500`. With it, the agents register in the Consul agent of their node, for example the one of the `consul` module. The servers are always joined by the plan, never through Consul (`server_auto_join` and `client_auto_join` are always `false`).

| Key | Default | Description |
| --- | --- | --- |
| `address` | `127.0.0.1:8500` | HTTP API of the local Consul agent |
| `auto_advertise` | `true` | Register the agents as Consul services |
| `token_file` | | Local file (relative to the plan) with the Consul ACL token of the agents, for a Consul whose ACLs deny by default |
| `dns_forwarding` | | The Linux nodes resolve the Consul domain through the local Consul agent (below) |

### consul.dns_forwarding

Conditional forwarding: the Consul domain is answered by the DNS interface of the local Consul agent, every other name keeps being answered by the resolver the host has (systemd-resolved asks Consul for them too, in parallel; Consul refuses them). The deployer configures systemd-resolved or dnsmasq that is already on the node; it never installs one. Linux nodes only: a Windows node is skipped with a warning. Alpine nodes (OpenRC) have no systemd-resolved, so they use dnsmasq (see [Alpine: dnsmasq](networking-and-tuning.md#alpine-dnsmasq)); `method: systemd-resolved` or `docker: true` with an Alpine node is an error of the plan before anything is changed.

| Key | Default | Description |
| --- | --- | --- |
| `enabled` | `false` | Write the configuration. `false`, or no block, removes the files an earlier `apply` wrote |
| `address` | `127.0.0.1:8600` | DNS interface of the Consul agent, `host:port` with an IP address (`[::1]:8600` for IPv6) |
| `domain` | `consul` | The domain that is forwarded |
| `method` | `auto` | `auto`, `systemd-resolved` or `dnsmasq` (on Alpine `auto` takes dnsmasq) |
| `docker` | `false` | Containers on the docker bridge resolve the domain too (systemd-resolved only, so not on Alpine; restarts Docker when it changes `/etc/docker/daemon.json`) |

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
| `update_cache` | `true` | Refresh the package index before installing (`apt-get update`; `dnf install --refresh`; `apk add -U`) |
| `lock_timeout` | `300` | Wait for the lock of the package manager (apt, apk) or for the other dnf, yum and rpm processes (dnf) in seconds |
| `apt.repositories[]` | | `name`, `uri`, `suite`, `components`, `architectures`, `key` or `key_file`, `roles`, `pin_priority`, `pin_packages`, `pin_release`, `auth.username`, `auth.password` (an `https` `uri` only; no whitespace, which apt's `auth.conf` cannot hold) |
| `apt.install[]` | | `name`, `version` (Debian version), `hold`, `file` (`.deb`), `sha256`, `roles`, `hosts` |
| `dnf.repositories[]` | | `name`, `baseurl` or `metalink`, `key` or `key_file` (ASCII-armored), `priority` (1-99), `include`, `exclude`, `auth.username`, `auth.password` (an `https` location only), `roles` |
| `dnf.install[]` | | `name`, `version` (`[epoch:]version-release`), `hold` (versionlock), `file` (`.rpm`), `sha256`, `roles`, `hosts` |
| `apk.repositories[]` | | `name`, `url`, `key_file`, or `key` with `key_name` (an RSA public key, installed under that name; none for a repository signed by a key apk has), `tagged`, `roles`; no credentials (`auth` is refused) |
| `apk.install[]` | | `name`, `version` (`version-rN`), `hold` (the version in `/etc/apk/world`), `repository` (a tagged repository), `file` (`.apk`), `sha256`, `roles`, `hosts` |

A node takes only the block of its package manager (`apt` on Debian and Ubuntu, `dnf` on RHEL, Rocky Linux and AlmaLinux, `apk` on Alpine). A key of another block's repositories (`suite` in `dnf`, `baseurl` in `apt`, `tagged` in `apt`) is an error, and so is `repository` in a package of `apt` or `dnf`. The lists `repositories` and `install` directly under `host_packages` are refused: they belong in `apt`.

See [Host packages and scripts](host-packages-and-scripts.md).

## programs[]

Programs that are one file, such as an exporter or a tool of your own. See [Programs](host-packages-and-scripts.md#programs).

| Key | Default | Description |
| --- | --- | --- |
| `name` | | Unique, also without regard to capitals: letters, digits, `_`, `.` and `-`, not `.` or `-` first. The name of the file on the node, with `.exe` added on Windows |
| `url` | | Where the deployer downloads the file: `https` only, without credentials in it. The file can have 1 GiB at most, and so can the program that `extract` takes out of it |
| `file` | | A file on the operator machine, relative to the plan. Exactly one of `url` and `file` |
| `extract` | | The one file to take out of a `.tar.gz`, `.tgz` or `.zip`: its name, or the end of its path in the archive (`bin/tool`) when the name is there more than once. For Windows it can leave out the `.exe`: `tool` takes `tool.exe`, and `tool` only when there is no `tool.exe`. Without it the file is copied as it is |
| `checksum_sha256` | | The SHA-256 of the file of `url` or `file` (the archive, not the program in it), when all nodes need the same file. Checked for `file` too |
| `checksums_sha256` | | The digest per platform (`linux_amd64`, `linux_arm64`, `linux_amd64_musl`, `windows_amd64`). A `url` needs this key or `checksum_sha256` |
| `auth.username`, `auth.password` | | HTTP basic authentication for the host of `url`; the password can be an `!enc:` secret |
| `roles` | all | `master`, `client` |
| `hosts` | all | Host addresses or hostnames of nodes of the plan |

`{os}`, `{arch}` and `{musl}` in `url` and `file` are replaced, as in `release.local_binary_path`: `linux` or `windows`, `amd64` or `arm64`, and `_musl` on Alpine nodes (nothing on others). With `{musl}` the Alpine nodes get a file of their own, which needs its own digest. `validate` cannot know which nodes are Alpine, so `apply` reports a digest that is missing for them, before it changes any node. Without `{musl}` they get the file of the other Linux nodes, which is right for a static program.

The programs go into `programs_dir` of `paths` (see [Paths and volumes](networking-and-tuning.md#paths-and-volumes)).

## hosts

Names in `/etc/hosts` of the Linux nodes, in a section of the deployer; Windows nodes are left out. See [Names in /etc/hosts](networking-and-tuning.md#names-in-etchosts).

| Key | Default | Description |
| --- | --- | --- |
| `servers` | `false` | Every master: its `hostname` at its [address in the cluster](networking-and-tuning.md#the-address-of-a-node), which must be an IP address |
| `entries[].address` | | An IPv4 or IPv6 address |
| `entries[].names` | | Its host names; a name stands on one line only |

In HCL every entry is an `entries { ... }` block. A plan without the section removes the section from the nodes.

## libvirt

Present: the nodes it selects become VM hosts. See [libvirt on the hosts](libvirt.md).

| Key | Default | Description |
| --- | --- | --- |
| `roles` | `[client]` | `master` or `client` |
| `hosts` | all nodes of the roles | `host` or `hostname` entries of the inventory |
| `daemon` | `true` | The libvirt daemon, QEMU and the UEFI firmware |
| `rbd` | `false` | libvirt's RBD storage backend and QEMU's RBD block driver; needs `daemon` |
| `development` | `false` | The libvirt headers |
| `enable_crb` | `false` | Enable the CRB repository on the RHEL family; needs `development` |
| `disable_guests_service` | `true` | Disable the `libvirt-guests` service |
| `migration.enabled` | `false` | Live migration over TLS: certificates, the TLS listener, firewall rules; needs `daemon` |
| `migration.interface` | the cluster address | Interface of the migration traffic |
| `migration.port_min`, `migration.port_max` | `49152`, `49215` | QEMU's ports for incoming migrations |
| `migration.cidrs` | the other VM hosts | Sources of port 16514 and of the migration ports |
| `migration.ca_cert_path`, `migration.ca_key_path` | the CA of the region | Your own libvirt CA, both or neither |

## scripts[]

| Key | Default | Description |
| --- | --- | --- |
| `name` | | Unique name |
| `phase` | | `pre_install`, `post_packages` or `post_install` |
| `interpreter` | `bash` on Linux, `powershell` on Windows | `bash` or `sh` (Linux nodes), `powershell` (Windows PowerShell 5.1, Windows nodes); a script is skipped on the nodes of the other platform. A `bash` script on a node without bash is an error. Without `interpreter` and `families`, a script must not select Linux and Windows nodes |
| `families` | all | Only on nodes of these families: `debian`, `rhel`, `alpine`, `windows`; they must fit the interpreter (`windows` only with `powershell` or none, Linux families only with `bash`, `sh` or none, not both without an interpreter) |
| `path` / `inline` | | Script file (relative to the plan) or body; exactly one |
| `roles` | all | `master`, `client` |
| `hosts` | all | Host addresses or hostnames of nodes of the plan (another one is an error) |
| `env` | | Environment variables; values may be `!enc:` secrets |
| `programs` | | Names of [programs](#programs): their digests on the node are a part of the digest of the script, so it runs again when one of them changes |
| `timeout` | `600` | Seconds; then the script is stopped (on Windows with the processes it started) and the node fails |
| `always` | `false` | Run on every apply |

## secrets

| Key | Default | Description |
| --- | --- | --- |
| `store` | `builtin` | `builtin` or `external` (secrets of the built-in store are then skipped) |
| `bootstrap[]` | | `type` (`secret`, `variable`), `path`, `namespace`, `items`, `overwrite`; see [Bootstrap secrets](secrets-and-policies.md) |
| `server` | | The `secrets` block of the servers, below |

### secrets.server

The secret store of the servers. The deployer writes these keys as the `secrets` block into the server block of `norca.hcl` on every server; without them no block is written and the defaults of Norca apply. `store` and `bootstrap` are not part of the block: they are what the deployer writes into the store after the cluster is up.

| Key | Default (Norca) | Description |
| --- | --- | --- |
| `audit_file` | | Absolute path of the append-only audit file on each server: every value read and every change of a secret |
| `audit_rotate_bytes`, `audit_rotate_duration`, `audit_rotate_max_files` | `0`, none, `0` | Rotate the audit file by size (bytes) or age (a Go duration), and keep that many rotated files (`0`: all). Need `audit_file` |
| `vault_fallback` | `true` | Accept jobs with `vault` blocks while the server has no Vault configuration |
| `expiry_warning` | `168h` | How long before the expiry of a secret the leader announces it; positive |
| `operator_max_concurrent` | `10` | Calls in flight to the operator of an operator-backed secret; not negative |
| `operator_timeout` | `10s` | Bounds a request to an operator, with the wait for its turn; at least `1s` |

The plan is checked like Norca checks the block; a rotation key without `audit_file` is an error here, where Norca would ignore it. See the [`secrets` block](https://bacanoo-io.github.io/norca-doc/docs/configuration/secrets) of Norca.

```yaml
secrets:
  server:
    audit_file: /var/log/norca/secrets-audit.log
    audit_rotate_duration: 24h
    audit_rotate_max_files: 30
```

## namespaces[]

Namespaces `apply` creates after the cluster is up, before the secrets and the Rigger stack. The namespace
`norca-system` of the operator modules is always created (description `Norca operators`); this list
adds more, or lists `norca-system` to manage its description and meta. An existing namespace gets
the description and meta of the plan and keeps its other settings; a namespace is never deleted.
See [Namespaces](secrets-and-policies.md#namespaces). `validate` warns about each namespace of the list but
`norca-system` and `default`: it belongs in `shared/namespaces/<name>.namespace.hcl` of a
[workbook](workbook.md#next-to-a-node-plan), whose first run takes it over with `--adopt` (`apply --adopt` for the
plan's `workbook` block).

| Key | Default | Description |
| --- | --- | --- |
| `name` | | Letters, digits and `-`, up to 128 characters; each name once |
| `description` | | Up to 256 characters |
| `meta` | | Key/value pairs |

## rigger

| Key | Default | Description |
| --- | --- | --- |
| `stack_dir` | | Directory of the stack (`stack.hcl`, `rigger.lock.hcl`), relative to the plan. Its modules may sit beside it (`../modules`), inside the Git checkout of the plan, else the directory of the plan |
| `stack` | | The `stack.hcl` written in the plan (a `stack { ... }` block in HCL); excludes `stack_dir` |
| `values` | | Values files, relative to the plan, in their order; only with `stack_dir` |
| `vars` | | Variables, each a text read as a `--var` of `norca rigger` (`name: value`); they win over the values files; only with `stack_dir` |
| `prune` | `false` | Destroy the releases removed from the stack |
| `pass_nodes` | `false` | Give the stack the nodes of the inventory as the variable `deployer_nodes` (a map by hostname: `address`, `host`, `role`, `node_pool`, ...); only with `stack_dir`, whose `variables.hcl` declares it. See [The nodes of the inventory](rigger.md#the-nodes-of-the-inventory) |
| `sync_registries` | | Rigger registries of the cluster that the servers sync before the stack is sent (`global` is the global registry). Still needed for a stack with modules of a registry, though the package holds them: the servers take a source as a module of a registry only against the synced index of the global registry or the mirror tag of a registry, and refuse the stack with HTTP 503 while the index of the global registry is not synced |
| `gitops` | | GitOps bindings: stacks of repositories, see [gitops](#gitops). The section may hold them alone, without `stack` or `stack_dir` |
| `server` | | The `rigger` block of the servers, below. The section may hold it alone, without `stack` or `stack_dir` |

### rigger.server

The limits of Rigger on the servers: the Git fetches of GitOps and the evaluation of modules and stacks. The deployer writes these keys as the `rigger` block into the server block of `norca.hcl` on every server; without them no block is written and the defaults of Norca apply.

| Key | Default (Norca) | Description |
| --- | --- | --- |
| `fetch_tree_max_bytes`, `fetch_file_max_bytes`, `fetch_mirror_max_bytes` | `1GiB`, `128MiB`, `1GiB` | Sizes (`512MiB`, `2GiB`): the files of the tree of one fetched commit, one file of it, and one clone or fetch of a mirror |
| `fetch_tree_max_files` | `100000` | Files of the tree of one fetched commit |
| `evaluation_max_steps` | `1000000` | Steps of one evaluation of a module or a stack |
| `evaluation_max_memory` | `1GiB` | Memory of the process that evaluates the modules and stacks; a size |
| `evaluation_max_time` | `60s` | How long one evaluation in that process may take; a Go duration, not negative |

Sizes and numbers are checked like Norca checks them. See the [`rigger` block](https://bacanoo-io.github.io/norca-doc/docs/configuration/rigger) of Norca.

```yaml
rigger:
  server:
    evaluation_max_memory: 512MiB
    evaluation_max_time: 2m
```

**The stack is applied in the region its own `rigger` block names**, and in the region of the plan when it names none. `stack_dir` is a directory of its own, not the one of the plan. The deployer packs the stack and the servers evaluate it; `run_on`, `mode` and `binary` are no longer keys of the section, and a plan that has one is refused. See [Rigger stacks](rigger.md).

## gitops

Under `rigger.gitops` or the top-level `gitops`. A binding is an entry of `bindings` with a `name`, or in HCL a `binding "<name>"` block. When both blocks are there, the daemon runs the bindings and the notifications of the enabled ones and takes `debounce_duration`, `log_buffer_size` and `node_drift_interval` from the enabled block that sets them; two enabled blocks with different values, or a notification name in both, are an error.

| Key | Default | Description |
| --- | --- | --- |
| `enabled` | `false` | Run the bindings |
| `debounce_duration` | `5s` | Pushes within it become one run of the daemon |
| `log_buffer_size` | `200` | Entries of the log of the daemon |
| `node_drift_interval` | off | The daemon compares the installed nodes with the plan at its start and again this long after the end of each check, for example `6h`. The shortest interval is `10m`. The daemon then needs the SSH keys of the nodes and the master key ([Check the nodes](gitops.md#check-the-nodes)) |
| `notifications[]` (`notification "name"` in HCL) | | Outgoing webhooks of the daemon, see [Notifications](gitops.md#notifications) |
| `notifications[].url` | | Where the notification is posted; a secret (`!enc:`, `!file:`), an http or https URL |
| `notifications[].format` | `json` | `json`, `slack` or `mattermost` |
| `notifications[].events` | all | Of `applied`, `failed`, `degraded`, `drifted`, `healed`, `image-updated`, `image-failed`, `awaiting-approval`, `rejected`, `node-drifted`. `node-drifted` belongs to no binding, so it does not go with `bindings` |
| `notifications[].bindings` | all | The bindings whose events are sent |
| `bindings[].name` | | Name of the binding; each name once |
| `bindings[].namespace` | `default` | Namespace the stack is sent to: the one of its `rigger` block |
| `bindings[].region` | the region of the server asked | Region the stack is sent to: the one of its `rigger` block |
| `bindings[].values` | | Values of the variables of the stack; they win over `values_files` |
| `bindings[].source` | | A published stack instead of a repository: `<namespace>/<name>` in the global registry, `<name>` in another; see [A published stack](gitops.md#a-published-stack) |
| `bindings[].version` | newest | Version constraint of the published stack |
| `bindings[].registry` | `global` | Registry of the published stack |
| `bindings[].values_files` | | Values files (`*.vars.hcl`) of the fetched subpath, merged in their order; `${region}` is the region of the run, a trailing `?` makes a file optional (see [values files](gitops.md#registries-values-files-outputs-and-cancel)); not of a workbook binding |
| `bindings[].sync_registries` | | Registries the servers sync before the plan, in this order; a failed sync stops the run. Needed for a stack with modules of a registry, as for `rigger.sync_registries` |
| `bindings[].forgejo`, `gitea`, `github`, `gitlab` | | The repository, exactly one: `url`, `branch` or `ref`, `subpath` (the directory with the `stack.hcl`), `auth_secret`, `ssh_private_key`, `known_hosts`, `ca_cert_pem`, `insecure_skip_verify`; `api_url` (`github`, `gitlab`), `project_path` (`gitlab`) |
| `bindings[].provider` | the name of the repository block | The forge API of the binding (archive, status, webhook signature): `forgejo`, `gitea`, `github` or `gitlab`. Any provider goes with any repository block, which only gives the URL, the credentials and the other repository settings |
| `bindings[].verify.public_keys` | | Armored PGP public keys: the stack needs a commit or tag signed with one of them |
| `bindings[].verify.enabled` | `true` | `false` turns the check off and keeps the keys |
| `bindings[].webhook.secret_key` | | Secret of the webhook of the provider; required with `webhook` |
| `bindings[].webhook.events` | `push` | `push`, `release`; `release` needs `filter_tags` |
| `bindings[].webhook.filter_branches` | the `branch` of the binding, else `main` | Patterns of the branches whose pushes run the binding |
| `bindings[].webhook.filter_tags` | | Patterns of the tags that run the binding; without it no tag does |
| `bindings[].policy.mode` | `apply` | `apply`: the servers apply the stack; `plan-only`: they plan it, and the plan is logged. `apply`, and a `plan-only` binding that a webhook or the poll runs, need `verify` unless the servers evaluate stacks in a process of their own, which the run asks them ([unsigned stacks](gitops.md#unsigned-stacks)); `validate` warns of it |
| `bindings[].policy.prune` | `false` | Uninstall the releases the stack owns and no longer has |
| `bindings[].policy.prune_data` | `false` | With `prune`: also delete the secrets and the secret engines of a namespace the run deletes and, of a workbook binding, Variables, CSI volumes and Consul KV keys, as `--prune-data` does ([GitOps](gitops.md#policy)) |
| `bindings[].policy.full` | `false` | Send every stack of a run, without asking the servers which of them changed since their last apply ([only the stacks that changed](gitops.md#only-the-stacks-that-changed)) |
| `bindings[].policy.poll_interval` | `60s` | How often the head of the branch or tag is looked at; at least `10s`, `off` never |
| `bindings[].policy.max_failures` | `3` | Failed runs of a commit in a row before the binding is `Degraded`; `0` never |
| `bindings[].policy.drift` | `report` | `heal`: a binding that applies sets a drifted release back to its deployed revision (a stack binding); a release whose volume or auth-method secrets drifted is left drifted and reported ([GitOps](gitops.md#status-retries-and-pause)) |
| `bindings[].policy.window` | — | Change window, e.g. `Mon-Fri 07:00-19:00 Europe/Budapest`: outside it a run only plans and a run at its opening applies ([GitOps](gitops.md#status-retries-and-pause)) |
| `bindings[].policy.test` | `off` | `after-apply` runs the tests of the releases an apply installed or upgraded; a failed test fails the run (stack bindings) |
| `bindings[].policy.on_test_failure` | `report` | `rollback` also rolls the upgraded releases back to their revision before the run; needs `test: after-apply` |
| `bindings[].policy.cancel_on_shutdown` | `false` | Cancel the running operation of the binding when the daemon stops |
| `bindings[].policy.drift_interval` | `5m` | How often the drift of the releases is looked at; at least `1m`, `off` never |
| `bindings[].workbook` | | `workbook {}`: the binding applies a whole workbook; its `subpath` is the root of the workbook. See [Platform workbook](workbook.md#a-workbook-binding-of-the-gitops-daemon) |
| `bindings[].policy.auto_apply` | every kind | Of a workbook binding: the kinds a stack's plan may change to be applied by the run; `[]` none |
| `bindings[].policy.heal` | | Of a workbook binding: the kinds whose drift is healed; a release whose volume or auth-method secrets drifted is healed by applying its stack again from the last good commit ([Platform workbook](workbook.md#a-workbook-binding-of-the-gitops-daemon)) |

A binding and its `policy` take no other key. See [GitOps](gitops.md).

## workbook

A workbook of `norca-deployer workbook` ([Platform workbook](workbook.md)) that `apply` applies as its last stage, after the `rigger`
section and the GitOps bindings, through the first server with the management token.

| Key | Default | Description |
| --- | --- | --- |
| `path` | | The root of the workbook (its `workbook.hcl`), relative to the plan; required |
| `config` | | A startup configuration of the workbook commands, relative to the plan: its `values` block and `limits` |
| `region` | `metadata.region` | The region of the stacks |
| `mode` | `apply` | `plan-only` plans the stacks and applies nothing |
| `prune` | `false` | Allow deletes |
| `prune_jobs`, `prune_data` | `false` | Also allow the deletes of jobs (purged) and of Variables, CSI volumes, Consul KV keys and the secrets of a deleted namespace, with `prune` |

An ACL policy of `security.acl.policies`, a secret or Variable of `secrets.bootstrap`, a namespace of `namespaces`
(or `norca-system`), a node pool of `node_pools`, or the stack of the `rigger` section that the workbook has too stops
the stage before anything is sent: two tools never own one object.

With `prune: true`, `apply` also deletes the namespaces that the workbook no longer has. It deletes one that still has
secrets or secret engines only when both `prune` and `prune_data` are `true` in the plan, and then deletes these with it:
they can't be restored. With `prune` alone the stage is blocked at the plan, before anything of the workbook is
applied, and names each such namespace.

## node_scaling

Nodes that a node scaling operator (`norca-nodescaler` of `norca-platform`) creates by itself are
not installed by the deployer: the operator signs the certificate of each new node with the
**node CA** of the region and hands the machine a bootstrap. With `node_scaling.enabled` the
deployer writes, after `apply`, what the operator needs:

- the Variable `nodescaler/bootstrap/<region>`: the cluster CA (`ca`), the node CA and its key
  (`node_ca`, `node_ca_key`, from `pki issue-node-ca`), the agent configuration template of a
  scaled node (`agent_config`), the trust domain, the validity and the paths of the files, and
  with `machine` where `norca-join` is (`join_binary`) and the install script (`install_script`);
- the Variable `nodescaler/network/<region>`: `cluster_cidrs` and `api_cidrs` of
  `tuning.firewall`, against which the operator checks the network of a node group.

| Key | Default | Description |
| --- | --- | --- |
| `enabled` | `false` | Write the Variables |
| `namespace` | `norca-system` | Namespace of the Variables, the one the `nodescaler-operator` module reads them from (its `variables_namespace`, by default the namespace of its job). The bootstrap holds the key of the node CA: give read access to the operator only |
| `validity` | `60d` | Validity of a node certificate, in days (`60d`) or hours (`720h`); the node CA ends it at the latest |
| `client` | | Client settings of a scaled node (drivers, `enable_raw_exec`, `extra`, reserved resources, host networks), over `client_defaults` |
| `machine` | | What a scaled machine needs on its disk, see below |

`node_scaling.machine` describes the install script of a scaled machine
(`norca-deployer node-scaling install-script`); see
[Machines of the node scaling operator](node-scaling-machines.md). It is checked even when
`enabled` is `false`, since an image can be built before the operator runs.

| Key | Default | Description |
| --- | --- | --- |
| `install` | `image` | `image`: the script runs when the image of the provider is built. `boot`: `apply` writes the script into the bootstrap Variable (item `install_script`) and the bootstrap of the operator runs it at the first boot. `boot` needs a release and CNI plugins the machine can download (not `local-path`) and no APT repository with `auth` |
| `arch` | `amd64` | Architecture of the machines: `amd64`, `arm64`, `arm` or `386`. The script of the bootstrap Variable is for this one; `install-script --arch` overrides it |
| `join_binary` | `/usr/local/bin/norca-join` | Where `norca-join` is on the machines. Written into the bootstrap Variable (item `join_binary`) only when set |
| `join_download` | | Where the script downloads `norca-join` from. Without it the script only checks that the binary is there |
| `join_download.source` | `url` | `url`: the file of `url`, checked against `checksum_sha256`. `official`: the release `version` of norca-platform |
| `join_download.url` | | Source `url`: the binary (http or https) |
| `join_download.checksum_sha256` | | Source `url`: SHA-256 of that file (required) |
| `join_download.version` | | Source `official`: the release of norca-platform (`v0.1.0`). The script downloads `norca-join_<version>_linux_<arch>` for `arch` (`amd64` or `arm64`), and the deployer reads its digest from `norca-platform_<version>_SHA256SUMS` of the release when it writes the script. The binary is static: the same file serves Alpine and the glibc distributions |
| `join_download.download_base_url` | `https://github.com/bacanoo-io/norca-platform/releases/download` | Source `official`: where the releases are, as `<base>/v<version>/<file>`; a mirror keeps that layout |

The two sources, a release of norca-platform and a file of your own:

```yaml
node_scaling:
  enabled: true
  machine:
    install: image
    join_download:
      source: official
      version: v0.1.0
```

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

With `official`, `url` and `checksum_sha256` are refused (the release gives both), and so is an
`arch` the release has no build for (`arm`, `386`: use `url` with a build of your own). A `url` is the build for
`node_scaling.machine.arch`: `install-script --arch` for another architecture refuses it.

The template is the configuration of a client of the plan without what belongs to one node: the
name, datacenter, pool, class and meta come from the node group, and the agent takes its own
private address (the address of a machine that does not exist yet is not known). The meta of
`client_defaults` is not used: a scaled node gets its meta from its node group. The host volumes
(`native_app_volumes`, `custom_host_volumes`) and, with `tuning.setup_logrotate`, the log file
of the agent are those of an inventory client; the install script of the machine creates the
volume directories. Consul is not set up on a scaled node (its agent gets a `consul` block that
turns the Consul integration off: no advertising, no joining through Consul; `consul.dns_forwarding`
is done by the install script of the machine). It needs `security.tls_enabled` and `metadata.region`. Without a
node CA the bootstrap is not written and `apply` says so (a warning); any other error of the
bootstrap Variable (an unreadable node CA key, a failed download for the install script of
`install: boot`, a Variable over the 64 KiB Norca takes) fails the `apply`, before anything is written:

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

A Variable is written again only when its items changed since the last `apply`.

## inventory

`inventory.masters` lists the servers (at least one), `inventory.clients` the dedicated clients, `inventory.decommission` the nodes to remove, and `inventory.bastions` the machines through which the deployer reaches the others (see below).

`inventory.dir` names a directory with the machines in place of these lists. The path is relative to the plan. The plans of all regions can share the directory: each plan reads the files of its own region, and the defaults that they have in common. See [Inventory directory](inventory.md).

Each server or client entry:

| Key | Default | Description |
| --- | --- | --- |
| `host` | | SSH address (required, unique) |
| `hostname` | | Node name (unique) |
| `platform` | `linux` | `linux` or `windows` |
| `arch` | `amd64` | `amd64`, `arm64`, `arm` or `386` |
| `cluster_address` | | Address used by the other nodes. It counts before `cluster_interface` or `cluster_network`, the keys `cluster_network`, `interface_prefix`, `interface_suffix` and `vpn` of `network`, and `host`, in this order. See [The address of a node](networking-and-tuning.md#the-address-of-a-node) |
| `cluster_interface` | | The network card with that address, for example `wg0`. The name is exact. The deployer reads the address there |
| `cluster_network` | | The IPv4 range of the network with that address, for example `10.8.0.0/16`, for machines whose provider gives the card its name. The deployer looks for the address in this range. A node has only one of `cluster_interface` and `cluster_network` |
| `datacenter` | `metadata.datacenter` | Datacenter of the node |
| `connection` | | See below |
| `server_settings` | | Servers only |
| `client_settings` | | Clients; on a server it also runs a client on that node |
| `path_overrides` | | Paths for this node |
| `host_facts` | detected | Overrides of what the deployer detects on a Linux node; see below |
| `libvirt` | | `migration_interface` or `migration_address` (one of them) of a VM host that the `libvirt` block selects; see [libvirt on the hosts](libvirt.md#the-libvirt-block-on-a-node) |

### host_facts

Before it changes anything, the deployer connects to every node of the plan and finds out what the node is: the family of its operating system (`/etc/os-release`: `ID`, then `ID_LIKE`), its package manager, its init system and how commands get root. The apply prints one line per node (`Host: debian 12 (debian family), amd64, systemd, apt`) and the installed list keeps it. A node the deployer cannot drive fails before anything is changed on it, with what was found.

Set a key of `host_facts` only when the detection is wrong; the value is taken as it is and printed (`package manager none (from the plan; detected apt)`).

| Key | Values | Description |
| --- | --- | --- |
| `family` | `debian`, `rhel`, `alpine` | The family of the operating system (Ubuntu is `debian`) |
| `package_manager` | `apt`, `dnf`, `apk`, `none` | `none`: a system without a package manager; `host_packages` for the node are an error |
| `init` | `systemd`, `openrc` | The init system that runs the agent |

### decommission

Nodes to take out of the cluster and uninstall; see [Adding and removing nodes](adding-and-removing-nodes.md).

| Key | Default | Description |
| --- | --- | --- |
| `hostname` / `host` | | The node; for a node in the installed list one of them is enough |
| `role` | from the installed list | `master` or `client`; required for a node not in the list |
| `connection` and other node keys | from the installed list | Required for a node not in the list. Each key that the entry sets under `connection` counts, and the others are the installed node's; the node keys it does not set (`platform`, `arch`, paths) are the installed node's, and for a node not in the list the defaults of a node. For `bastion` and `forward_port` see [Adding and removing nodes](adding-and-removing-nodes.md#a-node-behind-a-bastion) |
| `drain_deadline` | `600` | Seconds a client's allocations have to move |
| `purge_data` | `false` | Also delete `data_dir`, `log_dir` and `apps_dir`. The [programs](#programs) are deleted in both cases |
| `unreachable` | `false` | The machine is gone for good: it is taken out of the cluster without a connection to it, nothing is uninstalled, and it is forgotten. Without it a node that cannot be reached fails the `apply`. Cannot be combined with `purge_data` |

### connection

| Key | Default | Description |
| --- | --- | --- |
| `mode` | `ssh` | `ssh` or `local` (the operator machine itself) |
| `ssh_user` | | SSH user |
| `ssh_port` | `22` | SSH port on the node, also with a `bastion` or a `forward_port`. The firewall rules of the node keep it open |
| `bastion` | | Name of the [bastion](#bastions) through which the deployer reaches the node. `""` is a direct connection, also when the defaults of an [inventory directory](inventory.md) have a bastion |
| `forward_port` | | Port of the bastion that leads to the SSH server of the node. The deployer connects to this port and does not log in to the bastion |
| `ssh_key_path` | | Private key file, relative to the plan, or to the file of the [inventory directory](inventory.md#paths-and-secrets) that it is written in (`~` is expanded). With `ssh_agent` it can be the file of a public key, which selects this key of the agent |
| `ssh_private_key` | | Private key inline (may be `!enc:`) |
| `ssh_key_passphrase` | | Key passphrase (may be `!enc:`) |
| `ssh_agent` | `false` | Sign with the keys of the [SSH agent](#ssh-agent-and-certificates) of the operator machine |
| `ssh_certificate_path` | | File of a [user certificate](#ssh-agent-and-certificates), relative as `ssh_key_path` is (`~` is expanded). Its key comes from `ssh_key_path`, `ssh_private_key` or the SSH agent |
| `ssh_password` | | Password (may be `!enc:`) |
| `become` | `false` | Run the commands as root with `sudo` or `doas` (Linux only; nothing is needed when `ssh_user` is root) |
| `become_method` | detected | `sudo` or `doas`; without it `sudo` when the node has it, else `doas` |
| `become_password` | | sudo password (may be `!enc:`), given to sudo on stdin and never to the command itself; not with `doas`, which does not read one |
| `host_key_checking` | `tofu` | `tofu`, `strict` or `off` |
| `known_hosts_file` | | Known hosts file for `strict`, relative as `ssh_key_path` is (`~` is expanded). A `@cert-authority` line trusts the host certificates its authority signed (the connection asks for the certificate); with `tofu`, a host certificate of an authority not in the file is trusted by its key, which is recorded as a plain key |

#### SSH agent and certificates

The deployer tries what `connection` has for the login in this order: the certificate, the private key, the keys of the SSH agent, the password.

**An SSH agent** is a program on the operator machine that holds private keys and signs with them. The deployer never sees such a key. For a key on a hardware token this is the only way. In this example the agent has the key of a token, and `ssh_key_path` names the file of its **public** key:

```hcl
connection {
  ssh_user     = "deploy"
  ssh_agent    = true
  ssh_key_path = "~/.ssh/token.pub"
}
```

- **Which agent.** The deployer uses the agent that the variable `SSH_AUTH_SOCK` names. On Windows the variable can name a pipe or a Unix socket, and without it the deployer uses the agent of OpenSSH, which is the service `OpenSSH Authentication Agent`. The sockets that Git Bash and Cygwin make for their own `ssh-agent` do not work with other Windows programs. If one of them set the variable, clear it.
- **Which key.** With the file of a public key in `ssh_key_path`, only this key of the agent is tried. Without it the deployer tries all keys of the agent in their order. An SSH server ends the connection after some wrong keys, by default after six, so select the key if the agent has many. The error of a refused login says how many keys were tried. If the agent does not sign with a key, the deployer goes on with the next one. A private key in `ssh_key_path` is used itself, before the keys of the agent. The private key file of a token holds no key that the deployer can use, so name the public one, as in the example.
- **Certificates in the agent** are tried like its keys, and need no `ssh_certificate_path`.
- **A token that wants a touch** wants one for each login: for each node and each bastion, in each run of a command. The agent asks for them one after the other. If it gives the deployer no answer for 15 seconds (10 seconds in `status`), the logins that wait for it fail. A login also fails when the agent has its question for four times as long and answers only others. The error speaks of a touch only at the login that the agent worked for. Those behind it say that the agent still had the questions of other logins. An SSH server also ends a login that takes too long, by default after two minutes with OpenSSH, and `apply` logs in to all nodes at the same time. So this is good for a few nodes. For more nodes use a key that needs no touch, or a certificate. With [`--limit`](how-apply-works.md#change-only-some-nodes) a command logs in to fewer clients, but still to all servers.
- **Many nodes.** The deployer asks the agent at most 4 questions at the same time. An agent answers one after the other, so more questions would not be faster, and other programs use the agent too. While a login waits for its turn or for the agent, its own time limit stands still. A token that needs half a second for each signature so needs about 50 seconds for 100 nodes. If the connection to a bastion breaks during a run, the new login asks the agent again. The nodes behind the bastion wait for this login only within their own time limits. If the agent does not answer in that time, their error names the bastion and the agent.
- The agent is only for the logins of the deployer. It is not passed on to a node or a bastion.

**A user certificate** is a public key that an SSH CA signed. The nodes trust the CA (`TrustedUserCAKeys` in the configuration of their SSH server), so nobody copies a key to each node, and the login ends by itself. Tools like Vault give out such certificates for some hours. With a CA of your own, this command makes the file `~/.ssh/deploy-cert.pub`, which is valid for eight hours:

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
- The deployer does not take the file `<key>-cert.pub` by itself. `ssh_certificate_path` names it.
- The deployer reads the file again for each new connection, so another tool can renew the certificate during a long run. The new certificate must be for the same key. A connection that is open stays open after the end of the certificate.
- A certificate for a [bastion](#bastions) needs the extension `permit-port-forwarding`. `ssh-keygen` sets it, unless an option like `-O clear` takes it away.
- A bastion that refused a certificate is not asked again in the same run. A new certificate then needs a new run.

**Checks before the first connection.** `apply` and `plan` look at each login with an agent or a certificate before they connect a machine. They check that the files are there, that the agent answers and has the selected key, and that the certificate is a user certificate, belongs to the key and has not ended. If one login fails such a check, the command ends with an error that names the node or the bastion, and nothing was changed. [`status`](status.md) and the [check of the nodes](gitops.md#check-the-nodes) by `gitops daemon` do the same checks, but they go on after a failed one. They do not connect a node whose login cannot work, and no node behind a bastion whose login cannot work. They show such a node as not reached, with the reason, and read the other nodes. With [`--limit`](how-apply-works.md#change-only-some-nodes), `apply`, `plan` and `status` look only at the logins of the selected nodes, of all servers, and of the bastions in front of them. The deployer does not check the certificates inside an agent ahead.

A warning tells of a certificate that the machines may refuse, and the command goes on:

- It ends within 10 minutes.
- It is not valid yet. The clock of the operator machine can be behind, so the node decides.
- It does not name the `ssh_user`.
- It is for a bastion and does not allow port forwarding.

Each warning comes once, with the name of the first node or bastion that it is true for. If a machine then refuses the login, the error gives the reason again.

### bastions

A bastion is a machine with SSH that is open to the deployer, while the nodes behind it are not. Each entry of `inventory.bastions` describes one. In HCL the name is the label of the block, in YAML the key `name` of a list item.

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
| `name` | | Name that `connection.bastion` of a node uses (required, unique) |
| `host` | | Address of the bastion (required) |
| `ssh_port` | `22` | SSH port of the bastion |
| `ssh_user`, `ssh_key_path`, `ssh_private_key`, `ssh_key_passphrase`, `ssh_agent`, `ssh_certificate_path`, `ssh_password` | | The login to the bastion, as in [`connection`](#connection) |
| `host_key_checking`, `known_hosts_file` | `tofu` | The check of the key of the bastion, as in [`connection`](#connection) |

A node uses a bastion in one of two ways:

| `connection` of the node | What the deployer does |
| --- | --- |
| `bastion = "us-east"` | It logs in to the bastion and opens the connection to `host` and `ssh_port` of the node from there, as `ssh -J` does. The bastion needs a user, and a key, the SSH agent or a password. Its SSH server must allow TCP forwarding (`AllowTcpForwarding`), and so must a certificate for the login (`permit-port-forwarding`) |
| `bastion = "us-east"` and `forward_port = 2201` | It connects to port 2201 of the bastion, which leads to the node. It does not log in to the bastion, which then needs only `host`. Each node has a port of its own |

- `host` stays the address of the node itself. It names the node in the output, and the other nodes use it.
- The connection to the node is encrypted from end to end. The bastion never sees the credentials of a node, and a node never sees those of the bastion.
- All nodes of a run share one session with the bastion. The deployer opens it before it changes any node. If the login fails, it is tried once and reported once, and all nodes behind the bastion count as unreachable. When only clients or leaving nodes need the bastion, a warning says so at the start, and the servers are still set up.
- If the session breaks during a run, the commands on these nodes fail, and the error names the bastion. The next `apply` continues.
- If a node behind the bastion stops answering, its commands end after two to three minutes, and the error names the node. A command that runs for long without output is not cut.
- Only the SSH connections of the deployer to the nodes go through the bastion. For the API of the cluster, [`workbook`](workbook.md) and [`gitops`](gitops.md) have `proxy` blocks.

`validate` refuses a name that is not in `bastions`, a `forward_port` without a `bastion`, two nodes with the same port of a bastion, a `forward_port` that is the SSH port of a node without a `bastion` or of a bastion, a `bastion` with `mode: local`, and a bastion that needs a login and has no user or credentials. A bastion with only a `host` may be a router, so its port 22 can lead to a node. The [host keys](security.md#host-keys-behind-a-bastion) are checked in both ways. Two regions whose nodes have the same private addresses [need a directory for each plan](multi-region.md#one-plan-per-region).

### server_settings

| Key | Default | Description |
| --- | --- | --- |
| `role` | `voter` | Role of the server in the Raft cluster: `voter`, `standby` (gets a vote only when a voter fails, with [`autopilot.target_voters`](#autopilot)) or `observer` (never votes); see [Server roles](server-roles.md) |
| `bootstrap_expect` | number of masters with the role `voter` | Must equal the number of masters with the role `voter` |
| `raft_multiplier` | `1` | Raft timing multiplier, `1` to `10` |
| `log_level` | `INFO` | Agent log level: `TRACE`, `DEBUG`, `INFO`, `WARN`, `ERROR` or `OFF`, in any case |
| `worker_shutdown_timeout` | `30s` (the agent default) | How long the server waits for its scheduling workers when it shuts down, so that the evaluations they hold go back to the broker at once: a duration such as `45s`, `0` for no wait; a negative value is refused. Written as `worker_shutdown_timeout` of the server block |
| `extra` | | HCL appended inside the server block (an `extra { ... }` block in HCL), after the blocks the plan writes. A block the plan has a section for (`backup`, `metrics_store`, `bus`, `mtls`, `keyring`, `admission`, `autoscaler`, `native_service_discovery`, `rigger.server`, `secrets.server`) belongs in that section: the same block in `extra` too is a second block, which the agent refuses or reads in place of the first |

### client_settings

| Key | Default | Description |
| --- | --- | --- |
| `drivers` | `[docker, exec]` | `driver.allowlist`. A name that is no built-in driver of Norca (`docker`, `exec`, `exec2`, `java`, `qemu`, `raw_exec`) is a warning of `validate`: fine for a driver plugin |
| `enable_raw_exec` | `false` | Enable the `raw_exec` plugin |
| `raw_exec_allowed_devices` | | Devices `raw_exec` tasks may use beyond the default ones and the devices of their `device` requests (cgroups v2 filters them): paths under `/dev`, e.g. `[/dev/fuse]` for FUSE mounts, or `["*"]`; written as `allowed_devices` of the `raw_exec` plugin |
| `driver_options` | | What jobs may ask of the drivers `docker`, `exec`, `java`, `qemu` and `exec2`, such as privileged containers or devices of the node; see [Driver options](#driver-options) |
| `network_interface` | | Interface for allocation addresses |
| `gc_disk_usage_threshold` | | Allocation GC threshold in percent |
| `max_kill_timeout` | `30s` (the agent default) | The longest `kill_timeout` a task of the client gets: a Go duration such as `45s`; a value that is no duration is refused. Written as `max_kill_timeout` of the client block. Setting it in `extra` as well is an error: the agent refuses a key that the client block has twice. The stop timeout of the service with `drain_on_shutdown.force` uses it |
| `native_app_volumes.enable_defaults` | `false` | Native application host volumes under `apps_dir` |
| `custom_host_volumes[]` | | `name`, `path` (absolute), `read_only`, `owner`, `mode` |
| `node_class` | | `${node.class}` |
| `node_pool` | `default` | Node pool of the node |
| `meta` | | Labels `${meta.<key>}` |
| `host_networks[]` | | `name`, `interface` or `cidr`, `reserved_ports` |
| `reserved` | | `cpu`, `memory`, `disk`, `reserved_ports` |
| `drain_on_shutdown` | | `deadline` (default 1h, `"0"` for no limit), `force`, `ignore_system_jobs`; a stop of the service with SIGINT drains the node, a restart by the deployer does not; also sets `leave_on_interrupt` and the stop timeout of the service; not on a master, no effect on Windows; see [Draining on shutdown](node-labels-and-pools.md#draining-on-shutdown) |
| `alloc_migrate.mode` | `auto` (the agent default) | How the client takes the `ephemeral_disk { migrate = true }` data of a migrating allocation: `auto`, `direct` (only from the client of the previous node, same datacenter) or `relay` (through the servers); written as `client { alloc_migrate { mode } }` only when set |
| `native_service_discovery.default_healthy_only` | `false` (Norca) | Service lookups of the workloads of the client return only healthy instances unless they ask otherwise |
| `usage.enabled` | `true` (Norca) | The client reports the usage of its task groups and of its host on the system bus |
| `usage.app_metrics` | `true` (Norca) | The client reads the metrics endpoints of its allocations (the `metrics` block of a job) |
| `usage.app_scrape_timeout` | `2s` (Norca) | How long one read of a metrics endpoint may take; a positive Go duration |
| `bus.enabled` | `true` (Norca) | The client uses the system bus of the servers |
| `dns` | | The built-in DNS server of the client: `enabled`, `bind` (`host:port`, default `127.0.0.1:8600`), `domain` (`norca`), `consul_compat`, `recursors`, `ttl` (`5s`), `namespaces` (`[default]`); see [Client blocks of Norca](#client-blocks-of-norca) |
| `extra` | | HCL appended inside the client block (an `extra { ... }` block in HCL), after the blocks the plan writes; a block of the keys above belongs in its key, not in `extra`. `options` in it is refused: the deployer writes the `options` of the client, and the agent does not start with two |
| `cni_subnet`, `cni_plugins` | | Reserved; not supported yet. The deployer does not apply them, so `validate` refuses a plan that sets one, in `client_settings`, `client_defaults` or `node_scaling.client` |

`client_defaults` takes the same keys; see [Node labels, pools and resources](node-labels-and-pools.md).

#### Client blocks of Norca

`native_service_discovery`, `usage`, `bus` and `dns` become blocks of the same names in the client block of `norca.hcl`, on every node that runs a client and on the machines of the node scaling operator (`node_scaling.client`). A node that sets one of them takes it whole in place of the one of `client_defaults`. A block without a key set writes nothing, and the defaults of Norca apply. The `dns` keys are checked like Norca checks them: `bind` is `host:port`, `domain` a DNS name, `ttl` a Go duration (not negative), `namespaces` names or glob patterns whose first one is a name, and `consul_compat` cannot go with the domain `consul`. The `token` of the `dns` block is not a key of the plan: without it the DNS server reads the catalog with the node's own identity. See the [`client` block](https://bacanoo-io.github.io/norca-doc/docs/configuration/client) and the [`dns` block](https://bacanoo-io.github.io/norca-doc/docs/configuration/dns) of Norca.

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

Norca refuses by default what would give a job power over the node it runs on. `driver_options` says what the jobs of a client may ask for, with one block for each driver. `docker`, `exec`, `java` and `qemu` become the `plugin` block of the driver in `norca.hcl`. These permissions are for every job that can be placed on the node, so give them to the clients of a node pool of their own, whose jobs you trust, rather than in `client_defaults`.

| Key | Default of Norca | What it gives a job |
| --- | --- | --- |
| `docker.allow_privileged` | `false` | Power over the whole node: privileged containers, the namespaces of the node and of other allocations, every device, and containers without their protections (`seccomp`, AppArmor) |
| `docker.allow_devices` | `[]` | The listed devices of the node. An entry is the absolute path of a device, or of a directory for all devices in it; no patterns, and no `:` with a path in the container or permissions. A disk gives a job all data on it, and `/dev` as much as `allow_privileged` |
| `docker.allow_seccomp_profiles` | `[]` | Containers with the listed seccomp profiles, which can allow system calls that the profile of Docker refuses, up to all of them: what a profile allows is not checked. An entry is the absolute path of one file on the node, without patterns, and a job names the same path (`seccomp=/etc/norca/seccomp/web.json`). The file and the directories above it must belong to root, with no link among them, and nobody else may write to them. The deployer does not put it there: use a [script](host-packages-and-scripts.md) or the image of the machine |
| `docker.allow_credential_specs` | `[]` | On Windows, containers with the listed credential specs, and with each the domain account that it names: the job can reach what that account can reach in the domain. An entry is the value that a job gives after `credentialspec=`: `file://web.json` for a file in the `CredentialSpecs` directory of Docker, `registry://web` for a value of the registry; no patterns. The deployer does not put them there. A job brings a spec of its own (`raw://`) only with `allow_privileged` |
| `docker.allow_caps` | the default capabilities of a container | The Linux capabilities that a container may have. `sys_admin`, `sys_module`, `sys_ptrace` or `all` give power over the node |
| `docker.allow_runtimes` | `[runc, nvidia]` | The runtimes of the Docker daemon that a job may name in `runtime`. A runtime runs as root on the node, and one that isolates less than `runc` gives a job that much more. The list takes the place of the default: a task with a GPU needs the GPU runtime (`nvidia`) in it |
| `docker.allow_log_drivers` | every log driver | A limit, not a permission: the log drivers of Docker that a job may choose in `logging`, such as `json-file`. The Docker daemon itself, as root, connects to where the options of a driver say. Without the list a job may choose every driver. With it, `logging` with options needs the `type` too |
| `docker.verify_image_access` | `false` | A limit, not a permission: with `true` each start of a task asks the registry whether the credentials of the task, or without them those of the node (`docker.auth`), may have the image. Without it a job runs every image that another job has pulled to the node, also a private one. A task does not start while the registry cannot be reached, and not with an image that is given by its ID |
| `docker.auth.config_file`, `docker.auth.helper` | none | Every image that these credentials may pull, for the tasks that give no `auth` of their own: also images that the author of the job has no access to. See [Registry credentials](#registry-credentials) |
| `docker.volumes.enabled` | `false` | Every file of the node: a job may mount any path into its container and write there |
| `exec.allow_caps`, `java.allow_caps` | the default capabilities of the driver | The Linux capabilities that a task may ask for with `cap_add`; as for `docker` |
| `exec.allow_host_pid_mode`, `java.allow_host_pid_mode` | `false` | The processes of the node: a task with `pid_mode = "host"` sees them all, with their arguments, and can signal those of its user. A task of `root` with it still reaches much of the node: allow both only to jobs that you trust as the node itself |
| `exec.allow_host_ipc_mode`, `java.allow_host_ipc_mode` | `false` | The shared memory and semaphores of the node: a task with `ipc_mode = "host"` can read and change those that its user may |
| `qemu.image_paths` | none | The images in these directories, and in the directories below them, beside those in the allocation. Absolute paths, no patterns. With it, each task has to name the `format` of its image (`raw`, `vdi`, `vhdx` or `vpc`), is refused with `args` unless `args_allowlist` is set too, and QEMU gets no environment variables of the job |
| `qemu.args_allowlist` | every argument | A limit, not a permission: the options of QEMU that a job may give in `args`, such as `-smp`. Without it a job can give QEMU any option, and so any file or device that QEMU can open |
| `exec2.allow_root` | `false` | Tasks with `user = "root"`. The sandbox stays, but the files that it opens to a task are open with the rights of root |

- A key that is not set is not written, and the default of Norca applies. `allow_caps: []` is another value than no key: no capabilities at all. So is `allow_runtimes: []`: a job may name no runtime, and gets the default one of the daemon; a task with a GPU does not start then. `args_allowlist: []` and `allow_log_drivers: []` are refused, because Norca reads an empty list as "every one".
- A node that sets the block of a driver takes that block whole in place of the one of `client_defaults`; the other drivers keep theirs. So a node refuses what the defaults allow with `allow_privileged: false`, or with an empty block (`docker: {}`), and gets no permission that its own block does not name. The limit goes the same way: a `qemu` block of the node without `args_allowlist` allows every argument again, and a `docker` block without `allow_log_drivers` every log driver. In an [inventory directory](inventory.md#which-value-counts) the blocks are joined key by key instead, so a node refuses there with the key itself (`allow_privileged: false`).
- `validate` checks paths and the names of capabilities (`net_raw`, `NET_RAW` and `CAP_NET_RAW` are the same), because an agent does not start with a plugin configuration that is wrong. It cannot check the kernel: the agent of a node whose kernel does not know a capability in `allow_caps` of `exec` or `java` does not start.
- Options of a driver that is not in `drivers` are not written, and `validate` warns about them. On Windows `allow_devices` and `allow_seccomp_profiles` are not written, and on Linux `allow_credential_specs` is not, with a warning.
- `exec2.allow_root` is written as the client option `user.checked_drivers`, without `exec2` in it.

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

`docker.auth` has the credentials with which the Docker driver of a node pulls the images of private registries. Use an account that can only pull, and only what every job of the node may have: `verify_image_access` does not keep a job from the images that these credentials may pull.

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

- `config_file` is a local file (relative to the plan) in the form of the `config.json` of Docker; it may be encrypted with the master key (`!enc:`). `apply` reads it on the machine of the deployer, checks it before it changes a node, and uploads it as `docker-auth.json` into the TLS directory of the nodes whose client runs Docker, readable for root only. `norca.hcl` has only its path. When the settings of a node have none any more, `apply` removes it after the agent runs with the new configuration.
- The driver reads the file for each image that it pulls, so an `apply` with new credentials does not restart the agent.
- Look into the file: when Docker keeps its credentials in a store of the desktop, `config.json` has only the name of that store in `credsStore`, and the node would need its program. `credHelpers` and `credsStore` name helpers that must be on the node.
- `helper` is the name of a credential helper on the node: `ecr-login` for the program `docker-credential-ecr-login`, which must be in the `PATH` of the agent. It runs as root. The deployer does not install it. With both keys the driver asks the helper for the registries that the file has no credentials for.
- The machines of the node scaling operator get no file of the plan: `config_file` is not written for them, and `validate` warns. Give `node_scaling.client` a `docker` block of its own, with the `helper` of an image that has one.

### node_pools[]

| Key | Description |
| --- | --- |
| `name` | Pool name (not `all` or `default`: Norca does not let its own pools change) |
| `description` | Description |
| `meta` | Pool meta |

`validate` warns about each pool: it belongs in `shared/node-pools/<name>.pool.hcl` of a
[workbook](workbook.md#next-to-a-node-plan), whose first run takes it over with `--adopt` (`apply --adopt` for the
plan's `workbook` block).
