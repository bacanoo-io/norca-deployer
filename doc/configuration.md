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
| `federation` | | Multi-region settings |
| `consul` | | A Consul agent on every node; without it the agents do not use Consul |
| `host_packages` | | Packages of the Linux nodes, one block per package manager (`apt`, `dnf`, `apk`) |
| `libvirt` | | libvirt, QEMU and KVM on the VM hosts, and live migration between them over TLS |
| `hosts` | | Names in `/etc/hosts` of the Linux nodes: the servers and hosts of your own |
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
| `region` | `global` | Region of every node in the plan: letters, digits, `_`, `.` and `-` (not first) |
| `datacenter` | `dc1` | Default datacenter; `inventory.*.datacenter` overrides it. Letters, digits, `_`, `.` and `-` (not first) |

## release

| Key | Default | Description |
| --- | --- | --- |
| `version` | `v0.1.0` | Release tag with its `v` (`v1.2.3`) for `official` and `custom-url` |
| `source` | `official` | `official`: GitHub release archive verified with `SHA256SUMS` (Alpine nodes get the `_musl` archive). `custom-url`: same layout under `download_base_url`. `local-path`: binary or archive from the operator machine. `host-package`: the binary comes from a package installed by `host_packages` (apt, dnf or apk) |
| `download_base_url` | GitHub releases of Norca (`official`) | Base URL for `official` / `custom-url`; required for `custom-url` |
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
| `download_base_url` | GitHub releases of containernetworking/plugins (`official`) | For `official` / `custom-url`; required for `custom-url` |
| `local_archive_path` | | Archive for `local-path`; `{arch}` is replaced |
| `checksum_sha256` | | Optional digest of the archive; valid only while the plan needs the archive of one architecture, as `release.checksum_sha256` |
| `checksums_sha256` | | Optional digest per architecture: `linux_amd64`, `linux_arm64`, ... (no `_musl`: the plugins serve every C library). A missing one is checked with the `.sha256` file next to the archive. Not together with `checksum_sha256` |

## upgrade

| Key | Default | Description |
| --- | --- | --- |
| `max_parallel_clients` | `1` | Clients restarted at the same time |
| `health_timeout` | `180` | Seconds a restarted agent has to become healthy |

## paths

