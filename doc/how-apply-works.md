# How `apply` Works

`apply` brings every node to the state the plan describes. **It is idempotent: running it again on an unchanged plan changes nothing and restarts nothing.**

## Stages

```text
==> [1/5] Preparing Security, PKI and artifacts...
==> [2/5] Provisioning Master (Server) nodes (3 nodes)...
==> [3/5] Rolling restart of Master nodes...
==> [4/5] Provisioning Client (Worker) nodes (3 nodes)...
==> [5/5] Post-Cluster phase (ACL, decommission, secrets, Rigger stack & GitOps)...
```

### 1. Preparation (operator machine)

- Loads the list of installed nodes and compares it with the plan. A node that was installed but is neither in the inventory nor under `decommission`, or that changed its role, stops the run before anything changes (see [Adding and removing nodes](adding-and-removing-nodes.md)).
- Loads or creates the CA (see [Security](security.md)).
- Loads or generates the gossip key.
- Connects to every node and finds out what it is: the family of its operating system, its package manager, its init system and how commands get root (`sudo` or `doas`). Each node prints a `Host:` line. Then the plan is checked against the nodes: the block of `host_packages` of each node's package manager, the package of `release.source: host-package`, the interpreter of the scripts. A node that cannot be reached or driven, or a plan that does not fit a node, stops the run **before anything changes** (a client that cannot be reached is reported and skipped, as before).
- Compares the CA of the nodes with its own (see **Lost state** under [Local state](#local-state)).
- Resolves the artifacts for the platforms of the nodes (operating system, architecture, C library): the Norca binary and the CNI archive are downloaded once, verified with SHA-256 and cached in `.norca-deployer/cache/`. So are the files of [`programs`](host-packages-and-scripts.md#programs). A wrong `release.version`, a checksum that does not match or no network stops the run **before anything changes** on a node.

### 2. Server preparation (in parallel, no restarts)

On every server, in this order:

1. The names of the `hosts` section in `/etc/hosts` (Linux; see [Names in /etc/hosts](networking-and-tuning.md#names-in-etchosts))
2. `pre_install` scripts
3. Repositories and packages of the node's package manager (`host_packages.apt`, `dnf` or `apk`)
4. On OpenRC (Alpine): the dependencies of the services read again and the cgroups mounted, so that a `post_packages` script can start a service of the packages (see [Host packages and scripts](host-packages-and-scripts.md))
5. Programs (`programs`; only copied when the SHA-256 differs), and the removal of those that the node no longer gets
6. `post_packages` scripts
7. Kernel tuning (sysctl, modules; `tuning.apply_sysctl`) or Windows tuning (`tuning.windows_long_paths`)
8. The DNS of the host for the Consul domain (`consul.dns_forwarding`, Linux)
9. Directories (bin, config, data, log, tls; CNI and app volumes on client nodes) and the directories of `custom_host_volumes`
10. Norca binary (only copied when its SHA-256 differs)
11. CNI plugins (nodes that run a client)
12. TLS certificates (kept while still valid for the node)
13. `norca.hcl`
14. Firewall rules (`tuning.apply_firewall_rules`, Linux)
15. Service unit (systemd, OpenRC or Windows service)
16. On RHEL with SELinux: the labels of what was written

Each item is a step: its files are written only when their content differs, and its change runs only when its check finds something to do, so **a second `apply` changes nothing**. The commands run in `sh` on the node (dash on Debian and Ubuntu), each starting with a comment that names its step (`# apply: apt packages`). The install script of a scaled machine is made of the same steps (see [Node scaling machines](node-scaling-machines.md)).

The deployer records for each node whether the binary, a certificate, `norca.hcl` or the service unit changed. Before the first of these steps it writes a restart marker on the node (`/var/lib/norca-deployer/restart-pending`, on Windows `C:\ProgramData\norca-deployer\restart-pending`); the marker is removed after the agent was restarted and is healthy, or at once when nothing changed. A node that still has the marker at the next `apply` (its restart failed, another node failed first, or the apply was interrupted) is restarted, although its files are unchanged by then. If any server fails here, the run stops **before any agent is restarted**.

### 3. Server restarts

- **New cluster** (no server agent running yet): all servers start at once. A single server cannot elect a leader before `bootstrap_expect` servers have joined.
- **Existing cluster:** a server whose agent is not running (a server added to the plan) is started first and joins the running ones. Then only changed servers restart, **one at a time**. After each restart the deployer waits until:
  - `/v1/agent/health?type=server` is OK,
  - a leader is elected (`/v1/status/leader`),
  - all servers of the plan are Raft peers (`/v1/status/peers`).

  Before a server is restarted, every other server of the plan must answer its health check and see a leader (the Raft peer count cannot show a stopped server: it stays in the configuration). A server that is not healthy within `upgrade.health_timeout` seconds, the restarted one or another one, stops the rollout and the remaining servers are left untouched, so a restart never takes away the quorum that a stopped server left. (A cluster of one or two servers has no failure tolerance: its restart is an outage either way.)
- `post_install` scripts run on each server afterwards.

### 4. Clients

Clients are prepared in parallel like the servers, then restarted in batches of `upgrade.max_parallel_clients`. Each client reports one of:

```text
    [10.0.0.21] restarting...
    [OK] [10.0.0.21] healthy
    [10.0.0.22] unchanged, not restarted
```

**Allocations keep running while a client agent restarts.** A failed batch stops the rollout. `post_install` scripts run after each client is healthy.

### 5. Post-cluster tasks (through the first server)

- **ACL bootstrap** once, when `security.acl.auto_bootstrap` is set; the token is stored locally.
- **Decommission:** clients under `inventory.decommission` are drained, uninstalled and purged; servers leave Raft while they still run, then they are uninstalled (see [Adding and removing nodes](adding-and-removing-nodes.md)).
- **Autopilot:** the keys of the `autopilot` section that differ from the autopilot configuration of the region are written into it (see [Server roles](server-roles.md)).
- **Link CA:** with `security.region_links`, the link root is created once in `ca_dir`, and the region gets its link intermediate, or a new one when less than a third of the lifetime of its own is left or a request is pending (`norca mtls link-ca request`); the root key is read and checked on every run. The steps of a rotation of the link root that are due are done too: the next root is prepared and trusted, the region switches to it after the activation delay, and the previous root leaves a day later (see [Region links](multi-region.md#region-links) and [Rotating the link root](multi-region.md#rotating-the-link-root)).
- The **ACL policies** of `security.acl.policies`, optionally bound to jobs, and the **node pools** of `node_pools` (description and meta).
- **Namespaces:** `norca-system`, the namespace of the operator modules, and those of `namespaces`; a missing one is created, and none is deleted (see [Namespaces](secrets-and-policies.md#namespaces)).
- The **secrets and Variables** of `secrets.bootstrap` (see [Bootstrap secrets and ACL policies](secrets-and-policies.md)), and with `node_scaling.enabled` the Variables of the node scaling operator.
- **Rigger:** the deployer packs the stack of the `rigger` section and sends the package to the servers through the CLI of the first server, once they answer; the servers evaluate and apply it (see [Rigger stacks](rigger.md)). With `apply --adopt` it, and the workbook of the plan, take over for that apply what another owner or no release has.
- **GitOps:** the stack of each enabled binding is fetched into memory and planned by the servers; one that is not in sync is applied, or with `plan-only` its plan is shown (see [GitOps](gitops.md)).

These calls use the `norca` CLI on the first server (`norca operator api`), so the API does not have to be reachable from the operator machine.

## What triggers a restart

| Change | Restart |
| --- | --- |
| Norca binary (new `release.version` or a different local file) | Yes |
| A certificate re-issued (new SANs, SPIFFE ID change, CA change, expiry within 30 days) | Yes |
| `norca.hcl` content (any setting that ends up in the agent config) | Yes |
| systemd unit or Windows service definition | Yes |
| Host packages, scripts, CNI plugins, firewall, sysctl | No |
| The Rigger stack, its values and `vars` | No (Rigger upgrades the releases that changed) |
| `apply --force-restart` | Every agent, rolling |
| A change of an earlier `apply` whose restart did not happen (the restart marker is on the node) | Yes |

A node whose agent is not running is always started. A node is recorded in the list of installed nodes as `installing` before the first file of Norca is written to it, and as `installed` after its restart (or check) found it healthy (see [Adding and removing nodes](adding-and-removing-nodes.md#the-list-of-installed-nodes)).

## Local state

`apply` keeps its state next to the plan file:

| Path | Content |
| --- | --- |
| `certs/norca-ca.pem`, `certs/norca-ca-key.pem` | Cluster CA (generated on the first run) |
| `certs/client-pool.pem` | Reusable client certificate (`pki.generate_worker_pool_cert`) |
| `certs/cli.pem` | Operator certificate (`security.verify_https_client`) |
| `.norca-deployer/gossip.key` | Gossip key (`AUTO_GENERATE`) |
| `.norca-deployer/management-token-<region>` | ACL management token of the region (`management-token-<region>.pending`: the secret chosen for the bootstrap, until the token is stored) |
| `.norca-deployer/nodes-<region>.json` | Installed nodes with role, node definition, release and state (encrypted when a master key exists) |
| `.norca-deployer/known_hosts` | Host keys trusted on first use |
| `.norca-deployer/rigger-stack/` | The stack of `rigger.stack` (the `stack.hcl` written in the plan) and its lock file |
| `.norca-deployer/generated/`, `nkeys/` | Generated values and NATS NKey seeds (encrypted when a master key exists) |
| `.norca-deployer/secrets/`, `acl-policies/`, `namespaces/` | Digests of the written secrets and policies and of the namespace entries |
| `.norca-deployer/cache/` | Downloaded Norca and CNI artifacts, and the programs of `programs` |

On the nodes the deployer uses `/var/lib/norca-deployer/` (script markers, the restart marker, the record of the programs, copied `.deb` files and temporary CLI files).

**Lost state.** Without `certs/` an `apply` makes a new CA (and, with `AUTO_GENERATE`, a new gossip key). Agents restarted with them are not trusted by the rest of the cluster ("x509: certificate signed by unknown authority", "No cluster leader"). So, after connecting to the nodes and before it changes anything, `apply` compares the `ca.pem` in the TLS directory of each node with its own CA. A node set up with another CA stops the run: the error names the nodes and the SHA-256 fingerprints of both CAs, nothing is changed on a node, and the new CA and gossip key are not kept. Then:

- restore `certs/` and `.norca-deployer/` from a backup of the directory that set up the cluster, or
- set `security.pki.ca_cert_path` and `ca_key_path` to the CA of the cluster (and `security.gossip_encryption_key` to its gossip key), or
- decommission the nodes, or remove Norca from them, to set up a new cluster.

The same check stops an `apply` whose `ca_cert_path` names another CA than the cluster has: the deployer does not rotate the CA of a running cluster.

**State of an earlier cluster.** The digests in `.norca-deployer/` (`acl-policies/`, `secrets/`, `node-pools/`, `namespaces/`, `nodescaler/`) record what was written to the cluster. They are set aside as `<directory>.before-<time>`, and everything is written again, when an `apply` starts the servers from none running (the nodes may have been set up anew, for example after Norca was removed from them) and right before an ACL bootstrap. They are set aside before the servers start, so an `apply` that stops before the post-cluster phase leaves none of them to the next one. A cluster that was only stopped gets the same writes again, which change nothing.

The stored management token is never set aside or replaced. Every `apply` asks the cluster whether it accepts the token. Only the answer that the token is not found counts as a refusal; a cluster that cannot answer yet (no leader, an agent that does not answer) is asked again for up to `upgrade.health_timeout` seconds, and then the `apply` stops. A cluster that refuses the token is bootstrapped with it as the bootstrap secret (with `auto_bootstrap: true`; without it the `apply` stops):

- a cluster whose ACLs were never bootstrapped (a new cluster, also when the `apply` that started it stopped before the post-cluster phase) takes the stored token as its management token, so the token stays the same;
- a cluster whose ACLs were bootstrapped with another token refuses the bootstrap, and the `apply` stops: put the cluster's management token into the file.

## Failure handling

- An error on a node is reported with the node address. Servers: the run stops before restarts. Clients: the other clients of the batch finish, then the rollout stops.
- Fix the cause and run `apply` again. What was already done is skipped; a node whose files the failed run changed but whose agent it did not restart is restarted (the restart marker).

## Interrupting an apply

- **Ctrl-C (or SIGTERM) once:** the step in progress is finished and the apply stops. A server or client that is being restarted is restarted and checked healthy; the next server, the next batch of clients and the post-cluster phase are not started; in the post-cluster phase the step in progress (the ACL bootstrap, the secrets, the Rigger stack, ...) is finished and no other is started. Nodes that were not started yet are skipped. The exit code is `130`. Run `apply` again to continue: what was done is skipped, and the nodes that were changed but not restarted are restarted.
- **Ctrl-C a second time:** what is in progress is cut at once. The SSH sessions and local commands are closed, downloads and the wait for a node to become healthy end. A command that had already started on a node may run to its end there.
