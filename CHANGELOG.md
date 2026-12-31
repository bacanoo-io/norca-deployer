# Changelog

All notable changes of norca-deployer. Each release is a tag `v<version>`; the section of a tag is the text of its
GitHub release.

## Unreleased

### Added

- `node_pools` in `libvirt`, `vm` and the entries of `storage`: these blocks select nodes by their node pool, beside the
  names in `hosts`. A plan with many machines needs no long list of names any more. A pool without a node of the
  inventory is an error. A Windows node of a pool is left out, and so is an arm64 node for `vm`. `plan` and `validate`
  show how many nodes each of these blocks selects, with the first names, and `selected_nodes` of `-o json` has all of
  them. See [Select nodes by their pool](doc/node-labels-and-pools.md#select-nodes-by-their-pool).
- `storage`: the deployer makes a file system (`xfs` or `ext4`) on an empty disk of a Linux node and mounts it before it
  makes the directories of Norca, so `data_dir` can be there. A disk is given by its identity (`/dev/disk/by-id/`), in
  the entry or in `storage_devices` of a node. The deployer formats a disk only when each of eleven checks says that it
  is empty, and checks again in the script that formats it. Everything else, also a check that fails or does not answer,
  stops the `apply` before the first change on any node, and there is no option that forces a format. Only the packages
  of the tools for the checks (`util-linux`, `findutils`, `xfsprogs`, `e2fsprogs`) come earlier, if a node lacks them. A
  disk that two nodes see is refused too. `adopt: true` takes over a file system that is there already. `plan` shows
  each format as `FORMATS`, with the model, the size and the serial number of the disk, and `status` shows what is
  mounted. A decommission unmounts the file systems and never deletes what is on them, also with `purge_data`. See
  [File systems on disks](doc/storage.md). The example script `prepare-data-disk.sh` is gone, because it formatted a
  disk also when `blkid` could not read it.
- `vm`: the plan turns the VM driver of Norca on, on nodes that the `libvirt` block prepares. The block names the
  pools (`pools`: directories for the disks of the VMs) and the place and size of the images (`image_cache`). `apply`
  makes the directories for root with the mode 0711 and writes the settings into `norca.hcl`. It never deletes a pool,
  also not with `purge_data`. While the file system of a pool is not mounted, `apply` stops before any change, because
  VMs would fill the disk of the system. It also stops when another file system is mounted over a pool, and when a
  pool leaves the plan and VMs have disks in it. It warns if nothing is left of a pool. An empty file `norca-pool`
  says that a pool has a new place. On the nodes of the block, `max_kill_timeout` is 5 minutes if the plan does not
  set it, because the 30 seconds of the agent can be too short to shut down a guest. The kernel module `tun` is loaded
  before the agent starts, and `/etc/modules-load.d/norca-vm.conf` loads it at each boot: the driver takes no VMs
  without `/dev/net/tun`, which Alpine does not make by itself. An arm64 node is an error before any change, and
  without `/dev/kvm` a warning says that the driver takes no VMs there. The block needs a Norca release with the VM
  driver. See [The VM driver](doc/libvirt.md#the-vm-driver).
- `norca-deployer import` takes over a running cluster that has no plan, or whose plan or local state is lost. It logs in
  to a server and to each node, reads the configuration of the agents, and writes a new directory: the plan with its
  inventory, the CA, the gossip key, the token, the host keys and the list of installed nodes. It changes nothing on the
  nodes. At the end it compares the nodes with the new plan and writes the result into `IMPORT.md`, with the settings
  that have no place in the plan. The secrets are written encrypted, so it needs a master key. Without the key of the CA
  the nodes can be changed, and no node can be added before `pki rotate-ca --lost-key`. `--ssh-port` names another port
  than 22 for all machines, and the plan gets it. A directory of a node goes into the plan only when the node says that
  everything in it is of Norca. For the others the plan has the default of the deployer. The file systems that the
  deployer made (`storage`) come back into the plan from their records on the nodes. A cluster to which an apply would
  do harm is refused, with the reason: for example one with TLS on a part of the nodes, or in the middle of a rotation of
  its CA, or while a restore of the region is not over. `IMPORT.md` names the workbook and the Rigger stack that wait
  since a restore, with the commands that end it. See [Taking over a running cluster](doc/import.md).
- `norca-deployer restore`: leads from empty servers to the state of a backup, after the loss of all servers. It checks
  the whole backup on your machine before it changes a server, starts one server alone with a closed RPC port, puts the
  state of the backup into it, and then lets the other servers and the clients in. Before that it pauses the GitOps
  bindings, the workbook of the plan and the Binding objects of the operator, so that nothing puts the newer state of
  Git over the restored one. It reads the backup with the login, the region and the CA of the destination in the plan,
  or with those that you give. Its report names what waits for you. A run that fails goes on when you run the command
  again. While a restore is not over, an `apply` for the same region stops before its first change, also one from
  another directory. `status` and `plan` say so too. The first `apply` after the end of a restore opens the RPC port of
  a server that is still closed, and says it. See [Restore a cluster from a backup](doc/restore.md).
- `backup.destination.auth` is the login of the store of the backups: keys in the plan, a profile of an AWS credentials
  file beside it, or, as before, what the servers find by themselves. Keys and file can be encrypted with the master
  key. The servers get the login in a file that only root can read, and `norca.hcl` never has it. A new login restarts
  the servers one by one. `apply` and `plan` ask each store from each server, with a request that only reads: a wrong
  login, a bucket that does not exist or a certificate that is not trusted stops an `apply` before its first change. An
  old login stays on the servers until all of them are restarted. The deployer deletes only files that it wrote and that
  `norca.hcl` does not name. Before it replaces a file of a user, it keeps that as `<name>.before-deployer`. If a server
  has a login and the plan has none, `apply` and `plan` warn. `import` takes the login and the CA of a store into the
  new plan. See [The login of a destination](doc/configuration.md#the-login-of-a-destination).
- The `backup` block has the other settings of Norca: several destinations (`destinations`, in HCL a repeated
  `destination`), `region`, `ca_file`, `sse`, `kms_key`, `prune` and recipients of its own for a destination,
  `interval`, `jitter`, `timeout`, `retry_interval`, `part_size`, `upload_concurrency`, `include_keyring`,
  `verify_checksum`, `browse_cache_ttl`, `approval_ttl`, `retention.min_keep` and `retention.keep_failed`. `validate`
  checks them as Norca does, with the recipients, the addresses of the stores and the names of the buckets, because one
  wrong destination ends the backups to all of them. See [backup](doc/configuration.md#backup).
- `norca-deployer pki send-ca` gives the cluster CA over SSH to machines that are no nodes of the plan, such as
  monitoring, the computer of an operator or a client that somebody joined by hand. The machines are in
  `security.pki.ca_copies`, or in `--to [user@]host[:port]:/path`. CAs of others and text in the same file stay, one
  copy of the old file is kept, and `restart` names a service that restarts after a change. A machine with
  `client: true` also gets a new certificate and a restart of its agent. When the agent reaches the servers again with
  its new files, a rotation of the CA does not wait for `--ca-rotation-confirm` because of it. A client that lost the
  servers because it has only an old CA of the cluster gets them back, for example after a `restore` that made a new CA.
  A client that sees the leader of another cluster, or that lost its servers and names none of the plan, stays as it is.
  With `cli: true` a machine also gets `certs/cli.pem` and its key, the certificate of the operator for
  `security.verify_https_client`. The command follows a link only if nobody else than an administrator, the login or the
  owner of the file can change it, and names what a run that was cut off left there. `--show` says who has which CA and
  changes nothing. During a rotation `apply`, `plan` and `status` name who is behind. While a `restore` is not over, the
  command sends nothing. See [Machines outside the plan](doc/ca-rotation.md#machines-outside-the-plan).
- `doc/commands.md`: every command of `norca-deployer` with its parameters and flags, the global flags and the exit
  codes. The page comes from the help texts of the program, and a test fails when they differ. The README names the
  commands and links to it.
- `AGENTS.md` and `CLAUDE.md` with the facts that a coding agent needs in this repository, and `.claude/settings.json`,
  which names the plugins with the skills for the work here.
- `apply` remembers the nodes that it decommissioned, in the list of installed nodes (`removed` in
  `.norca-deployer/nodes-<region>.json`). So each entry of `inventory.decommission` can stay in the plan: a later
  `apply` says that the node was decommissioned earlier, and does not connect to its machine. With a login of its own
  in the entry, each `apply` uninstalled Norca from the machine again and, with `purge_data`, deleted the directories
  again, also when the machine was a node of another cluster by then. Without `role` it stopped. If `purge_data` comes
  into the entry after the removal, `apply` and `plan` name the directories that stayed, and nothing is deleted. The
  deployer forgets the removal when it installs a node of the name again, and after an `apply` without `--limit` when no
  entry names the node any more.
- Before a decommission changes anything for a node, it looks whether the machine is still this node. `apply` stops at
  a machine whose CA is another one than that of the plan, or whose `norca.hcl` has another `region` or `name`: it
  belongs to another cluster, or is another node by now. It also stops at a machine that has the service or a running
  agent of Norca, but no `norca.hcl` in the directories of the node, and at one whose service or running agent uses a
  configuration in another directory: `path_overrides` in the entry names the right directories, also in an entry without
  a login. If the old node is gone, `unreachable: true` takes it out of the cluster and leaves the machine alone. When a
  part of this cannot be compared, for example because `norca.hcl` or the service cannot be read, a warning says what is
  missing, and Norca is uninstalled. On a machine without Norca nothing is uninstalled: the node leaves the cluster,
  `purge_data` deletes nothing, and a warning names the directory of the deployer and the libvirt setup that stay. If
  an `apply` only began to install the node, the machine is still that of the node, and what the `apply` left there is
  removed. `plan` shows all of this. The uninstall removes the service first, and the CA and `norca.hcl` last, so an
  `apply` after one that broke off goes on with it.
- `inventory.dir`: the machines of a plan in a directory, which the plans of all regions can share. A plan reads the
  files of its own region (`<dir>/<region>/`, in HCL, YAML or JSON) and the files `defaults` of the directory and of
  the region, with what all nodes, the servers or the clients have in common. Blocks are joined key by key, and a
  written value counts, also `false`. A region without a directory and a file at a place that no plan reads are
  errors, and every error about a node names its file and entry. `norca-deployer plan` shows them for each node (the
  key `source` in JSON). An unknown key in the `inventory` block of a plan is answered with the keys that it has. See
  [Inventory directory](doc/inventory.md).
- `inventory.bastions`: machines with SSH through which the deployer reaches nodes that are not open to it. A node names
  one in `connection.bastion`. The deployer logs in to the bastion and opens the connections to its nodes from there,
  or, with `connection.forward_port`, connects to a port that the bastion forwards to the node and does not log in. One
  session serves all nodes of a run, and a login that fails is tried once. The keys of the bastion and of the node are
  both checked. Behind a forwarded port, a key that is known for another machine is refused, also with `tofu`, and so
  is a machine that has a revoked key of any type. When a node behind a bastion stops answering, keepalives find it, and
  what waits for it ends with an error. A bastion that is gone from the inventory stops the decommission of its nodes
  before anything is changed, and so do two leaving nodes that are reached in the same way. See
  [bastions](doc/configuration.md#bastions).
- `variables`: values that a plan needs in many places, such as the network of the nodes, are written once and used as
  `"${var.name}"`, in HCL, YAML and JSON. A variable is a text, a number, `true`, `false`, or a list of these. The
  files of `inventory.dir` use the variables of the plan, so a file that all regions share can have a value of each
  region. The texts of another language (`rigger.stack`, `extra`, `rules`) stay as they are, and `$${var.name}` gives
  the text `${var.name}`. A reference to a variable that is not there and a value that does not fit its key are errors
  that show no value, and `validate` warns about a variable that nothing uses. See
  [variables](doc/configuration.md#variables).
- `ssh_agent` and `ssh_certificate_path` in `connection`, in `inventory.bastions` and in a `proxy` block of the type
  `ssh` of the startup configuration: the deployer logs in with a key in an SSH agent, for example of a hardware token,
  or with a user certificate of an SSH CA. The file of a public key in `ssh_key_path` selects one key of the agent. On
  Windows the agent of OpenSSH is used when `SSH_AUTH_SOCK` is not set. The certificate is read again for each new
  connection, so a tool can renew it during a run. `apply`, `plan` and the commands with a proxy check such a login
  before they connect a machine, and end with an error when it cannot work. With `--limit` they check the logins of
  the selected nodes, of the servers and of their bastions. `status` and the check of the nodes by
  `gitops daemon` show the nodes with such a login as not reached, with the reason, and read the others. The daemon also
  starts when a certificate ended or the agent is away, with a warning. A warning tells of a certificate that ends
  within 10 minutes, is not valid yet, does not name the `ssh_user`, or is for a bastion and does not allow port
  forwarding. The deployer asks the agent at most 4 questions at the same time, and the time limit of a login stands
  still while it waits for the agent. See
  [SSH agent and certificates](doc/configuration.md#ssh-agent-and-certificates).
- `programs`: programs that are one file, from an `https` URL or from the operator machine, also out of a `.tar.gz` or
  `.zip`. The deployer downloads each one once, compares its digest and places it in `programs_dir` of the node, a new
  key of `paths` (`/opt/norca/programs`, on Windows `C:\norca-programs`). Only an administrator of the node can write
  there: a directory of the system, one that jobs can write, and one that other users can change are refused, also
  behind a link. A program that runs is replaced too. A record on the node names the files of the deployer: those that
  the plan no longer gives the node are deleted, a decommission deletes all, and a file of somebody else is never
  overwritten. The directory goes too when the deployer made it. A script that names a program in its new key
  `programs` runs again when the program changes. See [Programs](doc/host-packages-and-scripts.md#programs).
- `norca-deployer plan` reads the nodes and the cluster and shows what an `apply` will change: the files with their
  differences, the packages, the commands, the agents that restart with the reason, and the objects of the cluster
  with the plan of the servers for the Rigger stack. It names each check at which the `apply` will stop. It also
  connects to the nodes under `inventory.decommission` and says what goes from each machine, or that the `apply` stops
  there because the node does not answer. It changes nothing on a node and nothing in the cluster, and it shows no
  secret. `--full` shows each line of a difference, and `--token-file` names a file with another ACL token. With
  `--detailed-exitcode` the exit code is 0 without a change, 2 with changes or when something could not be compared,
  and 3 when the `apply` will stop. `-o json` has all of this too. See
  [See the changes first with plan](doc/how-apply-works.md#see-the-changes-first-with-plan).
- `norca-deployer status` shows at a glance how a cluster is: whether Norca runs on each node and in which version,
  the leader, the health and the seal of the servers, the clients, the ends of the certificates and the last backup.
  Each line has the level `ok`, `unknown`, `warn` or `error`. The exit code is 2 with a warning or an error, so a
  monitoring system can run the command, and `-o json` has the values behind each line. A token with `node:read`,
  `operator:read` and `backup:read` is enough. See [Status of a cluster](doc/status.md).
- `--limit` for `apply`, `plan` and `status` selects nodes by name, or by `role`, `datacenter` and `node_pool`. A limited
  `apply` changes only these nodes and nothing in the cluster, and its end names what is left. It never starts a
  cluster, and it stops when a client would get a newer release than a server runs. If nobody can compare the
  releases, it needs `--yes`. A run about clients goes on with a warning and `--yes` when a server does not answer, if
  most servers of the plan answer and one of them knows a leader. `plan --limit` shows what that `apply` will change,
  `status --limit` limits the lines of the nodes and of their certificates, and the JSON documents name the nodes in
  `limited_to`. See [Change only some nodes](doc/how-apply-works.md#change-only-some-nodes).
- `node_drift_interval` in the `gitops` block: `gitops daemon` compares the installed nodes with the plan, as
  `norca-deployer plan` does, when it starts and again this long after the end of each check. It is off without the
  key, and at least `10m`. The daemon reports only, and changes nothing on a node. Each check is an entry with the
  phase `NODES` in the log. The new event `node-drifted` is sent when other nodes than before differ, when a node
  differs in another way, and once when none does any more. The restart that an `apply` leaves open counts when the
  next check finds it too. It belongs to no binding, so a notification with `bindings` does not get it. The metrics
  are `norca_deployer_nodes_drifted`, `norca_deployer_nodes_unreachable`, `norca_deployer_nodes_not_compared`,
  `norca_deployer_certificate_expiry_timestamp_seconds` and `norca_deployer_node_checks_total`. The daemon then needs
  the SSH keys of the nodes, the master key and the state of `apply` (`.norca-deployer` and `certs` beside the plan),
  and does not start without a key that it needs. It does not need the key of the CA. When the files of the plan
  change, each check fails until the daemon is restarted.
- `cluster_interface` of a node, also in the `defaults` of an inventory directory: the name of the network card with
  the address that the other nodes use, in place of `cluster_address`. The deployer reads the address there before the
  first change, and uses it in the lists of the servers, the certificates, `/etc/hosts`, `deployer_nodes`, the firewall
  rules and the migration of libvirt. The run stops when the card is not there or has no IPv4 address, and when two
  nodes have the same address, and the message names the cards of the machine. `plan` shows each address with its card
  (`address`, `address_from` and `address_before` in JSON) and says when it is another one than before. An agent reads
  its card only when it starts, so `apply` restarts the agent of a node whose card has another address since then. If
  the card has no address at that start, the agent stops with a message, and its service starts it again. A server with
  another address restarts before the other servers, and the next one waits until it votes again. If the old address of
  a server can still answer, `apply` keeps its agent stopped until the other servers give that address up, for two
  minutes at most. Norca can move the allocations of a server that is also a client in that time, and a cluster with
  one or two voters has no leader. If the addresses of most servers change together, on their cards or in the plan, and
  the servers have no leader, the run stops before its first change and says how to go back. If the servers of a first
  installation never had a leader, the next `apply` stops their agents and starts them together as a new cluster, so
  a wrong card or address can be corrected in the plan. A warning names the nodes whose address on a card is in none
  of the `cluster_cidrs` when `default_deny` is on. `plan --offline` and `validate -o json` say `wg0, read at apply`.
  See [The address of a node](doc/networking-and-tuning.md#the-address-of-a-node).
- `cluster_network`, for machines whose provider gives the network card its name: the IPv4 range of the cluster network, for
  example `10.8.0.0/16`, in place of `cluster_interface`. The address of a node is the one of the machine in this range, and
  `plan` shows the card that has it. The run stops before its first change when a machine has no address there, or has
  addresses there on more than one card. The bridges that Docker and Norca make for containers, such as `docker0`, do not
  count, for the deployer and for the agent. `network.cluster_network` is one line for all nodes, and cannot stand beside
  the other keys of `network` for the card. It counts for the machines of the node scaling operator too: their agent
  told the servers the first private address of the machine until now. An agent that finds no address in the range
  stops with a message, and its service starts it again. A change from `cluster_interface` to `cluster_network` with the
  same address restarts each agent once. See
  [The address of a scaled machine](doc/node-scaling-machines.md#the-address-of-a-scaled-machine).
- `client_settings.driver_options` (also in `client_defaults` and `node_scaling.client`): what jobs may ask of the
  drivers, which Norca refuses by default. `docker` has `allow_privileged`, `allow_devices`, `allow_seccomp_profiles`,
  `allow_credential_specs` (Windows), `allow_caps`, `allow_runtimes` and `volumes.enabled`, and the limits
  `allow_log_drivers` and `verify_image_access`; `exec` and `java` have `allow_caps`, `allow_host_pid_mode` and
  `allow_host_ipc_mode`; `qemu` has `image_paths` and `args_allowlist`; `exec2` has `allow_root`. They are written as
  the plugin blocks of the drivers. A node takes the block of a driver whole in place of the one of `client_defaults`,
  so it can refuse what the defaults allow. `validate` refuses what the agent refuses, and warns about the options of
  a driver that is not in `drivers`. See [Driver options](doc/configuration.md#driver-options).
- `client_settings.driver_options.docker.auth`: the credentials with which the Docker driver of a node pulls images.
  `config_file` is a local `config.json` of Docker that may be encrypted with the master key; `apply` checks it before
  a node is changed, uploads it to the nodes that need it, and removes it when they have none any more. New credentials
  need no restart. `helper` is the name of a credential helper on the node. See
  [Registry credentials](doc/configuration.md#registry-credentials).
- `backup.signing`: `key_file` is the private key that signs every backup, a local file that may be encrypted with the
  master key; `apply` uploads it to every server and removes it when the plan has none any more. `trusted_keys` are
  local files with public keys: a backup that the servers have no record of is restored only when one of them signed
  it. The keys are checked before a node is changed, and a key with a password is refused. See
  [Signed backups](doc/configuration.md#signed-backups).
- `secret show-token` prints the ACL management token that `apply` stored, and nothing else, so that a shell can give it
  to `NORCA_TOKEN`. Until now no command decrypted this file when a master key exists, although the first steps in the
  documentation read it with `cat`. See [Getting started](doc/getting-started.md#first-deployment).
- `secret encrypt --file <path>` encrypts the whole content of a file and prints only the encrypted value, so that it
  can be written to a file that the plan names, such as `backup.signing.key_file`. The errors of `secret encrypt` no
  longer repeat what was given to it, such as a PEM without `--` before it. A line break at the end of the encrypted
  content is ignored, as it is in a plain file: a `consul.token_file` with one gave the agents a wrong token.
- `options` in `extra` of the client settings is refused: the deployer writes the `options` of the client itself, and
  the agent does not start with two.
- A namespace is not deleted from under its secrets. When a plan would delete a namespace that has secrets or secret
  engines, it says how many of each go with it, and `workbook apply --prune` without `--prune-data` is blocked before
  anything is applied; with `--prune --prune-data` they are deleted with the namespace. The policy option
  `prune_data` of a GitOps binding, of the daemon and of the operator, is the same consent: without it the run fails
  at the plan and names the namespaces. For a workbook binding it also allows the deletes of Variables, CSI volumes
  and Consul KV keys. A saved plan records the secrets, and is stale when others would go now. The
  `rigger` stage of `apply` never deletes secrets. See [Guards and limits](doc/workbook.md#guards-and-limits).
- `autoscaler.apms[].namespaces`: the namespaces whose scaling policies may use the source, as names or patterns. An APM
  with the name `norca` and only `namespaces` in it limits who may use the values of the whole cluster. An empty list is
  refused, as the agent refuses it.
- The `rebalancer` section: the `rebalancer` block of the servers (`enabled`, `dry_run`, `interval`, `max_concurrent_drains`,
  `drain_timeout`, the fragmentation and utilization limits, `node_cooldown`, `node_pools`, `min_pool_nodes`,
  `cancel_on_blocked_evals`, `after_drain`, `scope`), checked with the messages of the Norca agent.
  `max_score_loss` limits how much of the score for its own preferences an allocation may lose by a drain (at least 0;
  without the key the default of the agent, `0.5`, stays).
  `trigger` is what a drain is started for: `fragmentation` (the default) or `blocked`, only to make room for blocked
  work; `blocked` with `after_drain: ineligible` is refused, as the agent refuses it.
  `interval` must be at least `30s`, as in the agent.
- Direct migration of `ephemeral_disk { migrate = true }` data between the clients of a datacenter:
  `network.ports.alloc_migrate` (default 4651), `client_settings.alloc_migrate.mode` (`auto`, `direct`, `relay`; also
  in `client_defaults`), written as `client { alloc_migrate { ... } }` only when not the defaults.
  `apply_firewall_rules` opens the port on the nodes that run a client, from the clients of the same datacenter
  only (`/32` or `/128` each), or from `tuning.firewall.migrate_cidrs.<datacenter>`.
- `client_settings.max_kill_timeout` (also in `client_defaults` and `node_scaling.client`): the longest
  `kill_timeout` a task of the client gets (Norca `client.max_kill_timeout`), a Go duration, written into the client
  block of `norca.hcl` when set. A value that is no duration is refused, as the agent refuses it, and so is the key
  in `extra` as well, since the agent refuses a key that the client block has twice. The stop timeout of a client
  with `drain_on_shutdown.force` uses it; a literal `max_kill_timeout` in `extra` still counts when the key is not
  set.
- `server_settings.worker_shutdown_timeout`: how long a server that shuts down waits for its scheduling workers
  (Norca `server.worker_shutdown_timeout`), a duration, `0` for no wait. A value that is no duration or is
  negative is refused, as the agent refuses it; without the key the agent default, 30s, stays.
- Sections for the blocks of Norca that only `server_settings.extra` and `client_settings.extra` could set,
  checked as Norca checks them and written into `norca.hcl`: `mtls` (the CA of native mTLS: `enabled`,
  `trust_domain`, `leaf_cert_ttl`, `ca_cert_ttl`, `ca_activation_delay`; `mtls.enabled: false` with
  `security.region_links` is an error), `keyring` (the seal: `shares` or `aead`; `validate` warns that a server
  restarted with the shares seal is sealed), `admission` (webhooks; their CA, certificate and key files are read
  on the machine of the deployer, the key decrypted with the master key when it is encrypted, and uploaded into
  the TLS directory of every server), `autoscaler` (with its APM and strategy plugins and `node_scaling`),
  `native_service_discovery` (`default_overflow_fraction`), `rigger.server` (the Rigger limits of the servers) and
  `secrets.server` (the audit file and the operator limits of the secret store) on the servers, and
  `native_service_discovery`, `usage`, `bus` and `dns` in `client_settings`, `client_defaults` and
  `node_scaling.client`. A section without a key writes no block. See the
  [Configuration Reference](doc/configuration.md#mtls).
- `security.region_links` keeps the link CA of region links: `ca: AUTO_GENERATE` with a `ca_dir` that the plans of
  every region share has the first `apply` create the link root there (its key encrypted with the master key when
  there is one), and `apply`, `gitops run` and every hour `gitops daemon` install the link intermediate of the
  region and renew it when less than a third of its lifetime is left or a request is pending; `ca:
  "<certificate>,<key>"` uses an existing root. Only `apply` creates a root, and never for a region that already
  has an intermediate, or whose intermediate the servers dropped because its key was lost (`norca mtls link-ca
  request -force`): a missing root stops the step with the fingerprint of the region's root, a different one
  with both fingerprints. `apply` checks the root key on every run; a plan-only `gitops run` only reports an
  intermediate that is due. A region with links
  needs a name of letters, digits and `-`. See [Region links](doc/multi-region.md#region-links).
- The link root of `security.region_links` with `ca: AUTO_GENERATE` is rotated without an interruption: when a
  third of its lifetime is left (`rotate_root_percent_left`), `apply` or `gitops daemon` prepares the next root in
  `ca_dir`, every run of a region has its servers trust it, the first run after `activation_delay` (default `720h`)
  switches `ca_dir` and the region to it, and the previous root leaves the link bundles a day and
  `previous_root_grace` (default `1h`) after the switch. `pki rotate-link-root` prepares a next root at once, and
  `pki rotate-link-root --immediately` replaces a compromised root in one step: each region moves to the new root
  at its next run, and the links between the regions that moved and those that have not fail until every region
  has. Commit `ca_dir` after each step that changed it. A plan-only `gitops run` only reports the steps that are
  due. See [Rotating the link root](doc/multi-region.md#rotating-the-link-root).
- A run sends only the stacks that changed. Before it sends any, a stack binding, a workbook binding, `workbook
  plan` and `workbook apply` ask the servers in one check (`POST /v1/rigger/stack/check`, 1000 stacks at most
  each) which of their stacks changed since the servers last applied them in full: the package, the values, how
  the servers evaluate stacks, or what the apply put in place. A stack answered unchanged is neither sent nor
  planned: a plan shows it as `unchanged (not sent)`, the outcome of a run as `unchanged`, and it is in sync. A
  stack sent for a reason shows it, so a stack whose last apply kept a release without prune is in sync, not
  failed. `--full` (`gitops run`, `workbook plan`, `workbook apply`) and the policy option `full = true` send every
  stack without asking; servers without the check have every stack sent, with the warning `the servers cannot
  check stacks; every stack is sent`. A heal asks nothing. See
  [Only the stacks that changed](doc/gitops.md#only-the-stacks-that-changed).
- A workbook takes lower **layers**: `layers = ["../../fleet", "."]` in its manifest merges the files of the fleet
  directory below its own, a later layer winning per file, so each region keeps a workbook of its own on top of
  what all regions share. A layer stays in the repository (for a binding, the daemon fetches it at the same commit;
  for the workbook commands, the Git checkout, else the workbook directory); a manifest or an `_ignore.hcl` in a
  layer, a layer path through a symbolic link, a file that is a directory in another layer and two paths that
  differ only by case are refused. `workbook validate --changed-since` lists the changes of the lower layers. See
  [Layers](doc/workbook.md#layers-one-fleet-many-regions).
- `_ignore.hcl` at the root of a workbook leaves out files and directories (`paths`, exact paths or directories
  ending in `/`, no globs) before they are checked; an object of a file left out is planned as removed. An entry
  that matches nothing is warned about. Before, the file was refused.
- `${region}` in the `subpath` of a stack or workbook binding is the region of the run (the binding's `region`, else
  the region of the servers, read before the fetch), so one binding fetches a directory per region. See
  [GitOps](doc/gitops.md#one-repository-for-several-regions).

- A binding's `values_files` (the daemon's, and the new `values_files` of a Binding of `norca-gitops`) can name a
  values file of each region kept outside `regions/`, or raise the region file above the entries before it:
  `${region}` in an entry is the binding's `region`, else the region of the servers, read before the fetch
  (`GET /v1/regions`, which needs no token right) and only when an entry names it. A trailing `?` makes the file
  optional: a missing one is skipped. Another `${...}`, an empty or `..` element, a last element `.`, and a region
  that is no region name are refused. Rigger already reads the stack's `regions/<region>.vars.hcl` with no entry.
  See [One repository for several regions](doc/gitops.md#one-repository-for-several-regions).
- `gitops destroy --object <namespace>/<name>` destroys the stacks of a Binding object of the operator, with the
  token of the command, which needs `write-status` on the object too (checked before anything is changed): it pauses
  the object in its spec, waits until the operator took the pause and runs nothing, destroys only the stacks and
  releases it listed, and writes the status of a destroyed binding to the object. A status write that fails after
  the destroy says so, and the command run again writes it.
- A `sync_request` of a Binding of `norca-gitops` is pending in its status (`syncRequestPending`) until a run ended
  it, and every run of the Binding carries it: the retry of a failed run, the run of a new leader and the run of a
  restarted operator. It is served (`syncRequestServed`) when a run succeeded or failed without a retry; a pause ends
  it. A request that cannot be recorded starts no run, and a pending request removed from the spec, or set back to
  the served value, is dropped and not served.
- The `libvirt` block prepares the VM hosts: the libvirt daemon with QEMU and KVM (and the UEFI firmware),
  `rbd` (libvirt's RBD backend and QEMU's RBD block driver), `development` (the headers, with
  `enable_crb` for the RHEL family), and `disable_guests_service`, for Debian 12+, Ubuntu 22.04+, RHEL 9+ and
  Alpine 3.22+ (amd64). The packages join the install transaction of `host_packages`, each checked for a candidate
  before it (a missing one names the repository to enable), are installed only when missing and never upgraded by
  the deployer; an entry of `host_packages` wins. `libvirt.migration` sets up live migration over TLS: a libvirt CA
  per region (`certs/libvirt-ca-<region>.pem`, or your own with `ca_cert_path` and `ca_key_path`), a certificate per
  host, the TLS listener, QEMU's TLS keys that encrypt the data stream, firewall rules between the VM hosts, and a
  migration address per node (`migration_address` or `migration_interface` in the node's `libvirt` block, else
  `migration.interface`, else the cluster address). The restart of the daemons waits while a migration runs
  (a marker, completed by the next apply). Removal undoes only what a record names; `validate` checks the block.
  See [libvirt on the hosts](doc/libvirt.md).
- `norca-gitops`, the GitOps controller run in the cluster: the operator of the objects of the kind
  `gitops.norca.io/Binding` (`cmd/norca-gitops`, installed by the Rigger module `norca-gitops`, with `count = 2` for
  leader election). A Binding is a stack or workbook binding of the daemon as an object that names the secrets of its
  credentials, tokens, webhook key and `!enc:` key below `gitops/<name>/` or `gitops/shared/` of its namespace; a
  repository or notification secret is sent only to the URLs of its `allowed_urls`, and the operator's own identity
  never applies: it writes only the status, events and finalizers of the objects (a stack Binding without a token
  is `Degraded`). A repository on the operator's node (`file://`, a local path) only with `-allow-file-urls`. The
  status is in the object, a webhook is `/webhook?binding=<namespace>.<name>` and only the leader takes it.
  `gitops status`, `pause`, `resume` and `sync` take `--object <namespace>/<name>` (with their cluster flags), and so
  do `workbook status`, `pause`, `resume` and `sync`, which reach the API through the region block of the startup
  configuration, its placement and proxy included, so they work through a bastion; `workbook status --object
  --format json` prints the object's status as JSON. `@file` and `!env:` values are
  refused in it. Building it needs bacanoo-io/norca checked out beside this repository (`../norca`). See
  [the GitOps operator](doc/gitops-operator.md).
- The GitOps binding phase `AwaitingApproval`, for a job with an approval gate (`gate { approval = true }`): an
  apply whose release the servers record as deployed with `Ready` `Unknown` and the reason `AwaitingApproval` is no
  failure and is not retried; the binding waits, its commit applied but not yet the good one (a release that can't
  be read after the apply is read once more, then taken as waiting). The poll and the drift check look at the
  release again: `InSync` (and the commit the good one, an `applied` notification) when the deployments succeeded;
  `OutOfSync` when one was rejected or replaced by a newer version (approved or not), with the commit not run
  again by itself (a new commit or `gitops sync` submits it again); a deployment that fails after the approval
  fails the run. `gitops status`, the JSON of the status, `workbook watch` (state `awaiting-approval`) and the
  conditions of a Binding object name the releases and the deployments that wait. No drift is healed while they
  wait, after a rejection or after a failure after the approval, `policy.test` skips a release that waits, and the
  pending image updates are settled when the deployments are decided. The drift check of an `InSync` binding
  notices a gate that closed after the release was ready (a scale up of a version at count 0) and makes it
  `AwaitingApproval`, and it reads a drifted release again before a heal. A workbook applies the stacks after a
  gated stack. New notification events `awaiting-approval` and `rejected`.
- The workbook takes keys of the built-in Consul KV of Norca in `kv/` (a file per key, `kv/_kv.hcl` with the key
  space, the prefixes in mode `sync` or `create-only` and inline entries), which it refused before; they need Norca
  servers whose Rigger has the kind `kv-entry`. The keys are resources of `workbook-shared`, owned one by one; a
  removed key is deleted with `--prune --prune-data` (kind group `data`). `workbook import --kind kv-entry`
  (`--kv-namespace`, `--kv-path`, `--kv-backend`) writes an existing key space. An external NATS or a real Consul is
  not supported.

- `workbook import` imports CSI volumes by default (without secrets, which the servers never return: a warning
  says how to add a `secrets` block that reads `!env:NORCA_VOLUME_<NAMESPACE>_<ID>_<KEY>`; until then the servers
  keep the secrets the volume has) and the scheduler and autopilot configuration with
  `--kind scheduler-config` or `autopilot-config`, every field written but the two switches of the scheduler
  configuration an operator sets by hand (`reject_job_registration`, `pause_eval_broker`): the file leaves them as
  they are, and a switch that is on gets a warning.
- A plan shows the warnings the servers give a release (a configuration that leaves a release and keeps its
  values, a quota still in use); they were dropped before.
- The workbook takes CSI volumes (`.volume.hcl` in `namespaces/<ns>/volumes/`, a `volume` block holding what
  `norca volume register` reads), which it refused before, and the scheduler and autopilot configuration of the region
  (`.scheduler.hcl` and `.autopilot.hcl` in `shared/operator/`); they need Norca servers whose Rigger has the
  kinds `volume`, `scheduler-config` and `autopilot-config`. A volume is registered, never created, and its
  delete (a deregistration; the data stays) needs `--prune-data` as a Variable does; the values of its `secrets`
  block may be value forms, resolved by the deployer and sent as sensitive values. The workbook owns only the
  fields its scheduler or autopilot file sets; removing the file leaves the values. Volumes belong to the kind
  group `data`, all three to `foundation`.
- The workbook takes network policies (`.network.hcl` in `namespaces/<ns>/network-policies/`), admin network
  policies (`.admin-network.hcl` in `shared/network-policies/`), both in the format of `norca network-policy apply`,
  and service intentions (`.intention.hcl` in `namespaces/<ns>/intentions/`), which it refused before; they need
  Norca servers whose Rigger has these kinds. The two policy kinds form the new kind group `network`; all three
  belong to `foundation`. The example workbook has one of each.
- The error of a file whose extension names no kind lists every extension the workbook takes (it listed those of
  the first version only).
- The workbook takes node pools (`.pool.hcl`, in the format of `norca node pool apply`) in `shared/node-pools/`,
  which it refused before; they need Norca servers whose Rigger has the kind `node-pool`. They belong to the kind
  group `foundation`. The example workbook has one.
- The workbook takes ACL roles (`.role.hcl`), auth methods (`.auth.hcl`) and binding rules (`.binding.hcl`) in
  `shared/acl/roles/`, `shared/acl/auth-methods/` and `shared/acl/binding-rules/`, which it refused before; they
  need Norca servers whose Rigger has these kinds. They belong to the kind groups `acl` and `foundation`. The OIDC
  client secret of an auth method may be a value form (`!env:`, `@file`, `!enc:`): it is resolved by the deployer
  and sent as a sensitive value, never written into the files of a stack; in plain text it is taken with a
  warning, and `!generate:` is refused. The example workbook has one of each.

- `workbook import` imports node pools, ACL roles, auth methods and binding rules, admin network policies,
  network policies and service intentions by default, in the formats the workbook takes them in (a node pool as
  `norca node pool apply` reads it, the network policies as `norca network-policy apply` does), each left out when
  a release owns it; the built-in node pools `all` and `default` are never written. The client secret of an auth
  method is never written into a file: its file reads it with `!env:NORCA_AUTH_<METHOD>_CLIENT_SECRET`, and the
  import warns with the name of the variable, which `values.env` of the startup configuration must allow. A binding
  rule and an intention, which have no name in Norca, get files named after their auth method and bind name, and
  after their source and destination.
- `norca-deployer apply --adopt` has the Rigger stack and the workbook of the plan take over, for that apply only,
  what another stack or tool owns and the objects that exist and no release owns: the namespaces, node pools and
  ACL policies an earlier apply made from the plan, once they move into the workbook. A refused take-over ends with
  a line that names the flag of the command that ran (`apply`, `workbook apply` or `gitops run`), and the warning
  of `validate` about such an object says that moving it needs `--adopt` once. See
  [Next to a node plan](doc/workbook.md#next-to-a-node-plan).
- The cluster CA can be replaced without an interruption. `pki rotate-ca` makes the next CA next to the plan, and each
  `apply` after it does one step on all nodes, with a rolling restart of the agents: first they trust both CAs, then the
  next one signs, then they trust only the next one. A step begins when every node of every region with a list of
  installed nodes in this directory has the last one, and `apply` and `pki rotate-ca --show` name the nodes that are
  missing. An `apply` that comes too early does its normal work, and one with `--limit` never begins a step. A machine
  that was away or restored gets the files of the step over SSH; when most nodes have later files than the state in
  `certs/ca-rotation.json`, `apply` stops, because the directory is an old copy. If that copy is all you have left,
  `pki rotate-ca --step-from-nodes` takes the step from the nodes, also when they are in the middle of one. Make a new backup of the directory after each step,
  as `apply` says. `pki rotate-ca --cancel` gives the rotation up before the next CA signs, and keeps the next CA with
  its key in `certs/retired/`. It refuses if an agent uses the next CA already, and asks if it cannot know that. With
  `keyring.seal = "shares"`, `apply` waits until each server is unsealed before it restarts the next one. A CA of your
  own (`security.pki.ca_cert_path`) needs the files of the next one (`--ca-cert`, `--ca-key`), and the plan has to name
  them before the last step. A client that somebody joined by hand gets nothing from an `apply`: `apply` and `plan` name
  it, and the next step waits until you give it the CAs and run `apply --ca-rotation-confirm` with the name of the step.
  With `node_scaling`, each step waits until the operator has the new CAs and every machine that it made was replaced or
  got a new certificate. Without `norca-join` that can take as long as a certificate is valid, and
  `apply --replace-machines` has the operator replace them at once. `apply` issues the node CA again when the next CA
  signs.
- With node scaling, a step of the rotation also waits until the machines that boot when it begins can no longer join. This
  takes the longest `join.deadline` of the node groups and five minutes more. `apply`, `plan`, `status` and
  `pki rotate-ca --show` name the time. `status` has a line about the rotation (`ca_rotation`).
- If nobody has the key of the cluster CA any more, `pki rotate-ca --lost-key` replaces the CA. In its first step no
  certificate can be issued. An `apply` that needs one for a node stops before the first change and says what to do. A
  certificate that is still valid stays in use until its end, also with less than 30 days left. The step `issue` has to
  be done before that. The command, `plan`, `apply` and `status` name the certificate that ends first and the time,
  also when the file of the key is there and nobody can open it. A node whose certificate ended can leave the cluster
  and come back at the step `issue`, and `apply` says how. The cluster stops when the certificates of most servers end.
  Only the key of the old CA or a new cluster is left then. The client certificates next to the plan wait for the next
  step. The messages about the missing key name this command.
- If the key of the cluster CA was stolen, `pki rotate-ca --immediately` has one `apply` do all steps of the rotation,
  with a rolling restart for each step. It waits for no machine outside the plan, and names those that lose the
  cluster. With several regions it says in which order to apply their plans. The command shows these machines and the
  number of unseals before it asks. It works during a rotation too, from the present step on. `plan` and the check of
  `gitops run` say that one `apply` does all steps that are left.
- Runs of `apply` with TLS that use one directory share a lock (`certs/ca-rotation.lock`), so nobody can begin a
  rotation of the cluster CA while one runs. Plans of several regions in one directory still run side by side.

### Changed

- On Alpine, QEMU does not run as root any more on the nodes of the `libvirt` block: the deployer sets `user = "qemu"`
  and `group = "qemu"` in `/etc/libvirt/qemu.conf`, also without `migration`, and restarts `libvirtd` once. A VM that
  runs keeps its user until it is stopped and started again, and `apply` and `plan` warn while there is one. They also
  warn if the user `qemu` is not in the group `kvm`, because VMs that use KVM do not start then. Another
  user or group that the operator set is an error before any change, also `"root"`: take the two lines out of the file,
  and the deployer sets its own. A node without the user or the group `qemu` fails before the file is changed.
  `migration: {enabled: false}` leaves the two lines, and without the block or the daemon they go. See
  [The user of QEMU](doc/libvirt.md#the-user-of-qemu).
- On Alpine, `libvirt.disable_guests_service` (the default) takes the service `libvirt-guests` out of the runlevels, if
  somebody added it. Until now the key did nothing there, and the service could start VMs together with the host. The
  deployer never stops the service, because its stop shuts down the VMs.
- `apply` reads the status of the workbook of the plan before it applies it, and leaves the workbook out while it is
  paused. `gitops pause --workbook` and `gitops resume --workbook` pause it and end the pause. `plan` says it before. A
  GitOps binding with the name `workbook` is another thing and has a pause of its own.
- After a `restore`, every `apply` for the region leaves out the Rigger stack of its plan until one runs with the new
  flag `--after-restore`, also in another directory. The stack of the plan can be newer than the releases of the backup.
  `plan` and `status` say it, and `plan` shows what the stack changes. A token of your own for `plan` or `status` needs
  the right to read the Variable `gitops/_rigger/after-restore` in the namespace `default` when the plan has a stack.
- A GitOps version whose deployment was rejected is not submitted for approval again by an `apply` or by `gitops run`.
  Until now an `apply` that only added a node asked the operators again for what they had rejected. `apply` leaves the
  binding out, names the commit and what runs it, and goes on. `gitops run` ends with the exit code 3, also when
  `--tag`, `--branch`, `--ref` or `--commit` names the rejected version, and runs it with `--force`. `plan` says it
  before. A new commit runs as before, and so does a version whose deployment a newer version replaced. The commands
  ask the Git host for the commit of the binding first when its status names a rejected one.
- `norca-deployer plan` says which GitOps bindings an `apply` leaves out now, and why: a pause, or a closed change
  window. It names the tag or branch that a push chose for a binding. After a rollback it asks the Git host for the head
  of the binding, as a new commit ends that pause. A token of `--token-file` needs to read the Variables
  `gitops/<binding>/status` for it.
- `gitops run` does not run a binding of the plan that is paused or outside its change window. It says why and what
  ends that, and ends with the exit code 3. The new flag `--force` runs the binding anyway. It ends no pause, and a
  freeze file, the mode `plan-only` and the limits of the policy still count. A run with `--mode plan-only` is not
  stopped, and a run with `--url` has no status. A binding whose webhook filters let in a tag or branch runs at that
  one; `--branch`, `--tag`, `--ref` and `--commit` count before it. The token needs to read the Variable
  `gitops/<binding>/status`: without this right the command prints a warning and runs the binding, and any other error
  of the read ends it. The command reads only the secrets of the binding that it runs.
- `apply` reads the status of each GitOps binding before it runs it. It leaves out a binding that is paused, by
  `gitops pause`, `gitops rollback` or `gitops destroy`, and one that is outside its change window. It prints why, and
  what ends that, and goes on. Until now an `apply` that only added a node undid a rollback, installed a destroyed
  binding again, and applied outside the window. After a rollback a new commit runs, as in the daemon. A binding whose
  webhook filters let in a tag or branch runs at that one, and no longer at the branch of the plan. `apply` reads only
  the secrets of the bindings that it runs.
- The error for a node of another cluster names each certificate in the CA file of the node. A machine that leaves
  belongs to the cluster when one of them is a CA of the plan, or of a rotation of the cluster CA that runs.
- `norca-deployer plan` connects to the nodes and needs the SSH keys and the master key as `apply` does. In a CI job
  that cannot reach the nodes, use `plan --offline`: it connects to nothing and prints what `plan` printed until now.
  Without `--offline` the output no longer has the values of `meta`, only their names, because a value can be a
  secret.
- `apply` stops before its first change when the list of installed nodes names servers of the plan and none of them
  runs. Until now it took them for a new cluster. It also stops when only standbys and observers run, because a voter
  with an empty disk makes a new cluster beside them. `apply --start-stopped-cluster` starts the servers of a cluster that
  was only stopped, and keeps the records of what was written to it. No `apply` starts a voter without the state of a
  server while a standby or an observer that runs already belongs to a cluster and no voter runs. See
  [A cluster whose servers all stopped](doc/how-apply-works.md#a-cluster-whose-servers-all-stopped).
- With `network.interface_prefix`, `interface_suffix` or `network.vpn`, all places take the address of the card as the
  agent does: the lists of the servers, the certificates, `/etc/hosts`, `deployer_nodes` and the migration of libvirt
  took `cluster_address` or `host` until now. A `cluster_address` counts more than these keys, now also for the agent,
  and must be an IP address. The template of the agent takes the first IPv4 address of the card in the order of the
  system, also for `network.vpn.interface_name`. **The agents of such a plan restart once at the next `apply`.** Run
  `norca-deployer plan` first, and set `cluster_address` on a node for which it shows an address that you do not want.
  Without the program `ip`, a server now stops the run and a client is left out with an error, unless the node has
  `cluster_address`. For a plan without these keys nothing changes.
- `init` writes `cluster_interface: wg0` into the sample in place of the interface keys of `network`.
- `apply` works without the key of the cluster CA (`certs/norca-ca-key.pem` or `security.pki.ca_key_path`) while no
  certificate is due, and prints a warning. When a node or a client certificate next to the plan needs a new one, `apply`
  stops before it changes a node and names what needs it and why. A missing key always stopped it before. A key file
  that is there and cannot be read or decrypted still does.
- `apply`, `plan` and the check of the nodes by `gitops daemon` warn when the CA file of a node has a CA that the
  directory of the plan does not know. The directory can be an old copy, and an `apply` takes that CA from the node.
- `apply` takes the items of an entry of `secrets.bootstrap` in the order of their names, and changes the owner of the
  directory of a host volume only when it differs. It looks for something to remove before it removes it, and the check
  of the directories on a Windows node leaves out a file that vanishes during the check. The result is the same as
  before.
- On a Windows node, `config_dir`, `tls_dir`, `data_dir` and `log_dir` get access lists of their own before the first
  file is written: only the Administrators, SYSTEM and the account of the service can open the configuration, the
  keys, the state, the plugins and the logs of Norca. The next `apply` sets them on the nodes that are there, without
  a restart of the agent. Entries that somebody gave by hand are replaced, and the output names the accounts. A
  directory or a file that belongs to another user, or that other users can change, stops the node, and the error
  names it. The files of the tasks in `data_dir\alloc` keep their rights, and the account of the service gets all
  rights there. If people without administrator rights can log in to a Windows node of an earlier version, apply
  first, then restart the node (or end all sessions of other users), and only then change the gossip key, the
  certificates and the tokens. See [The rights of the directories](doc/windows.md#the-rights-of-the-directories).
- `validate` refuses the paths of a Windows node that cannot get such rights: a directory of the system or the root of
  a drive as `config_dir`, `tls_dir`, `data_dir` or `log_dir`, and `apps_dir`, `programs_dir` or a CNI directory in
  `config_dir`, `tls_dir` or `log_dir`. It also refuses a host volume or an `apps_dir` that is `config_dir`, `tls_dir`,
  `data_dir` or the directory `server`, `client` or `plugins` in `data_dir`, and warns about a host volume that is
  `log_dir`.
- A download of the deployer can have 1 GiB at most: the archive of the Norca release, the CNI archive and the programs
  of `programs`, also from a `custom-url`. A larger one ends with an error that names the limit.
- `cni_subnet` and `cni_plugins` of `client_settings`, `client_defaults` and `node_scaling.client` are refused: the
  deployer never applied them, so a plan that set one looked as if it worked. Remove the keys from the plan.
- The API calls through `norca operator api` read the HTTP status also when the command fails: Norca now exits with 1
  for a status of 400 or above. A deployer without this change takes an expected answer, such as the 404 of a
  namespace it is about to create, for a failed command, so update the deployer before Norca.
- The restarts of the deployer (`apply`, `upgrade`, `gitops`) stop the agent with SIGTERM, which does not drain the
  node; every other stop of the service (`systemctl stop norca`, `rc-service norca stop`, a reboot) still sends
  SIGINT. The restart sets the flag file `/run/norca/restart-without-drain`, which the stop of the service reads
  and removes; a start removes a flag that was left. The unit of systemd (or the OpenRC script) of every Linux node
  changes, so the first `apply` after the upgrade restarts each agent once, rolling as usual, with SIGTERM and no
  drain. The workloads keep running (`KillMode=process`). The clients with `drain_on_shutdown` also get
  `leave_on_interrupt` in `norca.hcl` in the same restart.
- The stop timeout of the service of a client with `drain_on_shutdown` covers its drain: the deadline and 2
  minutes, 2 minutes and its `max_kill_timeout` with `force`, no limit with `deadline: "0"`. Every other node has
  an explicit 90 seconds, a master at least its `worker_shutdown_timeout` and a minute.
- `drain_on_shutdown` in the `client_settings` of a master is an error, and a master does not take it from
  `client_defaults`; `validate` warns, naming the masters that run a client. The drain needs
  `leave_on_interrupt`, which would make the server leave Raft on every stop. `validate` also warns about Windows
  clients with `drain_on_shutdown`, which get no `leave_on_interrupt`.
- The text plan marks every take-over: a change of a resource no release owns ends with `(takes over: no
  release)`, one of another release with `(takes over: <namespace>/<release>)`, and a release another stack owns
  with `(takes over <owner>)`; the plan lines of a binding run mark them too. Before, only the JSON plan showed
  them, and `workbook apply --adopt --yes` took them over without a line that said so.
- The sources of a stack on the git host of a binding (a module, a part, a registry) are fetched through the git
  path of the startup configuration (`git.proxy`), as the binding is: before, only the binding went through the
  hop, and its sources were dialled directly. A source over ssh on that host is refused with the hop named; write it
  as an https URL. An OCI source on that host is still fetched directly, not through the hop. See
  [Placement and proxies](doc/workbook.md#placement-and-proxies).
- When the git path of the startup configuration is set but direct, the sources on the git host of a binding no
  longer read `HTTPS_PROXY` and `NO_PROXY`: they connect as the git path says, as the fetch of the binding already
  did. Before, they went through the proxy of the environment.

- **A Rigger stack goes to the servers as one package, on one path.** The deployer packs every stack with the
  Rigger library of Norca, as `norca rigger stack apply` packs it: the stack of the plan, the stack of a binding and
  every stack a workbook builds. The package holds the files of the stack, every module and part of a source its
  lock file pins as it was fetched (under `.rigger-sources/`), and `rigger.package.json` with their digests and
  signatures; the servers take no stack without it, fetch nothing and check every source again. The archive the
  deployer built itself is gone. The sources are fetched on the machine of the deployer into a cache that stays
  between runs (`.norca-deployer/cache/rigger/` for `apply`, `norca-deployer/rigger` in the cache directory of the
  user for the other commands, `-data-dir` of `norca-gitops`), and a run packs each stack once for its plan, apply
  and status. A binding's credentials, `ca_cert_pem` and `insecure_skip_verify` go to the sources at the origin of
  its repository only (scheme, host and port; an SSH key to ssh sources on the same host and port); the CLI also
  takes `RIGGER_GIT_*`, `RIGGER_OCI_*`, then the credentials of `rigger login`, and the ssh agent, as the `rigger`
  program does; `gitops daemon` and `workbook watch` take the last two only with `--use-login-credentials`, and a
  source on their machine only with `--allow-local-sources`. The operator reads a source on its node only with
  `-allow-file-urls`. A source that differs from the lock file is refused without the commit or digest it has
  now. A `stack_dir` may use modules beside it
  (`../modules`): it is packed from the Git checkout of the plan, else the directory of the plan; a binding's
  stack may use modules outside its `subpath`, fetched at the commit of the stack. `sync_registries` is still needed for modules of a registry: the servers check them
  against what they synced. See [Rigger stacks](doc/rigger.md#how-the-stack-is-applied).
- `workbook validate --rigger` evaluates the built stacks with the Rigger library of the deployer, in its own
  process, as `rigger stack validate` does; no `rigger` program is run, and `--rigger-bin` is gone. The jobs of the
  modules are not decoded there (the job decoder is Norca's): `workbook plan` checks them.
- The stack of the `rigger` section is sent through the API of the first server with the runner of the bindings:
  the servers plan it, apply it as an operation, and the deployer follows its log. It waits until the servers
  answer `GET /v1/regions`, for `upgrade.health_timeout` at most (`the servers did not answer within <timeout>:
  the Rigger stack runs after the cluster is up`). A stack written in the plan is synced by the deployer, its lock
  file kept in `.norca-deployer/rigger-stack/`; `sync_registries` are synced through the API. The values go as JSON
  values: the files of `values`, the nodes of `pass_nodes` (no longer a file in the state) and `vars`, a text of
  `vars` read as a `--var` of `norca rigger`, by the type of its variable. A Windows first server is refused, as
  for the bindings.
- A workbook binding without `region` builds its stacks for the region of the servers it runs against, read before
  the fetch (`GET /v1/regions`, which needs no token right), no longer for `global`; its scoped tokens are those of
  that region's block of the workbook configuration. Servers that do not answer fail the run with the request to
  set `region`. A stack binding without `region` already went to the region of its servers. A startup
  configuration with only a `region "global"` block, run against servers of another region, now fails with
  `region "<r>" is not in the startup configuration`: name the region block after the region of the servers. See
  [Workbook](doc/workbook.md#a-workbook-binding-of-the-gitops-daemon).
- The objects of a workbook that are not inside a namespace (namespaces, quotas, node pools, the ACL kinds, admin
  network policies, admission policies, object kinds, the scheduler and autopilot configuration) live in `shared/`,
  which was `global/`, and form the stack and release `workbook-shared`. A workbook with a `global/` or `cluster/`
  directory is refused, with the request to rename it to `shared/`. `workbook import` and `workbook init` write
  `shared/`.
- Every region is its own cluster, with a plan of its own. A plan with the block `federation` (`join`,
  `authoritative_region`, `replication_token_file`) is refused: "federation is no longer supported: every region is
  its own cluster; remove the federation block". The servers get no `authoritative_region`, no `replication_token`
  and no addresses of the servers of other regions. See [Multi-region](doc/multi-region.md).
- A binding's `region` is a check, no longer where the stack is sent: a run or `gitops destroy` whose `region` is not
  the region of the servers it reaches is refused before anything is fetched or changed, and `validate` warns of a
  binding of the plan whose `region` is not `metadata.region`. `workbook watch` refuses a `--region` other than the
  binding's.
- The management token is stored in `.norca-deployer/management-token-<region>` by default, so the plans of several
  regions in one directory keep a token each. Rename the `management-token` of a cluster bootstrapped before, or set
  `security.acl.management_token_output`.
- The plan key `credentials_file` is gone: it was taken and used nowhere. A plan that sets it is refused as having an
  unknown key; give the credentials with `!enc:` or `!file:` values where they are used.
- Building from source needs Go 1.27.5 (`go 1.27.5`), for `norca-deployer` as well as `norca-gitops`.
- A GitOps binding without a `verify` block may apply, and may plan what a webhook, the poll or a change window
  brings, on servers that evaluate stacks in a process of their own (Norca with the isolated evaluation of Rigger).
  Before it sends such a stack, a run asks the servers of the region `GET /v1/rigger/info` (once per run and region,
  with the token and the namespace of the stack) and sends it only when they report the evaluation mode `process`;
  older servers (HTTP 404), another mode, or a question that fails refuse the run with the reason, and nothing is
  sent. `gitops run`, `gitops rollback`, `apply`, the `gitops daemon` (the reason is the binding's last error) and
  `workbook watch` all ask; a plan run by hand asks nothing.
- `validate`, and the startup configuration of `workbook watch`, warn of such a binding ("... checked when the binding
  runs") instead of refusing it, and `gitops run --no-verify` may apply on such servers.
- A run or heal that `gitops daemon` or `workbook watch` cancels because it stops is no failure of the binding any
  more: it writes no status and sends no `failed` or `degraded` notification; it was recorded as a failed run
  before. Its phase stays `Applying`, which no run of the process behind it explains: the first poll after the
  restart takes it for an interrupted run and runs the binding again, also at the commit it already applied (a
  binding that only listens to webhooks waits for the next push or `gitops sync`). A heal never keeps such an
  `Applying` as the phase it restores.
- `workbook pause` and `resume` without `--addr` (the status in the cluster) take the endpoint flags of the other
  workbook commands (`--server`, `--norca-token-env`, `--norca-ca-cert`, `--norca-insecure-skip-tls-verify`,
  `--placement`, `--proxy`), which win over the region block of the startup configuration, as they do there.
  These flags and `--config` are refused with `--addr`, where the running watcher changes its status and they did
  nothing; `--region` is refused without `--object`, and `workbook sync` refuses all of them without `--object`.

### Removed

- `backup.encryption.auto_generate_age_key`: nothing read this key, and Norca makes no age key. A plan that has it gets
  the error of an unknown key. The recipients in `backup.encryption.recipients` are public keys that you make yourself.
- `rigger.run_on`, `rigger.mode` and `rigger.binary`: every stack is evaluated by the servers. A plan with one of
  them is refused with `rigger.<key> is no longer supported: every stack is evaluated by the servers; remove it`.
  `norca rigger` on the first server, the `rigger` program of the operator machine and the local port the deployer
  served it are gone, and so is the copy of the stack on the first server.

### Fixed

- On a VM host that writes to standard error on every command (`sudo: unable to resolve host x`), the words of that line
  were taken for VMs with a running migration, so the restart of the libvirt daemons waited forever. Port 16514 counted
  as used, an enabled `libvirtd` on the RHEL family was not seen, and the warnings about `/dev/kvm` did not come. The
  `libvirt` block now reads the standard output of its questions alone.
- An `apply` that is cut off after it changed the settings, the certificates or the listener of a live migration, and
  before it restarted the libvirt daemons, leaves the restart to the next `apply`. Until now that restart was lost, and
  the daemons went on with the old files.
- A plan is refused when `config_dir`, `tls_dir`, `data_dir` or `log_dir` of a Linux node is the root or a directory of
  the system, such as `/etc`, `/etc/ssl/certs` or `/var/log`. An `apply` closed such a directory for all users but root.
  `bin_dir` and the CNI directories cannot be `/root`, `/home`, `/tmp`, `/boot` or a directory of private keys. If a
  node has its data in a refused directory, such as `/mnt`, a new `data_dir` alone would start the agent without its
  state: first stop the agent and move the data, for example to `/mnt/norca`, then set the path and apply. A
  decommission with `purge_data` stops before it changes something when it would delete a directory of the system, the
  home of a user or a directory with a host volume or with the backups in it, on Linux and Windows.
- An `apply` or a `restore` that makes a new cluster CA writes over no CA key. A `norca-ca-key.pem` that is there without
  its certificate can be the only key of an old CA. It stays in `certs/` as `norca-ca-key.pem.before-<time>`, and the
  output says so.
- A push of a version that was rejected, and a changed `Binding` at one, no longer hold up a sync request that waits
  for its run. They run nothing, so the sync runs in their place, and not only at the next poll.
- A sync request of a `Binding` that could run only later, for example because the Git host was away, no longer takes
  back a tag or branch that was pushed after the request. It runs the branch of the plan once, and the binding goes on
  with the push. The status has a new field `syncRequestedAt`.
- `gitops resume` and `workbook resume` say what is true for a binding that waits: a rejected version runs only after
  `gitops sync` or `gitops run --force`, and a binding whose followed tag the webhook filters no longer let in runs
  nothing by itself. They said that the next poll runs it.
- `apply`, its plan and `gitops run` ask the servers whether the deployment of the last submitted version of a GitOps
  binding was rejected. Until the daemon had looked, they submitted a rejected version again. When nothing was rejected
  and a release was not read, a warning names the release, and the right that the token lacks. Then the status of the
  binding decides.
- A rejection of a GitOps version counts only for what the binding deployed then: its source, subpath, values and
  target. After a change of one of them the commit runs again, in the daemon, `apply` and `gitops run`. A changed poll
  interval, change window, webhook or notification of a `Binding` object no longer submits the rejected version again.
  The same holds for a version that failed and is not retried.
- A daemon that writes the tag or branch of a push late, after its servers were away, no longer replaces a newer one
  that another daemon recorded in the meantime.
- Only a run that applies the branch or ref of the plan serves the `sync_request` of a `Binding` object. After a
  restart of the operator, a push of a tag or a run outside the change window ended the request, and the branch
  was never applied. The sync runs first now, and a push after it.
- A push to a GitOps binding runs nothing when the plan changed before its turn and no longer takes it: another
  repository, other filters or events, or no webhook. The status says why. The push ran its tag or branch in the new
  repository, where nobody had pushed it.
- A changed `Binding` object runs also when a push or another run comes first, and when its version failed before. The
  push took the place of the run and was then left out, so a repaired `Binding` stayed `Failed`.
- When the change window of a GitOps binding opens and the Git host or the status cannot be read, the run waits for the
  next poll, or for one minute. The run applied the tip of the branch or tag, also when its version was rejected.
- A run of a GitOps binding that ends before it knows its commit is tried again. The Git host was away, a secret or
  the status was not read, or the daemon stopped. When `gitops sync` or `gitops resume` had asked for such a run at the
  last good commit, nothing ran it later. Such a run is no failure of the commit any more: it does not make the
  binding `Degraded`, and it does not end a sync request. A request for a commit that can never work, for example one
  without a valid signature, ends with its second failure. A request for a branch that does not exist ends after
  `max_failures` failures, and the status says so.
- A `gitops sync` that ended before it knew its commit runs again as a sync: also a version that was rejected, and also
  outside the change window. The next poll took it for a run that nobody asked for, so a rejected version never ran.
  The status has a new field `syncDue`.
- A GitOps binding that goes back to its last good commit runs it, when a later version waits for its approval or was
  rejected. When only a poll saw the change, nothing ran: values that had changed since were not applied, and a
  person could still approve the later version. The status has a new field `goodSpec`.
- A push whose head the daemon cannot read does not run while the last version that the binding saw is a rejected one.
- When a run of a GitOps binding failed, a person resumed the binding, and its branch or plan then went back to the
  version before, that version runs again. The binding stayed `OutOfSync` and ran nothing until the next commit.
- The run at the opening of the change window of a GitOps binding does not submit a version again whose deployment was
  rejected, or that failed and waits for a new commit or `gitops resume`.
- `gitops run --commit` takes a commit that only its tag signs, when the `filter_tags` of the binding let the tag in, as
  `gitops rollback --commit` does.
- `gitops resume` and `workbook resume` say when the next run comes: at the next poll, or at the next push if the plan
  turns the polls off. Until now they named both, and without polls nothing ran.
- `gitops status` names the tag or branch that a push chose for a GitOps binding, and what the binding waits for when its
  filters no longer let the tag in. `workbook status` of a running watch does too, and it shows the error of the last
  poll.
- The error of `apply` and `gitops run` for a GitOps binding whose followed tag or branch was deleted on the Git host
  says that it is gone, and that `gitops sync` goes back to the branch of the plan. Until now it was only the error of
  the fetch.
- The messages that name a change window (`policy.window`) without a zone say which zone counted, with its offset.
  Such a window is in the local time of the machine that asks, which can be another one for the daemon than for
  `apply` and `gitops run`.
- `gitops run`, its warning with `--force`, `apply` and `plan` name each reason that holds a GitOps binding. Until now
  they named the first one only, so a person who gave `--force` for a closed change window also ended up with a commit
  that was rolled back, and did not read about it.
- The tag or branch that a push chose for a GitOps binding is written into the status when its webhook is accepted, before
  the debounce time, and the answer of the webhook waits up to three seconds for it. Until now a daemon that was killed
  before the run lost the push. When the servers do not answer, the daemon keeps the choice, tries again every
  30 seconds, also for a binding without polls, and warns once. A daemon that stops while the servers do not answer also
  prints the warning to its error output. A push whose turn comes after a change of the plan runs only if the plan still
  lets it in, and not when another daemon recorded a newer choice.
- When events of a GitOps binding come within the debounce time, a `gitops sync` comes first, then a push, then a changed
  Binding, then the change window or a poll. Until now a changed Binding could take the place of the sync that a person
  asked for, and an event after it could take the place of a push. A push to another tag or branch after the sync runs
  after it, and the commit of a push is never run in place of the head.
- A GitOps binding follows the tag or branch of a push only while its present webhook filters let it in, and only in the
  repository of that push, which the status names in the new field `followedRepo`. Until now an old tag came back when
  a `ref` or a change of the filters was taken back, and a branch that the filters no longer let in still ran. A branch
  that no longer counts gives way to the branch of the plan, and so does a tag when the plan has no `filter_tags` any
  more. While there are tag filters that do not let the followed tag in, the binding runs nothing by itself. The status
  says so in `lastPollError`, `apply` leaves the binding out, and `gitops run` ends with the exit code 3 and runs the tag
  with `--force`. A push that the filters let in, or `gitops sync`, ends that.
- The status of a GitOps binding is written with check-and-set, by the daemon, the operator and the commands. Two
  writers at the same time lost one of the two changes: a `gitops pause` could take back the tag that the daemon had
  just recorded, and the binding then went to the head of its branch. A write that other writers come before five times
  is an error.
- `gitops resume` runs a failed commit again also when an earlier run of the same commit had succeeded. The binding
  stayed `OutOfSync` until a new commit or `gitops sync`.
- A GitOps binding with `verify` accepts a signed tag only under the name that was signed. A signed tag that was pushed
  again under another name counted as the signature of its commit, so it could pass `filter_tags`.
- `gitops rollback` of a binding that `gitops pause` or `gitops destroy` had paused leaves this pause: only
  `gitops resume` ends it, and the command says so. The pause became one that the next commit ended.
- The texts about a binding that has stopped name the command that runs the same version again. A failed or Degraded
  binding waits for a new commit or `gitops resume`. The texts said `gitops sync`, which runs the branch or ref that the
  binding names: for a binding that follows a pushed tag this is a version that nobody released. A commit whose
  deployment was rejected waits for a new commit or `gitops sync`, and the texts say what the sync runs. The
  notification about a binding that does not run until it is changed no longer names `max_failures`.
- `workbook apply PLAN_FILE` with other prune flags than the saved plan was made with is a usage error (exit code 2),
  which names the flags of the plan. Without `--prune` it left out a release that the approved plan removes, said that
  there is nothing to do and ended with 0, and `--replan` said that the plan still holds. A flag that the plan did not
  have was a stale plan (exit code 3) before.
- A run of a workbook binding with `prune = true`, and of the `workbook` block of a plan with `prune: true`, fails when
  it cannot look for the releases of removed namespace directories, as `workbook apply --prune` does. It only warned, so
  the commit counted as applied and the releases stayed. A run that failed because the servers answered with an error of
  their own, here or at the check of the versions, is tried again.
- `apply` leaves a workbook binding to `gitops daemon` and `gitops run`, prints one line that says so, and goes on with
  the bindings after it and the workbook of the plan. It stopped there with an error, after the nodes were done. `plan`
  says the same of such a binding, and no longer that it runs at every apply.
- `gitops rollback` and the heal of a workbook binding accept a commit that only its tag signs, when `filter_tags` lets
  the tag in, as the webhook and the poll do. They refused it with `commit ... has no signature`, so a project that signs
  its tags and not its commits could not roll back.
- GitOps: a binding with `filter_tags` or `filter_branches` keeps to the tag or branch of the last push that they let in.
  The status names it in the new field `followedRef`, whatever became of its run, and the poll, the retry of a failed
  run, the run at the opening of the change window and `gitops rollback` all look at it. Only the poll did, and only
  after a run that succeeded, so the others took the head of the binding's branch, which nobody had released:
  - The opening of the change window applied the head of the branch in place of the tag that was pushed.
  - The next poll after a `gitops rollback` applied the version again that was rolled back.
  - When the first run of a new tag failed, or its deployments waited for an approval, the next poll applied the version
    before it. The tag was not tried again, and the failure was gone from the status.
  - A tag that was pushed while the binding was paused, or shortly before the daemon stopped, was never applied.
  - After `gitops destroy` and `gitops resume`, or after a change of the spec of a `Binding` object, the head of the
    branch was applied.

  A poll that cannot read the status of such a binding looks at nothing and reports it. `gitops sync` still goes back to
  the branch of the plan, and one that a pause skips changes nothing.
- `gitops pause` after a `gitops rollback` holds the binding until `gitops resume`. The next commit ended the pause, as
  it ends the pause of a rollback.
- `gitops run --mode plan-only` writes nothing into the `ca_dir` of the region links. When an earlier run had stopped in
  the middle of a change of the link root, it finished this change, although it says that it only plans. Now it reports
  the open change, which the next `apply` finishes.
- The error of `apply` for a region that missed the whole rotation of the link root names the way out: the servers of the
  region have to trust the new root first, with `norca mtls link-ca trust`. See
  [Multi-region](doc/multi-region.md).
- `workbook sync`, `pause`, `resume` and `status` with `--object` refuse `--addr` and `--api-token-env`, as `gitops sync`
  does. They ignored them, so a command that was meant for a running watcher changed the Binding object.
- A decommission entry with a connection of its own, for a node that is not in the list of installed nodes, has to name
  the `host`. Without it the deployer connected to the machine on which it runs. The error for such an entry without
  `role` now says first that the entry has to go when an earlier `apply` removed the node.
- A node leaves the cluster by its ID, and no longer by its name alone. Another machine can have the same name, because
  both were made from one image, or because it took the place of the old one. The decommission drained and purged it too,
  and a removal that broke off could go on with a new server of the name. `apply` now writes the ID of the client and of
  the server of each node into the list of installed nodes (`client_id` and `server_id`). For a decommission the ID in
  the data directory of the machine counts first, then the one of the list, and a warning names both if they differ. The
  servers give the name of this ID, and `apply` stops if the entry has another one. With `unreachable: true` a node with
  a `hostname` then leaves only the list, and nothing changes in the cluster. Earlier registrations of the node that are
  down go too, if they have its address. Every other node with the name stays, and a warning names it. If nobody has the
  ID, a node with a `hostname` leaves by its name. `apply` stops before the drain if the node of this name that runs can
  be another machine: several of them run, one that is down has the address of the node, the machine has no Norca, or the
  installation broke off. The error names the nodes and the ways on. If the servers do not know the ID, nothing is
  drained, and Norca is uninstalled only if the machine is surely the one of the node. An installation that broke off
  before its agent ran changes nothing in the cluster. If two nodes of the list have one ID, because a machine was
  copied, `apply` warns when it writes the ID, and the decommission of one of them stops. An older list has no IDs until
  the next `apply`.
- A node that was installed without a `hostname` can be decommissioned: its entry has the `host` and, as `hostname`, the
  name that the machine has in the cluster. With only a `host` the entry was refused, and with both it counted as
  decommissioned earlier while the `apply` stopped because the node was missing from the plan. `unreachable: true` works
  for such a node when the list has its ID. Without it, the error names the commands to take the node out by hand.
- A decommission entry with `path_overrides` keeps the directories that it does not name. One key in the entry dropped
  all directories that the list of installed nodes had for the node. So `purge_data` deleted the default ones, and the
  data stayed.
- The uninstall of a decommissioned Linux node looks whether the program, the certificates, the directory of the
  deployer and, with `purge_data`, the directories are gone. If something stays, for example behind a mount that is in
  use, the `apply` fails and names it, and the next `apply` tries again. It said that all was removed, and forgot the
  node. The uninstall of a Windows node did this for directories, and does it now for the files too.
- If an entry of `inventory.decommission` has a `hostname`, only the name decides which node leaves. An entry whose
  `host` was the old address of another installed node took this other node out of the cluster, also a node of the
  plan. An entry with only a `host` stops the `apply` when the node with this address is still in the plan, and when
  the list has several nodes with it.
- An entry of `inventory.decommission` with `unreachable: true` is worked on by its `hostname` too when the node is not
  in the list of installed nodes, for example because `.norca-deployer/` was lost: `apply` asks the cluster for the
  name, and takes the client, or the server, out of it. It said "decommissioned earlier" before, and the node stayed in
  the cluster. If the cluster has no node of the name, it says so. With ACLs this needs the management token.
  `plan` asks the cluster too, for which a token of `--token-file` needs `node:read`.
  `status` and the end of an `apply --limit` name such an entry as well.
- With `gossip_encryption_key: AUTO_GENERATE`, `apply` stops before its first change when the servers have a gossip key
  and the deployer has none, for example because `.norca-deployer/` was lost. It made a new key without a word: the
  servers kept the old one, and a server that was added later could not join them. The message names the ways out:
  restore `.norca-deployer/`, or set `security.gossip_encryption_key` to the key of the servers. `plan` says it too.
- Security: the key of the next link root (`link-root-next.key` in the `ca_dir` of the region links) is as safe as the
  one of the root. When that one is encrypted and a run has no master key, or another one, `apply`, `gitops run` and
  `gitops daemon` make no next root: they say that it is due and needs the master key, and `gitops` goes on with its
  bindings. They wrote the new key in the clear before. The switch to the next root waits for the master key in the
  same way: a run without it moved the root in `ca_dir`, and then every `gitops run` of the region ended with an error
  before its bindings. Now a warning says how long the present root is good. `apply` still stops without the master
  key, because it reads the key of the root in every run, and it changes nothing before. `pki rotate-link-root`
  without `--immediately` refuses it too. An `apply` with the master key encrypts a `link-root-next.key` in the clear in
  place. If you committed such a key, replace the root with `pki rotate-link-root --immediately` and a master key.
- With `default_deny`, a ufw that refuses the policy or does not turn on is an error of the node, as with nftables. It
  was a warning, and the node stayed open. A refused rule for a port of SSH, or for the HTTP, RPC or Serf port of a
  server, ends the firewall step before ufw denies anything: ufw denied after it, and could lock the deployer out or
  cut the server off from the cluster. A refused rule for another port is still a warning.
- With `default_deny` and without `open_ephemeral_ports`, a client whose ufw or firewalld is on closes bridge mode too:
  only the sources of `extra_ports` reach the mapped ports of allocations, as on a node with nftables only. Before this,
  every source reached them. A workload in bridge mode that others use needs its port in `extra_ports` now, or
  `open_ephemeral_ports`. Without `default_deny` nothing changes, and `apply` and `plan` warn that these ports are open
  although ufw or firewalld denies incoming traffic. The firewall lines of `plan` have `Bridge mode:` in both cases.
- The warnings about a client whose address is not known name the right direction: the other nodes have no rule for it,
  so a migration of allocation data to it uses the relay. They said "from it".
- The error about another libvirt CA on the VM hosts says where the master key comes from. It named `.norca-deployer/`,
  which never has it.
- The message about RHEL 8 names glibc 2.31, which the release of Norca needs, and not 2.34. With
  `node_scaling.machine.install: boot`, the next `apply` writes the bootstrap Variable again, because the install script
  has this text.
- The example `examples/workbook/watch` gives the watcher `read-secret` in its namespaces. Each plan of a stack reads
  the generated values of the stack, which are a secret.
- Two runs of `apply` for two regions in one directory can load the same release at the same time. On Windows one of them
  ended with an error about the file `norca.part` in the cache.
- On Windows, a run waits up to two seconds when another process reads a file of the deployer's state that the run
  replaces, such as `plan` or the daemon beside an `apply`. The run ended with `Access is denied` there.
- An `apply` without a master key does not write the key file of the cluster CA again when nothing in it changes.
- A plan, a file of `inventory.dir` or a file of a workbook at which the parser panics is an error that names the place:
  in YAML with a merge key (`<<`) beside a key that is a list, in HCL with a text that has an escape such as `\400`.
  The program ended there, and the message showed the text.
- An error about the syntax of a plan, of a file of `inventory.dir` or of a file of a workbook shows the place and the
  reason, and no text of the file. A forgotten `=` in `ssh_password = "..."`, a `*` at the beginning of an unquoted value
  in YAML, or a text where a number belongs showed the value, which can be a password. What Rigger says about a stack
  that it evaluates is not changed, and it can have a text of the stack.
- An error of `apply` about a secret or a Variable that it writes, about the management token or about a stack has no part
  of a secret, also when the connection breaks off in the middle of an answer. It has the status of the answer, and the
  text of the servers only if that surely has no value. It names the command that shows whether the secret or the
  Variable is there.
- An error about a name in a plan, such as an unknown key or the name of a secret item, does not show a name that can
  have a value in it, as after a forgotten colon. An error about a URL shows none that can have a login in it.
- A YAML plan without the line of `ssh_private_key` before the text of the key is an error that shows no value. The text
  became a part of the key before it, such as `ssh_key_path` or `ssh_user`, and an error about the connection showed the
  private key.
- An error in HCL about a list or a block where a text, a number, `true` or `false` belongs names the key. An error in a
  `.hcl` file with JSON names the place of the mistake first.
- A plan that has the text of a key or a certificate in `security.pki.ca_cert_path` or `ca_key_path`, where the path of
  the file belongs, is an error that shows no value. The same is true for the two keys in `libvirt.migration`. `validate`
  took such a plan, and the errors of `apply` and of the `pki` commands showed the private key.
- `apply` waits until a secret that it writes next to the plan, such as the management token, is on the disk under its
  name. A power failure a moment later could take the file back.
- `SaveToFile` of the Go package `pkg/plan` writes every text so that it loads to the same one. A text of many lines that
  begins with an empty line, a space or a tab gave a file that did not load or lost a line.
- A client that asked `gitops daemon` or `norca-gitops` for `/metrics` and then did not read the answer could stop the
  runs of all bindings, the polls and the webhooks for up to a minute. It needed an answer that is larger than the
  network buffers of the system.
- A copy to a node with sudo or doas that was cut, by an interrupt or a lost connection, left its temporary file in
  `/tmp` of the node, and nothing removed it. The file may hold a secret. A later call of the `norca` program by the
  deployer on that node removes it once it is an hour old.
- An `apply` after one that was cut while it switched to the next link root goes on with the new root. It moved the files
  of the new root into place and then stopped with `the link root key ... is not the key of its certificate`, before
  the ACL policies and all that follows them. Only the `apply` after it worked. `gitops daemon` used the old root for
  one pass, and `pki rotate-link-root --immediately` did not list the new root as replaced.
- An `apply` after a `pki rotate-link-root --immediately` that was cut finishes it, and the region moves to the new root.
  Depending on the place of the cut, `apply` kept the old root without a word, or it failed with `the link root key ... is
  not the key of its certificate` or `... is not the one the rotation ... names`. When a next root was prepared before, the
  command itself failed in the same way. `gitops daemon` finishes it too.
- An apt repository with a `pin_priority` above 1000 takes an installed package without a `version` down to its version,
  as the documentation says. `apply` failed there with `Packages were downgraded and -y was used without
  --allow-downgrades`.
- With dnf 4 (RHEL, Rocky Linux and AlmaLinux 9 and 10) an installed package without a `version` stays at its version,
  as the documentation says. When another package of the plan was missing, `dnf install` named all of them and so
  upgraded the installed ones too. dnf5 never did this.
- The deployer no longer waits for a `dnf`, `yum` or `rpm` process that has ended and that its parent process has not
  cleaned up yet. `apply` waited the whole `lock_timeout` for it and then failed.
- `firewall.default_deny` with nftables works on a node without `/etc/protocols` (the package `netbase`, which a minimal
  Debian or Ubuntu does not have). `apply` failed there with `Could not resolve protocol name`.
- With firewalld, a changed range of ports that is open for any source (the allocation ports, a range of
  `extra_ports`) ends with the range of the plan open. After a narrower range no port was open until the next `apply`,
  and a shifted range left the old ports open for good, as firewalld joins ranges that overlap. The old range is
  removed now before the new one is added. An `apply` that loses its connection between the two leaves the files of
  firewalld without both ranges until the next `apply`, while the running rules stay as they are. A decommission keeps
  the record of the ports with the rules, so a node that is added again closes the ports that the plan drops later. A
  port that an administrator opened inside or next to such a range stays open, and so does the port of SSH. Ports that
  an earlier `apply` left open are not in its record: compare `firewall-cmd --permanent --list-ports` with the plan
  and remove them by hand.
- A decommission of a Windows node is not finished while one of the directories that it removes is still there, for
  example the data directory with `purge_data`, in which a file is open. The error names each of them and says that a
  task or a program that still runs can hold a file, and the next `apply` tries again. Only the last directory counted,
  so data stayed on the node without a word.
- A decommission of a Windows node no longer fails when the last directory that it removes does not exist. The node had
  nothing of Norca any more, but it stayed in the installed list with `uninstall ... failed`.
- Two runs of the deployer on one cluster no longer take the token or the request of each other. The private files with
  which the deployer calls the `norca` program on a node have a name of their own for each call. They are also removed
  when a copy breaks off, the node refuses the command or a second Ctrl-C aborts the run, and a call removes those that
  a cut run left more than an hour ago.
- A first `apply` that is cut while it saves the new cluster CA no longer leaves the certificate of the CA without its
  key. The key is written first, and the next `apply` makes a new CA.
- GitOps: a poll that finds the head of a binding while a run of the same commit is under way no longer starts a second
  run after it. The second run changed nothing, but it planned the stack again and moved `lastRun` of the status, also
  while the deployments of the commit waited for approval. A new head that a poll finds during a run is run as before.
- The directory of the scripts on Windows is checked before it is used: it and the files in it must belong to an
  administrator or SYSTEM. A directory that an earlier version made is taken as it is. The same holds for the
  working directory of the CLI on a Windows server. See [Scripts](doc/windows.md#scripts).
- The files that the deployer uploads into its directories on Windows belong to the group of the Administrators, and no
  longer to the login that uploaded them. So the login of a node can change to another administrator. See
  [The owner of the files](doc/windows.md#the-owner-of-the-files).
- `drain_on_shutdown` drains the node when the service stops. The generated `norca.hcl` had no
  `leave_on_interrupt`, so the agent ended on the SIGINT of the stop without leaving, and the drain never ran. A
  client with `drain_on_shutdown` (not on Windows) now gets `leave_on_interrupt = true`, and so does the agent
  template of the scaled nodes, whose machines get the unit with the stop timeout of the drain. A decommission
  finds the line however it is spaced and does not write it a second time.
- A poll does not replace a push to another branch or tag that waits in the debounce window. The poll of the last
  good branch took its place, and the push was lost: the poll watches the last good branch only. Of the same branch
  or tag, also when the binding names it as a full ref (`ref = "refs/heads/main"`), the newer commit runs.
- An apply whose post-cluster phase fails, or is interrupted between its steps, or that cannot save the installed
  nodes after a batch of client nodes failed reports both failures. It reported the later one alone, so the clients
  that were not provisioned went unmentioned.
- A derivative of Debian or Ubuntu (Linux Mint, Pop!_OS, elementary, LMDE, Kali) gets `libvirt-daemon-lock` only when
  its repositories have it: its version numbers its own releases, not Debian's, and its release may not have the
  package. Linux Mint 22 asked for it and failed; a derivative of Debian 13 or Ubuntu 26.04 did not get it, and
  virtlockd was missing. Debian testing and sid, which have no version, get it the same way; they got none.
- A decommission finds a server's Raft entry by its RPC address only when Serf no longer names the entry
  (`(unknown)`). A live server that took the address, such as the replacement on the same machine, was removed
  from Raft too.
- `workbook validate --rigger` gives `rigger stack validate` the values it cannot read from the files of the stack (the
  values of the run, the variables the build made, the values a value form gave) as `RIGGER_VAR_<name>`, typed, with
  a placeholder in place of each secret, never on disk: a text of a variable without a string, number or bool type
  quoted, so `"1.2"` stays a text, and a null as a null, as the servers get it (a stack whose string, number or bool
  variable is null gets a values file of its values, secrets as placeholders, which the environment cannot hold). A
  list or an object for a string, number or bool variable is an error of the stack: rigger read it as a text. A
  secret that is the whole value of a number or bool variable gets the placeholder `0` or `false`, once the deployer
  has checked that the secret converts to that type, a number within rigger's bound of 1000 digits and not infinite,
  which a stack cannot write; the error names the value, not the secret. A variable without a default that the run gives a value had
  none; a placeholder for a whole value failed a typed value (`replicas = 3`) or an object that holds a secret; and a
  values file stopped rigger from validating the stack with each of its own value files.
- The `norca binary` step of `release.source host-package` answers "not done" on a node whose bin directory has no
  norca yet. Its check ended the shell instead (`exit 1`), so the apply of a new node failed with "the condition
  could not be checked", and the install script stopped at the step.
- `gitops sync` refuses the flags of the API (`--server`, `--norca-*`) without `--object`, where it asks the running
  daemon, and `--addr` and `--api-token-env` with it, as `workbook sync` does. It ignored them.
- `workbook plan` has no `--rollback-scope`: it was checked and then ignored, the plan and the saved plan do not hold
  it. It is a flag of `workbook apply`.
- `workbook destroy` and `workbook rollback` have no `--kind`, prune, failure or `--format` flags, which they
  ignored: a destroy uninstalls every release of the stack whatever `--prune` says.
- `workbook diff` and `workbook runs` have no `--kind`, prune or failure flags, which they ignored.
- `workbook status` has no `--kind`, prune or failure flags, which it ignored; with `--addr` or `--object` it refuses
  the flags of the workbook (`-d`, `--stack`, `--namespace`, `--versions`, the values flags), which it ignored too.
- The registries `sync_registries` names are synced in the region of the run, with a timeout, as a GitOps binding
  syncs them. A workbook run sent the sync without a region, so the servers it reached synced their own, and waited
  for it without a limit.
- `workbook rollback` rolls back with the stack's own token (`tokens` of the region), as an apply of the stack does.
  It used the default token, which a region of scoped tokens may not give the right.
- `workbook import`, `test`, `cancel` and `connect test` have only the flags they read. They took every flag of
  `plan` and ignored most: `workbook import --namespace team-a` imported every namespace. Such a flag is now an
  unknown flag.
- `workbook import` writes a namespace, an ACL policy or a Variable whose name is no name of a resource file
  (`Ops.ReadOnly`) under its label, with the name in a `name` attribute, as roles already were; a quota or a job of
  such a name, named by its own text, is left out with the reason. They were written under their names, which the
  workbook then refused.
- `workbook import` writes the rules of an ACL policy as a heredoc only when it reads back byte for byte. Rules whose
  lines were all indented, or that had a line of white space only, changed, and the first plan showed a change.
- `workbook apply plan.json` finishes an interrupted apply of the same plan. What the first apply did plans unchanged
  now, which was a stale plan, so the saved plan could not be applied any more. A plan that does no more than the
  saved one passes; a change it did not have is still stale.
- `workbook import --kind variable` writes a file for each Variable when two paths make one file name (`app/db` and
  `app-db`; one was lost), leaves out the state of the GitOps bindings (`gitops/<binding>/...`), and reads a path with
  `?`, `#` or `%` (which failed the whole kind).
- Over SSH, a file a step removes runs its apply as a written file does, as in the install script of a machine. No
  step has both yet, so nothing changes today.
- With firewalld, the deployer no longer turns on masquerading in the trusted zone of the bridge, and removes it where
  an earlier version did. A zone's masquerade applies to traffic leaving through its interfaces, so every connection
  into an allocation reached it from the bridge's address; the CNI bridge masquerades the allocations' own traffic.
- A port of `firewall.extra_ports` reaches a workload in bridge mode where the deployer's nftables table filters the
  bridge. The table dropped new connections into the bridge from sources outside `ephemeral_cidrs`, so a static port
  allowed from another network was not reachable. Its sources are let in at that port only.
- The log of a dnf package installed at an epoch other than 0 names its version (`package p 2:1.0-1`). It was empty.
- An apt repository password with whitespace is refused, in the plan and after it is decrypted. apt reads its
  `auth.conf` as tokens with no quoting, so a space cut the password; a decrypted one was not checked for line breaks
  at all.
- The stamp of an apt repository without `update_cache` is computed on the host. Its digest also covers the
  credentials file, and it was on the command line of the step, visible in `ps`.
- A failed `dnf makecache` or `apk update` after a change of a repository is retried on the next apply, as `apt-get
  update` is: a digest of the repository files, written after a successful read, is the check. Once the files were in
  place, the next apply skipped the read.
- A value of a workbook that starts with `@` can be written `@@` (`"@@daily"` is the text `@daily`), as in the plan.
  Every such value was taken for a file, so a written stack could not be given one.
- A stack of the plan's `rigger` section whose `rigger` block has no name is reported as such by the workbook commands.
  The message read `%!w(<nil>)`.
- A symbolic link at `kv/_kv.hcl` is refused, as everywhere else in a workbook. Its name starts with `_`, so the
  check left it out, and the link was followed out of the workbook.
- `workbook init` refuses a name the workbook does not take (`-d Cluster_Config` without `--name`) before it writes
  anything. It made a workbook every command then refused.
- A written stack of a workbook takes the child modules its modules call as siblings (`source = "../helper"` in a
  `modules.hcl`) from the workbook's `modules/`, and theirs in turn. Only the modules the stack called itself were
  copied, and the plan failed on the missing child.
- A file whose name starts with `_` inside a written stack or module of a workbook (`stacks/data/files/_helpers.tpl`)
  is sent with it. It was left out as a draft, so the stack missed a file that `rigger stack plan` reads.
- A workbook object whose file name breaks Rigger's rule for names (`Team.Ops.acl.hcl`) or whose block is labelled
  with another name (`policy "other"` in `x.acl.hcl`) is refused when the workbook is loaded. `validate` passed it,
  and the plan failed.
- The Consul KV values of a workbook are refused offline when, compressed as Norca stores a release revision, they
  exceed its content limit (about 224 KiB). The servers check that limit only when they apply, so `plan` passed and
  `apply` failed.
- A release the plan would remove, kept because the binding does not prune, no longer holds its stack (and the stacks
  after it) for the watcher's own job or for a kind outside `policy.auto_apply`. It changes nothing.
- A Consul KV value of the workbook whose text is not in Unicode NFC (a decomposed `é`) goes as `value_base64`, so it
  is stored byte for byte. HCL normalizes its strings, and the value was stored with other bytes.
- `workbook validate --rigger` gives `rigger stack validate` a value for each variable the build makes (a resolved
  secret, a decrypted KV value), a placeholder, never the secret. Those variables have no default, so every stack with
  a value form failed, the shipped example too.
- A path of the workbook startup configuration that starts with `~/` (`ssh_key_path`, `known_hosts_file`, `tofu_file`,
  `key_file`, `token_file`, `ca_cert`) is in the home directory. It was joined to the directory of the configuration.
- A JSON plan or file takes JSON's `\/` escape. It was read through YAML, which does not know it, and failed to load.
- `network.dynamic_ports` is refused when it holds a port of the agent (`http`, `rpc`, `serf`, the bus ports). A task
  given such a port could not start.
- The port range of a libvirt migration that is turned off is no longer checked against the dynamic and Norca ports:
  it takes none, and a plan with such a block was refused.
- A GitOps notification may name a binding of the other block (`gitops` and `rigger.gitops`): the daemon runs both
  with one set of notifications. It was refused as "not in the plan".
- A value that starts with `!enc:` but is not in the form `secret encrypt` writes (`!enc:v1:aes-gcm:`) is refused,
  in the gossip key at validation and in every credential the engine decrypts. It was used as written.
- Two nodes of the inventory are told apart however their addresses are written: the same `cluster_address`, another
  spelling of one IPv6 address, or a hostname in another case are refused as duplicates. They passed, and the nodes
  clashed in the cluster.
- `connection.ssh_key_path` and `connection.known_hosts_file` are relative to the plan, as its other paths. They were
  read relative to the working directory, so `apply` from another directory did not find them.
- An IPv6 node address is bracketed before its port in the advertise addresses and the `retry_join` list of the agent
  configuration. `fd00::10` became `fd00::10:4647`, which is another address.
- `policy.auto_apply: []` (apply no stack of the workbook) survives a save of the plan and JSON. It was dropped as
  empty, and read back as unset, which applies every stack.
- Validation refuses what the Norca agent refuses at its start: a `raft_multiplier` outside 1 to 10, an unknown
  `log_level`, a `backup.schedule` that is no cron expression (or never comes), and a `path` on an `s3` backup
  destination. Such a plan was installed and the agent did not start.
- The path of a bootstrap secret or Variable is checked against Norca's own rule: no `.`, at most 256 characters for a
  secret and 128 for a Variable. A path Norca refuses passed validation and failed during the apply.
- `node_pools` refuses the name `default` as it refuses `all`: Norca does not let its own pools change, and refused it
  only after the install.
- A text of an HCL plan or file reaches the plan as written. A heredoc that started with a tab or with empty lines
  failed to load, and leading line breaks could be lost on the way through YAML.
- A node whose `host` is its `hostname` is no longer refused as a duplicate of itself.
- `gitops status` warns when it has no client for the cluster (an unreadable CA file) and therefore shows no status
  of the bindings. It left the status out without a word.
- `gitops rollback` of a binding whose run only plans (mode `plan-only`, a freeze) fails and leaves the status alone.
  It said "rolled back … and paused" and paused the binding, though nothing was applied.
- The GitOps drift check skips a binding while a run of it is under way. The releases being applied were recorded as
  drifted, and a binding that heals could schedule a heal for them.
- The GitOps binding status keeps the outputs of a stack up to 16 KiB together, noting one that does not fit with its
  size. A large output made the status larger than the 64 KiB Norca takes, and the status was no longer written.
- A commit only planned outside the GitOps change window is applied by a later poll when the run at the opening of
  the window did not happen (the binding was paused, the daemon down). Its plan made it the good commit, and it was
  never applied.
- `gitops rollback`, `gitops destroy` and `gitops pause`/`resume` make their change on the binding status as it is when
  they write it. They wrote back the status read at their start, so what the daemon recorded meanwhile was lost.
- A GitOps run that succeeds ends the wait for the change window whatever it found. One at the opening with nothing
  to apply left the binding "waiting", and a restart of the daemon armed the timer again.
- `gitops cancel` and `cancel_on_shutdown` cancel the first apply of a stack or published-stack binding too. The status
  named the stack only after a run succeeded, so during the first apply there was no operation to find.
- A GitOps run whose Norca operation failed or was cancelled is not retried as transient when the operation's error
  names a network failure (a job's health check that met a refused connection). It was applied again up to
  `max_failures`, or without end with 0.
- The decrypted secrets in the `values` of a GitOps binding are redacted from the outputs a stack or published-stack
  run reports, as the workbook already did. An output not marked sensitive carried them into the log and the status
  Variable.
- The GitOps notifications of a rejected or failed approved deployment, and the error an image update keeps after a
  failed run, are redacted as the log is. A token or password in them was sent and stored as it was.
- A GitOps image update recognises a running image pinned to its digest (`repo:tag@sha256:...`). The repository was
  read as `repo:tag`, so the update never matched and stayed "applying".
- A node scaling Variable over the 64 KiB Norca takes stops the apply before it is sent, with its size and, for
  `install: boot`, the size of the install script in it. Norca's refusal came only after the earlier Variable was
  written.
- The decommission of a server finds its Raft entry by its RPC address too. A server Serf no longer lists is named
  "(unknown)" in the Raft configuration, so with autopilot cleanup off it stayed a voter.
- A node certificate is kept only when its key file holds its key. An issue cut off after the key was written, before
  the certificate, left a pair the agent could not load, and later applies kept it.
- The decommission of a client registered twice under its name (an earlier registration left down) drains the node
  that runs and purges both. The first of the name was taken, which could be the down one.
- The install script no longer reports `/var/lib/norca-deployer` as changed on every run with Consul DNS forwarding:
  the DNS step set it to 0755, the machine steps to 0700. Both keep it at 0700.
- A file copied with sudo or doas whose install fails (a password asked for, the command not allowed) no longer
  leaves its temporary file, which may hold a secret, in `/tmp` of the node.
- A libvirt restart whose migration check got no answer from virsh also looks at virtqemud when the start of the
  sockets before it may stop that daemon. Without migration only virtproxyd was looked at, so virtqemud could be
  stopped while a migration might run.
- The removal of the libvirt migration setup keeps the options the operator put into `LIBVIRTD_OPTS` after the first
  apply. The record kept the line of the first apply, and the removal wrote it back.
- The libvirt sockets step holds when a socket is inactive while its service runs, the state its apply leaves. Every
  apply reported a change for it (with an `restorecon` on RHEL and the same notes again).
- The GitOps operator's run clients take the TLS settings of the SDK (`NORCA_CACERT`, the client certificate, the server
  name) for an https `NORCA_ADDR`. They had none, so outside the task-API socket every run failed TLS verification.
- The `ca_cert` of a proxy is trusted next to the CA of the cluster. With both, the proxy CA was left out, and a proxy
  that inspects TLS was refused as of an unknown authority.
- The `[TOFU] Trusting host key` notice goes to standard error: on the first contact through an SSH proxy with
  `host_key_checking = "tofu"` it came before the JSON of `--format json` on standard output.
- The probe of a node reads the standard output of its command only. A line a shell rc file writes to standard error
  (a `setlocale` warning) was read as the user id, and the probe failed with "unexpected user id".
- `workbook plan` and `apply` with `--prune` stop when the releases of removed namespace directories cannot be looked
  for (a token that may not list every namespace). The failure was a warning, so the releases stayed running and the
  command ended with 0.
- `rollback_scope = run` also rolls back the releases the failing stack upgraded before its operation failed or was
  interrupted. Only the stacks before it were rolled back; the failing stack's own upgrades stayed.
- `workbook import` writes the schema `version` of an object kind. It was left out, so a kind at version 3 went
  into the tree at 1, and the servers refused the first apply of the stack of the cluster-wide objects.
- The libvirt daemon of Ubuntu 26.04 and later gets `libvirt-daemon-lock`, as Debian 13 does: virtlockd is in that
  package there, which only a Recommends pulls, and apt installs without them, so `virtlockd.socket` was missing.
- The removal of the libvirt migration setup restarts only the daemons that run (`systemctl try-restart`,
  `rc-service --ifstarted`), as the uninstall script does. On a node whose daemon unit was removed by hand the
  restart failed with "Unit not found", and the marker and the record stayed and blocked every later apply.
- A GitOps Binding whose invalid spec is corrected and paused in one edit no longer keeps the error of the invalid
  spec: setting the pause wrote the status first, and its Degraded no longer named InvalidSpec, so it stayed.
- The GitOps operator runs a Binding whose spec changed while it was paused when the pause ends. The change was
  recorded as served though its run was skipped, so after the unpause nothing ran and the status said InSync.
- An SSH bastion of a `proxy` block that is gone without a word no longer holds the connections through it for ever: a
  session without an answer to a keepalive for 90 seconds is closed, and the next connection opens a new one.
- A decommission entry keeps every key of its `connection`. Without a user, a key or a password in it, the others
  (`ssh_port`, `host_key_checking`, `known_hosts_file`, `become`) were dropped without a word, so a written `strict` did
  not count. An entry with only a `known_hosts_file` and a user turned a stored `strict` into `tofu`.
- An abort ends a connection to a node also while the node does the SSH handshake or starts SFTP.
- A connection the bastion refuses no longer closes the SSH session of the tunnel: every other connection through
  it ended with EOF. Only a dial that fails without an answer of the bastion opens the session again.
- A GitOps run whose binding status cannot be read does not start, as the poll does not. It went on with an empty
  status, so a push applied a paused binding when the read failed for a moment.
- The GitOps debounce window keeps the trigger that weighs most, not the last one: a push no longer turns a waiting
  `gitops sync` into a push run (which a Degraded binding does not take), and a heal no longer replaces a waiting push,
  which then applied the last good commit, and, with polling off, never the pushed one.
- The releases a GitOps operation changed before it was interrupted (the leader changed) are of the run. Only the
  operation applied after it counted: those releases were not tested nor taken through approval gates, and when
  nothing was left to do the run ended "in sync", without a notice and without recording the applied commit.
- `gitops resume` after `gitops destroy` installs the binding again. The destroy kept the last good commit, so the
  poll found the head good and ran nothing, and the binding showed InSync with its stacks gone.
- A GitOps run that waited 10 minutes for another operation of its stack is tried again at the next poll. The
  failure counted as permanent, so the good commit waited for a new one.
- GitOps takes the `204 No Content` with which Norca answers the delete of a binding's image updates Variable as a
  success; it reported the delete that succeeded as an error.
- The credentials of the program (`NORCA_TOKEN`, `NORCA_DEPLOYER_SECRET_KEY`, ...) are refused as `!env:` values in
  any case of their letters. Windows reads the environment without regard to case, so `!env:norca_token` with
  `values.env = ["*"]` read the management token into a workbook.
- An interrupt after a batch of clients failed reports that failure with the interrupt; it reported the interrupt
  alone.
- An interrupt while servers added to a running cluster are started checks the servers already started before the
  apply stops, and clears their restart markers. They were left unchecked, and the next apply restarted them again.
- The first Ctrl-C in the post-cluster phase stops the apply after the step in progress, with exit code 130. The
  phase did not look at it: after the message that it stops, the decommission, the secrets, the Rigger stack and
  GitOps ran, and the apply ended with `[SUCCESS]` and 0. The second Ctrl-C now also ends a local Rigger program.
- A switch of `release.source` to `host-package` replaces the binary of the former source. The step was satisfied by
  any executable `bin_dir/norca`, so the downloaded binary stayed, nothing was linked, and the updates of the package
  had no effect. The `norca` of `bin_dir` must now be the file the package manager lists for the package.
- A request body sent to the CLI of a Windows first server keeps its non-ASCII characters. Windows PowerShell 5.1
  read the body file as ANSI and piped it to `norca.exe` as ASCII, so a secret, Variable or ACL policy with `é` or `ü`
  was stored with `?`, and its recorded digest kept it from being corrected.
- A node whose sudo or login writes to standard error on every command (`sudo: unable to resolve host x`) no longer
  looks as if its agent were stopped, and the answers of its API are read without that text. The output joined
  standard error to standard output, so `systemctl is-active` never read `active` and an apply on a running cluster
  started all servers at once as a new cluster. The state of the service is now the exit status of
  `systemctl is-active --quiet`, and the CLI calls read the standard output of the command alone, with the CLI's own
  verbose lines joined into it.
- The decommission of a server that runs a client too (`client_settings`) drains the client before the server leaves
  Raft and purges it after the uninstall. It went by the role alone: the uninstall killed the allocations without a
  drain, and the node stayed listed as down.
- `workbook import` keeps the ID of an external service registration. It read the ID of the Consul-compatible API
  only, so a service applied with `id = "db-primary"` was written without it and the next apply made a second
  registration; two registrations of one service (`db-1`, `db-2` of `db`) wrote the same file, the second over the
  first; and a registration a release owns by its ID was imported too. A registration is now written to a file named
  by its ID, and one whose file another took is listed, not written over.
- `workbook import` leaves out a job submitted with values of its variables (`norca job run -var ...`, a var file) and
  lists it with the names of the `-var` variables. It wrote the source without the values, which the next apply
  submitted as another job, or failed on a variable without a default.
- A saved workbook plan is stale when a value of a stack changed, not only a file: a plan made with `replicas = 3` was
  applied with `replicas = 30` (another region value, `!env:`, `@file` or KV value) without a word. The values that
  hold a secret go into the digest through scrypt, never as a plain hash. Plans saved before this version are stale.
- An empty `libvirt:` key in a YAML plan is an error. YAML reads it as null, so a block whose presence turns libvirt
  on meant "no libvirt": nothing was installed, and on hosts set up before, the apply removed the migration setup.
  `libvirt: {}` is the block with its defaults.
- `workbook: false` (or any value that is no block) in a YAML or JSON GitOps binding is an error. Its presence made
  the binding a workbook binding, so `false` meant the opposite of what it says; only `null` left it a stack binding.
- An attribute given twice in one block of an HCL plan is an error, as a repeated key is in YAML and JSON. The plan
  kept the last value (`tls_enabled = true`, then `tls_enabled = false`: TLS off; the same with `acl { enabled }`) and
  joined repeated lists, without a word.
- SSH host certificates work with `host_key_checking` `strict` and `tofu`. A node known by a `@cert-authority` line
  was refused as "host key changed": the connection asked for the type of the authority's key as a host key, not
  for the certificate. With `tofu`, a node that showed a certificate had the certificate recorded, and the next
  connection to it, and to any other node with a certificate, failed. The connection now asks for a certificate where
  an authority is known, and `tofu` records the key of a certificate no known authority signed. A key that is refused
  for another reason than a mismatch is reported as refused, not as changed.
- The `hosts` section no longer deletes the rest of `/etc/hosts` when its end line was removed by hand. Every line
  after `# BEGIN norca-deployer` was taken as the section and dropped, the administrator's own lines too, on every
  apply. Such a file now fails the apply of the node with what to do, and is left as it is.
- `firewall.default_deny` no longer locks SSH out of a node without `ss` and without IPv6 (Alpine without
  `iproute2`, `ipv6.disable=1`). The listing of the ports of `sshd` failed there on the missing `/proc/net/tcp6`, and
  a failed listing gave no port at all, without a warning, so with `connection.mode: local` no SSH rule was made. A
  missing `tcp6` no longer fails the listing, and a listing that fails assumes port 22 with a warning.
- `libvirt.migration` works on a node reached as a user with `become` (sudo or doas). Reading a file that is not
  there failed instead of reading as missing, so the preflight stopped with "the plan does not fit the nodes" on every
  fresh Debian or Ubuntu node, where `/etc/default/libvirtd` or `/etc/sysconfig/libvirtd` does not exist yet.
- The plans of several regions in one directory each write their `secrets.bootstrap` entries with `overwrite: true`.
  The deployer kept the digest of a written entry without its region, so the second region found the first one's
  digest, printed "unchanged (skipped)" and never wrote the entry to its own servers. The first apply after this
  change writes such entries once more.
- A plan of one voter and a standby or observer master starts. Every master got `bootstrap_expect` in its
  configuration, and Norca refuses a server that does not vote with `bootstrap_expect = 1`, so the agent of the
  standby or observer stopped at its start and the apply timed out waiting for it. Only the voters get
  `bootstrap_expect` now; the other servers join.
- `network.bind_address` with a specific address or template (`10.0.0.5`, `{{ GetPrivateIP }}`) no longer fails every
  health check of an apply. The deployer calls the agent on the node at `127.0.0.1`, but the agent listened only on
  the bind address, so a new cluster never got past its first server. HTTP now also listens on `127.0.0.1`, unless the
  bind address is a wildcard or `127.0.0.1`.
- A GitOps binding with `filter_tags` or `filter_branches` is polled on the tag or branch its webhook deployed last.
  The poll followed only the binding's branch, so one poll interval after a webhook deployed the tag `v1`, it deployed
  the head of the branch in its place, and each later tag the same way. The status keeps the ref as `lastGoodRef`.
- A value form of the OIDC client secret of an auth method in `config = { ... }` or in a `dynamic "config"` block is
  refused. Only the `config` block was resolved; the other forms were sent as they are, so the servers got the
  ciphertext or `"!env:NAME"` as the client secret, without a warning. A client secret in plain text there is taken
  with a warning, as in the block.
- Security: a file of `namespaces/<ns>/` whose object names another namespace (`namespace = "prod"` in
  `namespaces/apps/jobs/api.norca.hcl`) is refused. The servers keep the namespace a job names, so the job landed in
  `prod` from the stack of `apps`, past the owners of the directory and the watcher's guard of its own job.
- `workbook apply --replan` without `PLAN_FILE` is a usage error (exit code 2). It planned and applied the workbook
  as a plain apply, with `--yes` without asking, although `--replan` applies nothing; a plan file left out, or an
  unquoted empty shell variable, did it. `--max-plan-age` must be positive: 0 or a negative value turned the age check
  of a saved plan off.
- The drift check of a GitOps binding looks only at the releases of its own stacks, by namespace and name. It took
  every release whose stack had the name of one of the binding's stacks, in any namespace: the drift of `staging/web`
  made the binding of `production/web` Drifted, a heal rolled the other team's release back with the binding's
  client, and an approval gate of that release made the binding wait for it.
- Security: a webhook no longer deploys another revision than the `ref` of a binding pinned by `ref`. The run
  fetched the branch or tag of the event in place of the ref: with `ref = "master"` a push of a tag named `master`
  deployed the tag's commit, and with `ref = "refs/tags/v1"` a push to a branch named `refs/tags/v1` deployed that
  branch, past the protection of the real ref, until the next poll. The run now keeps the ref and resolves it as the
  poll does.
- A `ref` that names a signed annotated tag is verified by the tag on every path. The poll, a heal and a rollback,
  which pin the commit, and a `ref` written as `refs/tags/<name>` checked only the signature of the commit, so a
  binding of a signed tag on an unsigned commit failed its poll and never deployed without `gitops sync`.
- Security: the management token no longer shows up in an error of the deployer. `operator api -verbose`, which
  the deployer calls on the nodes, prints the request headers with the token, also when the request fails, and the
  deployer put that output into its errors: in the terminal or the CI log, and through the API proxy of `run_on:
  local` into the 502 answer that the rigger program reads. The deployer now replaces the token with `<redacted>` in
  the output and the errors of every call of the norca CLI on a node.
- Security: `firewall.ephemeral_cidrs` limits allocations in bridge mode with ufw and firewalld too. Their forward
  rules never did: the client's CNI chain accepts every source into the bridge first, so a mapped port answered every
  network of the node, also with `default_deny`. Where ufw denies incoming traffic, and with firewalld, a node with
  `nft` now gets the deployer's table `inet norca` with only its forward filter (new connections into the bridge from
  other sources are dropped); without `nft` the apply warns (install `nftables` with `host_packages`). `plan` prints
  where bridge mode is filtered, and the warning about `DEFAULT_FORWARD_POLICY` no longer says that `DROP` limits
  bridge mode. The boot unit and the OpenRC service of the table start after firewalld and ufw.
- `workbook plan` shows the changes the servers did not compare, with the reason (`not checked: the token may not
  read acl-policy`); they were shown as bare updates before.
- `--namespace` and `--stack` of `workbook plan` and `apply` reach the stack of a namespace directory that is gone,
  whose release an apply with `--prune` removes; they were a usage error before.
- `workbook import` leaves out the namespace `norca-system`, which `norca-deployer apply` creates, and
  `--deploy-plan` reports a namespace the node plan creates and the workbook has.
- A syntax error of a workbook file names the file of the workbook, not the file of the generated module.
- `workbook import` writes the rules of an ACL policy as a heredoc when one keeps them byte for byte.
- `workbook import` writes a quota in the file format of `norca quota init` (`limit { region, region_limit { cpu,
  memory, memory_max }, variables_limit, allocations }`, `task_defaults`, `task_max`, `enforce`) and an external
  service in the one of `norca service apply` (`address`, `port`, `tags`, `meta`, `check` and `checked_by` blocks,
  durations as `"10s"`), which Rigger decodes them with. It wrote the fields of their API types (`limits = [...]`,
  `service = {...}`), which the servers refused ("invalid key: limits"), so the apply after an import failed. A
  quota with what that format can't hold (cores, disk, networks or devices in a region limit) is left out with the
  reason.
- The heal of a drift no longer hides a changed secret of a CSI volume or a changed OIDC client secret of an auth
  method. A revision holds no such secrets, so the rollback of the heal sent none: the servers kept the secret changed
  by hand, recorded it as the release's, and the drift was gone from the next check although the secret was not
  restored. A workbook binding now applies the stacks of such releases again from its last good commit, with the
  daemon's token and the secrets resolved from their value forms, and only when their plans apply exactly the
  drifted releases again as they were deployed (servers whose Rigger plans a drifted release as an upgrade); the
  guards of a run (prune, `limits.kinds`, `max_changes`) and the watcher's own job still block it, `auto_apply` does
  not hold it. A stack binding, whose secrets the deployer does not hold, leaves such a release drifted, logs and
  notifies why (event `drifted`), and rolls back its other drifted releases as before.

## v0.1.0

The first release of norca-deployer: the installer and lifecycle tool of Norca clusters, its GitOps controller, and
the platform workbook, which keeps the objects of a running platform in a directory of files.

norca-deployer is licensed under the Apache License 2.0; the archives carry `LICENSE`, `NOTICE` and
`THIRD_PARTY_NOTICES.md` (the licenses of the Go modules in the binary).

### Requirements

- **Norca 0.3.0** servers, with Rigger stacks (the stack plan, apply, status and destroy API) and the release engine.
- **Removing a namespace with a workbook** needs a Norca build of `main` from 2026-11-29 on (`68589e703`), which
  deletes the ended operations of Rigger with their namespace; the next Norca release has it. With an older build the
  namespace delete is refused ("contains at least one custom object"); everything else works. The same builds mark
  the revision of a release apply that a leader change interrupted failed (`9c474906b`); older ones leave it pending
  in the history.
- Building from source: Go 1.26 or newer, no cgo. The release archives are built for Linux, macOS and Windows,
  amd64 and arm64.

### Cluster installation and lifecycle

- A declarative plan (YAML or HCL) installs, configures and upgrades the Norca servers and clients over SSH, or on
  the local machine: Linux (Debian, Ubuntu, RHEL and its rebuilds, Alpine) and Windows nodes, systemd and OpenRC,
  per-node datacenters and multi-region federation.
- Rolling restarts of changed nodes only, with health checks: a server restarts only while every other server is
  healthy and sees a leader, new servers start before the running ones roll, and a restart that an interrupted or
  failed apply left undone (a marker on the node) is done by the next apply.
- Node addition and decommission: a server leaves Raft gracefully before it is uninstalled (several in one apply),
  only while the other servers keep a majority;
  a node that cannot be reached or uninstalled fails the apply unless its entry says `unreachable: true`; a renamed
  node on the same host is refused with the way to rename it; replacing all servers in one apply is refused (add
  the new servers first, then decommission the old ones). Node pools, labels, host networks and reserved
  resources.
- Security: an internal CA with mTLS certificates (never valid past the CA, a warning 180 days before the CA ends),
  gossip encryption, ACL bootstrap (a new cluster is bootstrapped with the stored management token, which is never
  set aside), SPIFFE IDs, intermediate CAs and the name-constrained node CA of the node
  scaling operator; secrets in the plan as quoted `!enc:` values. A master key that is named but cannot be used stops
  the command; with a master key every secret the deployer stores is encrypted, the ones of earlier applies too.
- Artifacts downloaded and verified on the deployer machine before any node is changed (the nodes need no internet),
  with a digest per platform (`release.checksums_sha256`, `cni.checksums_sha256`) or the release's `SHA256SUMS`.
  Host packages (APT, dnf, apk) with pinned versions (also downgraded to them), repositories removed when they
  leave the plan, scripts per phase, firewall rules (ufw, firewalld, nftables, iptables with IPv6), tuning,
  bootstrap secrets (`@path` for a file, `@@` for a literal `@`), Variables and ACL policies.
- The plan is checked strictly: an unknown key at any depth, an unquoted `!` value, a second YAML document, a value of
  the wrong kind in HCL, and a stray command-line argument are errors.

### Rigger stacks and GitOps

- A Rigger stack of the plan applied by the servers, and stack bindings that apply stacks from Forgejo, Gitea,
  GitHub and GitLab repositories (or published stacks of a registry): `gitops run`, on every `apply`, and the
  `gitops daemon` (webhooks with HMAC, polling, debounce).
- A binding that applies needs a signed commit or tag; so does a plan-only binding run by a webhook or by polling,
  until the servers evaluate stacks in a process of their own.
- A binding follows its `branch`, `ref` or `tag` (`main` when none is set) on every path; a push only triggers a run
  of the current head, so an old delivery replayed changes nothing. Generated values (`!generate:`, `!nkey-*`) of a
  binding are made by `apply` and only read by `gitops run` and the daemon. Any forge `provider` goes with any
  repository block; Forgejo and GitLab under a path prefix, and a client certificate towards the cluster
  (`--norca-client-cert`), are supported.
- The binding status in the cluster (a restarted daemon goes on from it), retries of transient failures, `Degraded`
  after `max_failures`, `gitops pause|resume|sync|cancel|destroy|rollback|status|logs|images`.
- Drift of the releases is checked every `drift_interval`; `heal` sets a drifted release back to its deployed
  revision.
- Change windows (`policy.window`) and a `freeze` file in the repository stop the applies, not the watching.
- Tests after an apply with rollback on a failure, notifications (JSON, Slack, Mattermost), Prometheus metrics,
  the pending image-update markers of an image updater, proxies and SSH bastions on the way to Git and to the API.

### The platform workbook

- `norca-deployer workbook` keeps the objects of a running platform in a workbook, a directory usually in a Git repository:
  namespaces, quotas, ACL policies, admission policies, object kinds, jobs, Variables, secrets, external services,
  objects, and Rigger stacks written by hand with shared modules. The workbook is applied as Rigger stacks; the servers
  own, prune and check the drift of what it created, and the deployer keeps no state.
- `init`, `validate` (also `--rigger`, `--changed-since`), `build`, `plan` (`--detailed-exitcode`, JSON, saved
  plans), `apply` (guards for deletes, kinds and the number of changes; atomic restores; `--rollback-scope run`),
  `status`, `diff`, `runs`, `graph`, `test`, `cancel`, `rollback`, `destroy`, `import`, `connect test`, `fmt`,
  `convert`, `rekey`.
- `workbook import` writes a live platform as the files of a workbook; the first apply takes the objects over unchanged.
- `workbook watch` runs the workbook continuously: one workbook binding from the `watch` block of `norca-workbook.hcl`, with its own
  API (`/v1/workbook/status|runs|logs|drift|graph|sync|pause|resume`), the watcher's own job never applied or healed,
  and a `SIGHUP` reload of its configuration.
- Placements and proxies (HTTP CONNECT, SOCKS5, an SSH bastion) for the API and the Git hosts, with probes that are
  remembered.
- The values of a workbook: `!enc:` with the workbook's own key, `@path` below a values directory, `!env:` for allowed
  names only, and `!generate:` made by the servers. A secret never appears in a plan, an output or an error.

### Known limits

- A namespace directory of a workbook is one release and holds at most **256 objects** (Norca's limit per release);
  a larger namespace is refused before anything is sent. Larger groups go into written stacks.
- The format of the workbook is `norca.io/workbook/v1alpha1`: a later release may change it, with `workbook convert
  --to-version` to rewrite the manifests.
- A run of a workbook or a binding goes to one region, through that region's endpoint; several regions are several
  runs.
- The deployer installs no services: run `gitops daemon` and `workbook watch` under the supervisor of your system
  (systemd, a Windows service wrapper, a container, or a Norca job; see `doc/workbook-watch.md`).
- `SIGHUP` reload is not available on Windows.

### Not in this release

- The operator form of the GitOps controller (bindings as objects of the cluster, leader election, high
  availability).
- Kinds Rigger does not register yet: ACL roles, auth methods and binding rules, node pools, network policies,
  service intentions, CSI volumes, Consul KV entries, the scheduler and autopilot configurations.