`paths.linux` and `paths.windows` take `bin_dir`, `config_dir`, `data_dir`, `log_dir`, `tls_dir`, `cni_bin_dir`, `cni_config_dir` and `apps_dir`. The defaults are listed in [Networking and tuning](networking-and-tuning.md#paths-and-volumes). A node can override them with `path_overrides`.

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
| `firewall.extra_ports[]` | | Static workload ports: `port`, `proto`, `cidrs`, `roles` |
| `setup_logrotate` | `false` | Agent log file in `log_dir` with rotation |
| `windows_long_paths` | `false` | `LongPathsEnabled` and execution policy on Windows |
| `file_descriptor_limit` | `65536` | `LimitNOFILE` of the systemd unit |
| `cni_mtu_mode` | `auto` | Reserved; not applied yet |

See [Networking and tuning](networking-and-tuning.md#firewall) for the firewall rules.

## network

| Key | Default | Description |
| --- | --- | --- |
| `bind_address` | | Listen address: an IP address or a go-sockaddr template (`{{ GetPrivateIP }}`); empty: the cluster address of each node; HTTP also listens on `127.0.0.1` unless the address is a wildcard or `127.0.0.1` |
| `dynamic_ports.min` / `dynamic_ports.max` | 20000 / 32000 | Allocation port range; the firewall opens the same range. It must not hold a port of the agent (`network.ports`) |
| `ports.http` / `ports.rpc` / `ports.serf` | `4646` / `4647` / `4648` | Agent ports |
| `ports.bus` / `ports.bus_cluster` | `4649` / `4650` | Ports of the system bus of the servers (NATS embedded in Norca): consumers, and the routes between the servers |
| `ports.bus_leafnode` | `4652` | Port of the leaf nodes of the system bus, written and opened with `bus.leafnodes` |
| `interface_prefix` | | Advertise the address of the first interface whose name starts with this |
| `interface_suffix` | | Same, matching the end of the name |
| `vpn.enabled` | `false` | Use the VPN interface settings below for the advertise address |
| `vpn.interface_name` | | Exact interface name (e.g. `wg0`) |
| `vpn.interface_prefix` / `vpn.interface_suffix` | | Interface name match |
| `advertise_mode`, `vpn.cidr_filter`, `vpn.fallback_to_default` | | Reserved; not applied yet |

## security

| Key | Default | Description |
| --- | --- | --- |
| `tls_enabled` | `false` | mTLS for HTTP and RPC |
| `verify_server_hostname` | `false` | Check role names on RPC |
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
| `acl.management_token_output` | `.norca-deployer/management-token` (regional mode: `.norca-deployer/management-token-<region>`) | Token file; in the [regional mode](multi-region.md#regional-mode) each region needs a file of its own |
| `acl.policies[]` | | `name`, `description`, `rules` (the policy; a block in HCL) or `rules_file`, `job` (`namespace`, `job_id`, `group`, `task`); see [ACL policies](secrets-and-policies.md#acl-policies) |
| `auto_generate_certificates` | | Reserved; certificates are always generated when TLS is on |

See [Security](security.md).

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
| `retention.keep_hourly`, `keep_daily`, `keep_weekly`, `keep_monthly` | Snapshots to keep |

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

## federation

| Key | Description |
| --- | --- |
| `authoritative_region` | Region that owns the ACLs (required unless `origin` is set; with `origin`, empty or the own region) |
| `join` | Servers of other regions: `host` or `host:serf_port` |
| `replication_token_file` | Management token of the authoritative region; required in a replica region with ACLs, refused in the authoritative region (its servers get its own management token as `acl.replication_token`) |
| `origin` | Region that publishes the configuration package. **Setting it turns the regional mode on**: every region is its own cluster and the other regions mirror the origin |
| `regions` | Every region of the federation, the origin and this region included, without repeats. All plans of a directory list the same set |
| `labels` | Labels of this region (a map of strings) |
| `weight` | Weight of this region, 0 or more |
| `allowed_kinds` | Object kinds, beyond the built-in ones, that the package may carry into this region; a built-in kind counts only in its own group, so a built-in kind name in another group (for example `example.io/Tenant`) must be listed here too, by its bare name (`Tenant`): an entry is a kind name and allows that name in every group |
| `cidrs` | Networks of the other regions (CIDRs or addresses). They may reach Serf WAN (`ports.serf`), RPC (`ports.rpc`) and the bus leaf port (`ports.bus_leafnode`) of the servers, and nothing else; `cluster_cidrs` stays as it is. Empty with `tuning.apply_firewall_rules`: `validate` warns, because a firewall that denies by default then keeps the regions apart |
| `trusted_keys` | Files, relative to the plan, each with one PEM public key of a publisher (ECDSA, the `.pub` file of `rigger key generate`): the configuration package must be signed by one of them. **With them `apply` writes the configuration binding of the region**, the Binding `federation` of `norca-system`, after the Rigger stack; without them it writes none. A file that does not read, or holds anything but one such key, is an error that names it |
| `apply_mode` | Policy mode of the configuration binding: `apply` (the default), every package after the first applied one applies by itself; `plan-only`, every package stops at its plan. Needs `trusted_keys` |
| `adopt` | `true` writes `adopt = true` into the configuration binding: the package may take over resources of the region that no release owns. `false` (the default) leaves the binding's `adopt` as it is, so one set on the object stays. Needs `trusted_keys` |
| `binding_without_keys` | What `apply` does when the plan gives no `trusted_keys` and the region has a federation Binding `federation` of `norca-system`, which the region goes on with under keys the plan does not name: `warn` (the default) prints a warning and goes on; `refuse` stops with an error before the steps on the running cluster. Any other value is refused. Does not need `trusted_keys`. Without a management token the Binding is not read, and `apply` warns in both modes |

The regional mode needs, in every plan: `security.tls_enabled`, `security.acl.enabled` and `security.pki.spiffe.trust_domain` written out (not derived from `metadata.name`), the same in every region. **`security.verify_server_hostname` defaults to `true` in this mode**; a written `false` is accepted with a warning. A plan with `join` also needs `security.pki.ca_cert_path` and `ca_key_path`: without them the region would generate a CA of its own, which the other regions do not trust.

`trusted_keys`, `apply_mode`, `adopt` and `binding_without_keys` belong to the regional mode: `validate` refuses them without `origin`. Without `trusted_keys`, `validate` and `plan` warn that `apply` writes no configuration binding and say what it does about one the region has. `apply` sets only these keys of the binding (and `tokens.default`, and `policy.prune = true`, so that a package that drops a module removes its release while what stops work stays held until `--prune-guarded`) and keeps the rest of the object, the `sync_request` and `prune_guarded_request` of a person included; a binding whose keys already match is not written. The binding's kind is registered by the module `norca/norca-gitops`, which the plan's [`rigger`](#rigger) stack installs: `validate` warns when the plan has `trusted_keys` and its stack has no module of it.

See [Multi-region](multi-region.md).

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

A node takes only the block of its package manager (`apt` on Debian and Ubuntu, `dnf` on RHEL, Rocky Linux and AlmaLinux, `apk` on Alpine). A key of another block's repositories (`suite` in `dnf`, `baseurl` in `apt`, `tagged` in `apt`) is an error, and so is `repository` in a package of `apt` or `dnf`. The lists `repositories` and `install` directly under `host_packages` are refused: they belong into `apt`.

See [Host packages and scripts](host-packages-and-scripts.md).

## hosts

Names in `/etc/hosts` of the Linux nodes, in a section of the deployer; Windows nodes are left out. See [Names in /etc/hosts](networking-and-tuning.md#names-in-etchosts).

| Key | Default | Description |
| --- | --- | --- |
| `servers` | `false` | Every master: its `hostname` at its `cluster_address` (or `host`), which must be an IP address |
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
| `timeout` | `600` | Seconds; then the script is stopped (on Windows with the processes it started) and the node fails |
| `always` | `false` | Run on every apply |

## secrets

| Key | Default | Description |
| --- | --- | --- |
| `store` | `builtin` | `builtin` or `external` (secrets of the built-in store are then skipped) |
| `bootstrap[]` | | `type` (`secret`, `variable`), `path`, `namespace`, `items`, `overwrite`; see [Bootstrap secrets](secrets-and-policies.md) |

## namespaces[]

Namespaces `apply` creates after the cluster is up, before the secrets and the Rigger stack. The namespace
`norca-system` of the operator modules is always created (description `Norca operators`); this list
adds more, or lists `norca-system` to manage its description and meta. An existing namespace gets
the description and meta of the plan and keeps its other settings; a namespace is never deleted.
See [Namespaces](secrets-and-policies.md#namespaces).

| Key | Default | Description |
| --- | --- | --- |
| `name` | | Letters, digits and `-`, up to 128 characters; each name once |
| `description` | | Up to 256 characters |
| `meta` | | Key/value pairs |

## rigger

| Key | Default | Description |
| --- | --- | --- |
| `stack_dir` | | Directory of the stack (`stack.hcl`, `rigger.lock.hcl`), relative to the plan |
| `stack` | | The `stack.hcl` written in the plan (a `stack { ... }` block in HCL); excludes `stack_dir` |
| `values` | | Values files (`-f`), relative to the plan; only with `stack_dir` |
| `vars` | | Variables (`-var name=value`); only with `stack_dir` |
| `prune` | `false` | Destroy the releases removed from the stack |
| `pass_nodes` | `false` | Give the stack the nodes of the inventory as the variable `deployer_nodes` (a map by hostname: `address`, `host`, `role`, `node_pool`, ...); only with `stack_dir`, whose `variables.hcl` declares it. See [The nodes of the inventory](rigger.md#the-nodes-of-the-inventory) |
| `run_on` | `server` | Where the program runs: `server`, `norca rigger` on the first server, on a copy of the stack; `local`, the `rigger` program on the operator machine |
| `mode` | `embedded` | Who applies the stack: `embedded`, the servers, to which the program sends it (`-server`); `standalone`, the program |
| `binary` | `rigger` | The rigger program of `run_on: local`: a bare name is looked up on the `PATH`, a path (with a `/`) is relative to the plan file; refused with `run_on: server` |
| `sync_registries` | | Rigger registries of the cluster that the servers sync before the stack is applied (`global` is the global registry); only with `mode: embedded` |
| `gitops` | | GitOps bindings: stacks of repositories, see [gitops](#gitops). The section may hold them alone, without `stack` or `stack_dir` |

**The stack is applied in the region its own `rigger` block names** (`global` when it names none), so a plan of another region needs it there. `stack_dir` is a directory of its own, not the one of the plan. See [Rigger stacks](rigger.md).

## gitops

Under `rigger.gitops` or the top-level `gitops`. A binding is an entry of `bindings` with a `name`, or in HCL a `binding "<name>"` block. When both blocks are there, the daemon runs the bindings and the notifications of the enabled ones and takes `debounce_duration` and `log_buffer_size` from the enabled block that sets them; two enabled blocks with different values, or a notification name in both, are an error.

| Key | Default | Description |
| --- | --- | --- |
| `enabled` | `false` | Run the bindings |
| `debounce_duration` | `5s` | Pushes within it become one run of the daemon |
| `log_buffer_size` | `200` | Entries of the log of the daemon |
| `notifications[]` (`notification "name"` in HCL) | | Outgoing webhooks of the daemon, see [Notifications](gitops.md#notifications) |
| `notifications[].url` | | Where the notification is posted; a secret (`!enc:`, `!file:`), an http or https URL |
| `notifications[].format` | `json` | `json`, `slack` or `mattermost` |
| `notifications[].events` | all | Of `applied`, `failed`, `degraded`, `drifted`, `healed`, `image-updated`, `image-failed`, `awaiting-approval`, `rejected` |
| `notifications[].bindings` | all | The bindings whose events are sent |
| `bindings[].name` | | Name of the binding; each name once |
| `bindings[].namespace` | `default` | Namespace the stack is sent to: the one of its `rigger` block |
| `bindings[].region` | the region of the server asked | Region the stack is sent to: the one of its `rigger` block |
| `bindings[].values` | | Values of the variables of the stack; they win over `values_files` |
| `bindings[].source` | | A published stack instead of a repository: `<namespace>/<name>` in the global registry, `<name>` in another; see [A published stack](gitops.md#a-published-stack) |
| `bindings[].version` | newest | Version constraint of the published stack |
| `bindings[].registry` | `global` | Registry of the published stack |
| `bindings[].values_files` | | Values files (`*.vars.hcl`) of the fetched subpath, merged in their order; not of a workbook binding |
| `bindings[].sync_registries` | | Registries the servers sync before the plan, in this order; a failed sync stops the run |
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
| `prune_jobs`, `prune_data` | `false` | Also allow the deletes of jobs (purged) and of Variables, CSI volumes and Consul KV keys, with `prune` |

An ACL policy of `security.acl.policies`, a secret or Variable of `secrets.bootstrap`, or the stack of the `rigger`
section that the workbook has too stops the stage before anything is sent: two tools never own one object.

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

`inventory.masters` lists the servers (at least one), `inventory.clients` the dedicated clients, and `inventory.decommission` the nodes to remove (see below). Each server or client entry:

| Key | Default | Description |
| --- | --- | --- |
| `host` | | SSH address (required, unique) |
| `hostname` | | Node name (unique) |
| `platform` | `linux` | `linux` or `windows` |
| `arch` | `amd64` | `amd64`, `arm64`, `arm` or `386` |
| `cluster_address` | `host` | Address used by the other nodes |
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
| `connection` and other node keys | from the installed list | Required for a node not in the list. An entry with its own `connection` keeps the `ssh_port` and `host_key_checking` of the installed node when it does not set them; the node keys it does not set (`platform`, `arch`, paths) are the installed node's, and for a node not in the list the defaults of a node |
| `drain_deadline` | `600` | Seconds a client's allocations have to move |
| `purge_data` | `false` | Also delete `data_dir`, `log_dir` and `apps_dir` |
| `unreachable` | `false` | The machine is gone for good: it is taken out of the cluster without a connection to it, nothing is uninstalled, and it is forgotten. Without it a node that cannot be reached fails the `apply`. Cannot be combined with `purge_data` |

### connection

| Key | Default | Description |
| --- | --- | --- |
| `mode` | `ssh` | `ssh` or `local` (the operator machine itself) |
| `ssh_user` | | SSH user |
| `ssh_port` | `22` | SSH port |
| `ssh_key_path` | | Private key file, relative to the plan (`~` is expanded) |
| `ssh_private_key` | | Private key inline (may be `!enc:`) |
| `ssh_key_passphrase` | | Key passphrase (may be `!enc:`) |
| `ssh_password` | | Password (may be `!enc:`) |
| `become` | `false` | Run the commands as root with `sudo` or `doas` (Linux only; nothing is needed when `ssh_user` is root) |
| `become_method` | detected | `sudo` or `doas`; without it `sudo` when the node has it, else `doas` |
| `become_password` | | sudo password (may be `!enc:`), given to sudo on stdin and never to the command itself; not with `doas`, which does not read one |
| `host_key_checking` | `tofu` | `tofu`, `strict` or `off` |
| `known_hosts_file` | | Known hosts file for `strict`, relative to the plan (`~` is expanded). A `@cert-authority` line trusts the host certificates its authority signed (the connection asks for the certificate); with `tofu`, a host certificate of an authority not in the file is trusted by its key, which is recorded as a plain key |

### server_settings

| Key | Default | Description |
| --- | --- | --- |
| `role` | `voter` | Role of the server in the Raft cluster: `voter`, `standby` (gets a vote only when a voter fails, with [`autopilot.target_voters`](#autopilot)) or `observer` (never votes); see [Server roles](server-roles.md) |
| `bootstrap_expect` | number of masters with the role `voter` | Must equal the number of masters with the role `voter` |
| `raft_multiplier` | `1` | Raft timing multiplier, `1` to `10` |
| `log_level` | `INFO` | Agent log level: `TRACE`, `DEBUG`, `INFO`, `WARN`, `ERROR` or `OFF`, in any case |
| `extra` | | HCL appended inside the server block (an `extra { ... }` block in HCL) |

### client_settings

| Key | Default | Description |
| --- | --- | --- |
| `drivers` | `[docker, exec]` | `driver.allowlist`. A name that is no built-in driver of Norca (`docker`, `exec`, `exec2`, `java`, `qemu`, `raw_exec`) is a warning of `validate`: fine for a driver plugin |
| `enable_raw_exec` | `false` | Enable the `raw_exec` plugin |
| `raw_exec_allowed_devices` | | Devices `raw_exec` tasks may use beyond the default ones (cgroups v2 filters them): paths under `/dev`, e.g. `[/dev/fuse]` for FUSE mounts, or `["*"]`; written as `allowed_devices` of the `raw_exec` plugin |
| `network_interface` | | Interface for allocation addresses |
| `gc_disk_usage_threshold` | | Allocation GC threshold in percent |
| `native_app_volumes.enable_defaults` | `false` | Native application host volumes under `apps_dir` |
| `custom_host_volumes[]` | | `name`, `path` (absolute), `read_only`, `owner`, `mode` |
| `node_class` | | `${node.class}` |
| `node_pool` | `default` | Node pool of the node |
| `meta` | | Labels `${meta.<key>}` |
| `host_networks[]` | | `name`, `interface` or `cidr`, `reserved_ports` |
| `reserved` | | `cpu`, `memory`, `disk`, `reserved_ports` |
| `drain_on_shutdown` | | `deadline` (default 1h), `force`, `ignore_system_jobs` |
| `extra` | | HCL appended inside the client block (an `extra { ... }` block in HCL) |
| `cni_subnet`, `cni_plugins` | | Reserved; not applied yet |

`client_defaults` takes the same keys; see [Node labels, pools and resources](node-labels-and-pools.md).

### node_pools[]

| Key | Description |
| --- | --- |
| `name` | Pool name (not `all` or `default`: Norca does not let its own pools change) |
| `description` | Description |
| `meta` | Pool meta |
