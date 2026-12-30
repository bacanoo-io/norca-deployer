# How `apply` Works

`apply` brings every node to the state the plan describes. **It is idempotent: running it again on an unchanged plan changes nothing and restarts nothing.** Before you run it, [`norca-deployer plan`](#see-the-changes-first-with-plan) shows what it will change.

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
- Checks each login with an [SSH agent or a certificate](configuration.md#ssh-agent-and-certificates). If the agent does not answer or a certificate ended, for example, the run stops **before it connects a machine**.
- Connects to every node and finds out what it is: the family of its operating system, its package manager, its init system and how commands get root (`sudo` or `doas`). Each node prints a `Host:` line. Then the plan is checked against the nodes: the block of `host_packages` of each node's package manager, the package of `release.source: host-package`, the interpreter of the scripts. A node that cannot be reached or driven, or a plan that does not fit a node, stops the run **before anything changes** (a client that cannot be reached is reported and skipped, as before).
- Reads the address of each node in the cluster, if the plan names a network card or a range for it. The run stops here if the card of `cluster_interface` is not there or has no IPv4 address, if a machine has not exactly one card with an address in `cluster_network`, and if two nodes have the same address (see [The address of a node](networking-and-tuning.md#the-address-of-a-node)).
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

- **New cluster** (no server agent running yet): all servers start at once. A single server cannot elect a leader before `bootstrap_expect` servers have joined. If an earlier `apply` installed servers of the plan, the cluster is not new but stopped, and `apply` stops before its first change (see [A cluster whose servers all stopped](#a-cluster-whose-servers-all-stopped)). If the servers of a first installation run and never had a leader, for example because the plan had wrong addresses, `apply` stops their agents and starts all of them at once again.
- **Existing cluster:** a server whose agent is not running (a server added to the plan) is started first and joins the running ones. Then only changed servers restart, **one at a time**. After each restart the deployer waits until:
  - `/v1/agent/health?type=server` is OK,
  - a leader is elected (`/v1/status/leader`),
  - all servers of the plan are Raft peers (`/v1/status/peers`).

  Before a server is restarted, every other server of the plan must answer its health check and see a leader (the Raft peer count cannot show a stopped server: it stays in the configuration). A server that is not healthy within `upgrade.health_timeout` seconds, the restarted one or another one, stops the rollout and the remaining servers are left untouched, so a restart never takes away the quorum that a stopped server left. (A cluster of one or two servers has no failure tolerance: its restart is an outage either way.)
- **A server with another address on its network card** (see [The address of a node](networking-and-tuning.md#the-address-of-a-node)) restarts before the others, wherever it stands in the plan. The others do not reach it until then. After the restart it is a Raft peer without a vote, until autopilot gives it the vote again. That takes about 10 to 25 seconds. `apply` waits for the vote before it stops the next server, because the cluster can lose fewer servers until then. If the vote does not come within `upgrade.health_timeout` seconds, the run stops, and the next `apply` begins with this server again. `apply` reads the votes with the stored management token. Without a token that the servers accept, it warns and waits 25 seconds. For a server with the role `standby` or `observer`, and in a cluster with fewer than three voters, there is no wait.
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
| The address on the network card of a node, if the plan names the card ([The address of a node](networking-and-tuning.md#the-address-of-a-node)) | Yes |
| systemd unit or Windows service definition | Yes |
| The files of the admission webhooks, or the key that signs the backups | Yes (servers) |
| Host packages, scripts, CNI plugins, firewall, sysctl | No |
| The Rigger stack, its values and `vars` | No (Rigger upgrades the releases that changed) |
| `apply --force-restart` | Every agent, rolling. With `--limit` only those of the selected nodes |
| A change of an earlier `apply` whose restart did not happen (the restart marker is on the node) | Yes |

A node whose agent is not running is always started. A node is recorded in the list of installed nodes as `installing` before the first file of Norca is written to it, and as `installed` after its restart (or check) found it healthy (see [Adding and removing nodes](adding-and-removing-nodes.md#the-list-of-installed-nodes)).

## See the changes first with plan

`norca-deployer plan` connects to the nodes as `apply` does. It compares the nodes and the cluster with the plan file and shows what the next `apply` will change. It changes nothing on a node and nothing in the cluster. Run it before an `apply`, or at any time to find out what somebody changed on a node by hand.

```sh
norca-deployer plan -c cluster-deploy.yaml
```

### Read the output

The output starts with the content of the plan file and the [list of installed nodes](adding-and-removing-nodes.md#the-list-of-installed-nodes). Then it shows what `plan` found. In this example the plan file has a new value for `norca-worker-01` and another description for a node pool, and the Rigger stack has a newer module. Somebody changed a kernel setting on `norca-worker-02` by hand, the certificate of `norca-worker-03` ends soon, and `norca-worker-04` does not answer.

```text
Nodes (5):
  norca-server-01   no change
  norca-worker-01   1 change, the agent restarts
    ~ /etc/norca.d/norca.hcl
        -    gc_disk_usage_threshold = 80
        +    gc_disk_usage_threshold = 70
  norca-worker-02   1 change
    ~ /etc/sysctl.d/99-norca-production.conf
        -  vm.swappiness = 60
        +  vm.swappiness = 1
  norca-worker-03   1 change, the agent restarts
    ~ /etc/norca.d/tls/client.pem   issued again (ends in 21 days)
  norca-worker-04   not reached: connection error: failed to dial SSH target (10.8.0.23:22): dial tcp 10.8.0.23:22: i/o timeout
  At every apply, without a comparison: kernel modules, sysctl

Cluster:
  ~ node pool gpu           changed since the last apply
  ~ Rigger stack platform   1 release to upgrade
  * GitOps binding shop     not compared: it runs at every apply

Plan: 3 nodes to change, 1 not reached. The agents of 2 nodes restart. 2 changes in the cluster.
```

A sign stands before each change:

| Sign | Meaning |
| --- | --- |
| `+` | Something new |
| `~` | Something that changes |
| `-` | Something that goes away |
| `*` | A command that runs, or something that each `apply` does again without a comparison |
| `?` | Something that `plan` could not compare. The line gives the reason |
| `!` | A place where an `apply` stops. The line gives the reason |

In the lines of a file, `-` is the line that the node has now, and `+` is the line that an `apply` writes. A file shows at most 40 such lines, and `--full` shows all of them.

If the address of a node is on a network card, the part `Addresses in the cluster` before the nodes shows what `plan` read there. A node that has another address than before has both in its line:

```text
Addresses in the cluster:
  norca-server-01   10.8.0.13 (wg0), and 10.8.0.10 before: the server lists of all nodes change
  norca-worker-01   10.8.0.21 (wg0)
```

If more than 20 nodes have such a line, the rest is left out, but never one whose address changed. `--full` shows all.

The line of a node says whether its agent restarts. If the agent does not run now, the line says that it starts. A restart can also come without another change, and the line then gives the reason, for example `an earlier apply left a restart open` (see [What triggers a restart](#what-triggers-a-restart)). If more than 20 nodes have no change, one line gives their number, and `-o json` names each of them.

The part `Cluster` has what the [last stage](#5-post-cluster-tasks-through-the-first-server) of an `apply` will change. For the Rigger stack it gives the plan that the servers make, and they store nothing for it. A node that a [decommission](adding-and-removing-nodes.md) removes has the sign `-` there (see [Nodes that leave](#nodes-that-leave)). The client certificates beside the plan file (`certs/client-pool.pem` and `certs/cli.pem`) are in this part too.

What each `apply` does again on the nodes, such as loading the kernel modules, is in one line below the nodes and does not count as a change. In the cluster these are the GitOps bindings, the workbook and the registries of `sync_registries`. To see what a binding or a workbook changes, use `norca-deployer gitops run --mode plan-only` or `norca-deployer workbook plan`.

`plan` never shows a secret. It says that the content of a file differs, or it names the setting, as in `differs too, but is not shown: client.meta.db_password`. For the same reason the first part of the output has only the names of the `meta` keys and not their values.

If there is something to say, three more parts follow the cluster:

- `An apply stops:` lists the checks at which an `apply` stops, for example because a server does not answer, because a node was set up with [another CA](#local-state), or because an installed node is missing from the plan.
- `New host keys, which an apply records:` lists the SSH host keys that this machine sees for the first time, with their fingerprints. `plan` does not record them.
- `Made by the first apply:` names what does not exist yet, for example the CA of the cluster.

Warnings go to stderr as `[WARN] ...`. A warning that several nodes have is one line, which ends with the number of the nodes and the first names.

### Nodes that leave

`plan` also connects to the nodes under `inventory.decommission`, as the `apply` will do. One line of the part `Cluster` says for each of them what the `apply` does:

```text
Cluster:
  - node norca-worker-05   the apply decommissions it and removes Norca from the machine (files and directories: 9); its data, logs and applications stay, and so do its firewall rules
```

With `--full` the files and directories follow below the line, and `-o json` always has them. With `purge_data: true` the line says that the data, the logs and the applications go too. The firewall rules always stay (see [Uninstall](adding-and-removing-nodes.md#removing-a-node)).

If `plan` cannot reach such a node, the line has the sign `!` and the exit code is `3`. An `apply` stops at this node too: the nodes of the plan are done by then, and so are the decommissions before it. It changes nothing for this node, and it does not get to the rest of the cluster. Clients leave before servers. If the machine is gone for good, set `unreachable: true` on its entry. `plan` then does not connect to it, and the `apply` only takes it out of the cluster.

With ACLs, a decommission also needs the management token of the cluster in the file `security.acl.management_token_output`. If the file is not there and `auto_bootstrap` is off, the `apply` stops at the first of these nodes, so its line has the sign `!`. With `auto_bootstrap` the line has the sign `?`, because the `apply` makes a token only if nobody bootstrapped the ACLs before.

### What plan needs and where it writes

`plan` needs the same access as `apply`: the SSH keys, the directories `certs/` and `.norca-deployer/` beside the plan file, and the master key of the encrypted values.

For the cluster, it sends requests through the `norca` program on the first server. The requests use the ACL token in the file that `--token-file` names, else the token in the environment variable `NORCA_TOKEN`, else the management token that `apply` stored. The file can be encrypted with the master key. A token that is not a management token needs these rights:

- `operator:read` for the autopilot configuration and the link CA,
- the right to read the namespaces of the plan,
- the right to list the secrets and Variables of `secrets.bootstrap`,
- for the Rigger stack, the rights of a [binding that only plans](gitops.md#only-the-stacks-that-changed).

With `--limit` it needs only `agent:read`, for the release of the servers.

If the token does not have one of them, the line of that part has the sign `?` and names the missing right. The other parts are still compared. The servers can also refuse a job of the Rigger stack because of a right that your token lacks. An `apply` does not ask with your token, so this line has the sign `?` too, and not `!`.

If the `apply` changes nothing before the Rigger stack, an error of the servers for the stack has the sign `!`. If it does, that change can repair the error, for example a script or a new node pool. The sign is `?` then.

`plan` writes in three places. It keeps the files that it downloads in the cache `.norca-deployer/cache/`, so the first `plan` can make this directory. It removes parts of downloads there that are older than a day. Each run of `plan`, of `status` and of the [check of the nodes](gitops.md#check-the-nodes) also has a directory `norca-deployer-read-*` in the temporary directory of the machine that it runs on, and removes it at its end. If a run was killed, its directory stays there, and a later run of the same user removes it when it is older than a day. For the moment of a request, private files with the token are on the first server. If the connection breaks at that moment, such a file can stay there. The next request through the same server removes the private files, and copies of the deployer in its `/tmp`, that are older than an hour. On a node with `dnf`, the programs `dnf` and `rpm` can also write to their own logs and caches, although `plan` only asks them for versions.

`plan` reads 20 nodes at a time. It waits 15 seconds for a connection, 15 seconds for the login and 3 minutes for each answer of a node. An answer with more than 64 MiB is not read, and what needs it has the reason `the answer is too large`. For the Rigger stack it waits 3 minutes for the sources, and 30 seconds for another operation of the stack that runs. The whole run has no time limit, so set one in a job that nobody watches.

### What plan cannot see

`plan` looks at the nodes before the `apply`, so it cannot know everything that happens during one.

A step can depend on an earlier change. For example, an `apply` adds a package repository first, and only then the version of a package in it is known. The line of such a step says so, with `version known after ...` or `depends on: ...`. If another package replaces the one that the plan names, the version in the line can be wrong. `plan` says that a script will run, and not what the script does.

`plan` does not open the key of the CA. If the key is damaged and a certificate is due, only the `apply` finds out. If the key is not encrypted and there is a master key, an `apply` encrypts it, or it stops because the key does not belong to the CA. `plan` cannot tell which, so the line has the sign `?`.

In the cluster, `plan` does not find what somebody changed by hand in an ACL policy, a node pool, a secret with `overwrite` or a Variable of the node scaling operator. It compares these with the record of the last `apply` on this machine and not with the cluster, as `apply` does. If the first server runs Windows, `plan` compares nothing in the cluster.

Some states of a firewall stay hidden, although an `apply` repairs them:

- a ufw rule for any source that lost only its IPv4 or only its IPv6 half,
- rules of the running ufw that differ from its files,
- the zone `trusted` of the running firewalld, when it differs from the files of firewalld.

### Exit codes and use in CI

A `plan` that ran to its end exits with `0`, with or without changes. With `--detailed-exitcode` the exit code says what it found:

| Exit code | Meaning |
| --- | --- |
| `0` | Nothing to change |
| `1` | The command failed |
| `2` | There are changes, or something was not reached or not compared. A wrong command line has this code too, and prints an error |
| `3` | An `apply` will stop at one of its checks, for example because a server was not reached, at a node that leaves and was not reached, or at an object of the cluster |
| `130` | The command was interrupted, by Ctrl-C, by `SIGTERM` or because its terminal was closed. It prints what it compared until then |

The nodes are compared after all of them answered or failed to, so an early interrupt shows no change. A server that was reached and then gave an error counts as not compared and has the code `2`. An `apply` can stop there too.

A CI job can use the exit code and keep the result as a JSON document:

```sh
timeout 1800 norca-deployer plan -c cluster-deploy.yaml --detailed-exitcode -o json > plan.json
```

The same line in a nightly job finds nodes that no longer match the plan. The GitOps daemon can do this too and send a message (see [node_drift_interval](gitops.md#check-the-nodes)).

The document has these keys, beside those of the plan file:

| Key | Content |
| --- | --- |
| `nodes[]` | One entry for each node: `key`, `host`, `role`, `status`, `restart` and `starts` with the `reason`, `changes[]`, and an `error` for a node that was not reached or not compared |
| `nodes[].address`, `address_from`, `address_before` | Only for a node whose address is on a network card: the address, the card or the reason for another address, and the address that the node had before if that was another one. `plan --offline` has only `address_from`, for example `wg0, read at apply` or `10.8.0.0/16, read at apply` |
| `nodes[].changes[]` | `kind` (`create`, `update`, `delete`, `mode`, `run` or `unknown`), `what`, `detail` and `diff[]`. `every_time` marks what each `apply` does again, and `secret` marks a difference that is not shown. For a node that leaves, the first change is the node itself (`delete`, or `refused` if an `apply` stops there), and the others are what goes from its machine |
| `cluster_changes[]` | `kind`, `name` and `detail` of each object. The kind `refused` marks an object at which an `apply` stops |
| `refusals[]` | The reasons for which an `apply` stops |
| `limited_to[]` | The names of the selected nodes. The key is there only with `--limit`, and `nodes[]` then has only these nodes |
| `summary` | `result` and the numbers of the last line of the text. The result is `unchanged`, `changes`, `refused` or `incomplete` |
| `error` | Why the command failed or ended early |

In the example above, the summary is:

```json
{
  "result": "changes",
  "complete": true,
  "nodes_to_change": 3,
  "nodes_unchanged": 1,
  "nodes_not_reached": 1,
  "nodes_not_compared": 0,
  "nodes_to_remove": 0,
  "agents_to_restart": 2,
  "agents_to_start": 0,
  "cluster_to_change": 2,
  "cluster_not_compared": 0,
  "refusals": 0
}
```

### Without a connection to the nodes

`norca-deployer plan --offline` connects to nothing. It checks the plan file and shows its content, with the values of the `meta` keys, and the list of installed nodes. Use it in a CI job that cannot reach the nodes, for example for a pull request. On a machine without the directory `.norca-deployer/` of the cluster, each node is `new` in that list. The flags `--full`, `--detailed-exitcode`, `--token-file` and `--limit` do not go with `--offline`.

## Change only some nodes

`apply` visits each node of the plan. With `--limit` it changes only the nodes that you select, for example to repair one machine, to add one client quickly, or to try a new release on a few clients. The commands `plan` and `status` have the same flag.

```sh
norca-deployer plan  -c cluster-deploy.yaml --limit norca-worker-02
norca-deployer apply -c cluster-deploy.yaml --limit norca-worker-02
```

A value of `--limit` is one of these:

- the `hostname` or the `host` of a node, in upper or lower case,
- a list such as `role=client,datacenter=dc2`, which selects the nodes that fit all of it.

| Key | Selects |
| --- | --- |
| `role` | `master` for the nodes under `inventory.masters`, `client` for those under `inventory.clients` |
| `datacenter` | The nodes of this datacenter |
| `node_pool` | The nodes with a client in this node pool, also a server that runs a client. A client without a pool in the plan is in `default` |

You can repeat the flag, and the nodes of all values count. The first line of the output names the selected nodes. A value that fits no node is an error, and the command then connects to nothing. There are no patterns such as `norca-worker-*`, because a mistyped pattern would leave machines out without a word. A node under `inventory.decommission` cannot be selected.

### What a limited apply does

The whole plan file is loaded and checked. Then the selected nodes are prepared and restarted by the same rules as always: servers one at a time while the others are healthy, and clients in batches. `--force-restart` restarts the selected nodes only.

`apply` also connects to the servers that you did not select, but it only reads them. For these servers it has the limits of `plan`: 3 minutes and 64 MiB for each answer. See [When a server does not answer](#when-a-server-does-not-answer) for what happens if one of them is down. The run does not connect to a client that you did not select, except to read an address that a firewall rule or the libvirt migration of a selected node needs and that the list of installed nodes does not have yet. If it cannot read this address, for example because the login to the client does not work, it warns and goes on.

The last stage does not run. So a limited `apply` changes nothing in the cluster: no ACLs, namespaces, secrets, Rigger stack or GitOps bindings. It also decommissions no node. The flag `--adopt` is about that stage and does not go with `--limit`.

At its end the run names what is left:

```text
==> [5/5] The last stage is left out with --limit (ACL, decommission, secrets, Rigger stack & GitOps).
    Left out: norca-server-01, norca-server-02, norca-server-03, norca-worker-01, norca-worker-03
    Run `norca-deployer plan` to see what is left, and apply without --limit to do it.

[SUCCESS] The selected nodes are deployed: norca-worker-02
```

If the run added a node or gave it a new address, the others do not know that yet. They keep the old firewall rules, and for a server also the old server list and the old line in `/etc/hosts`. The run names these nodes at its end. If an earlier `apply` stopped before all nodes had the new address of a node, the next limited `apply` of that node says that others can still have the old one. New machines of the [node scaling operator](node-scaling-machines.md) start with the old release until the next `apply` without `--limit`.

If a node is no VM host in the plan any more, the removal of its migration setup can wait for the end of a migration (see [libvirt](libvirt.md)). A limited `apply` does not know whether this removal of a client that you did not select is done. So the selected nodes keep their firewall rules for it, and the run says so at its end.

### When a limited apply stops

A limited `apply` never starts a cluster. It stops before it changes anything in these cases:

- No server of the plan runs.
- The run would start a voter, and no other voter of the plan runs. A standby or an observer that runs does not count, because it does not vote (see [Server roles](server-roles.md)).
- A server of the plan is not installed yet. The exception is a server that you select while another one runs. It joins the running servers.
- A selected client would get a newer release than one of the servers runs.

Servers are upgraded before clients, and Norca does not enforce this order. So try a new release in two steps:

```sh
norca-deployer apply -c cluster-deploy.yaml --limit role=master
norca-deployer apply -c cluster-deploy.yaml --limit norca-worker-02
```

With `release.source: local-path` or `host-package` there is no version to compare. The run then stops too, and it goes on with the flag `--yes`. Use the flag when you know that the servers have this release already. The same is true when a server does not say its version, or when the stored management token is missing in a cluster with ACLs.

A server whose agent does not run cannot be asked for its release. If the list of installed nodes has an older one for it, the run warns and goes on. Upgrade this server before it starts again.

You can upgrade one server alone. The run then warns that the servers have different releases, so upgrade the others soon.

### When a server does not answer

If you select only clients, a server that does not answer does not stop the run. So you can repair a client while one of three servers is down. This needs a cluster that works: more than half of the servers in the plan must answer, and one of them must know a leader. The same rule holds for a server that stops answering while the run makes its checks.

The run prints a warning with the name of the server, and names it again at the end. Nobody knows the release of this server, so the run needs the flag `--yes`. If another server is known to be older than the release of the plan, the run stops also with `--yes`.

If a server does not answer, the run stops in these cases:

- You select a server. A server that also runs a client counts as a server.
- Half or more of the servers in the plan do not answer. In a plan with one or two servers, one is enough.
- No server that answers knows a leader.
- The address of the server is on a network card, and no `apply` recorded it yet. Set `cluster_address` then.

A server that answers with an error always stops the run, for example if its host key changed or if it refuses the login. Another machine can have its address then. A login that fails on your machine also stops the run, for example when a [certificate](configuration.md#ssh-agent-and-certificates) ended or nobody touched a token. Then nobody knows whether the server answers.

### plan and status with --limit

`plan --limit` shows what an `apply` with the same `--limit` will change, and it stops at the same checks. It compares only the selected nodes. The part `Cluster` says that it is left out, and has only the certificates and keys beside the plan file, which each `apply` looks after. With `--detailed-exitcode` the exit code is about the selected nodes. `plan` has no flag `--yes`, so for a release without a version to compare, or with a server that does not answer, it shows the check that `--yes` passes.

To compare the versions, `plan --limit` and `apply --limit` ask the servers that are not selected. For the moment of the request, a private file with the token is on each of them. `apply` uses the stored management token, and `plan` uses the token that you give it, as described in [What plan needs and where it writes](#what-plan-needs-and-where-it-writes). If no management token is stored, or its file is empty, `plan` shows that the `apply` will need `--yes`, also when you give `plan` a token. It shows the same if the cluster refuses the stored token. To find that out, `plan` asks one server with the stored token.

`status --limit` is described in [Status of a cluster](status.md#only-some-nodes).

## A cluster whose servers all stopped

If the list of installed nodes names servers of the plan and none of them runs, `apply` cannot know what happened. The machines can be switched off for maintenance, or somebody set them up anew. In the second case a start would make a new, empty cluster. So `apply` stops before its first change. `plan` shows this under `An apply stops:`.

If the cluster was only stopped, start it:

```sh
norca-deployer apply -c cluster-deploy.yaml --start-stopped-cluster
```

All servers start at once, and `apply` keeps its records of what it wrote to the cluster. A cluster with one server needs the flag too, when its agent does not run. The flag has no effect while a voter runs, and it does not go with `--limit`.

If the machines were set up anew and the state of the cluster is lost, move the file `.norca-deployer/nodes-<region>.json` away and run `apply` again. It then sets up a new cluster.

`apply` also stops if a standby or an observer runs and no voter does. The roles in the plan count here. If the plan makes an observer of a voter that runs, that server still votes until it starts again with the new role. To replace a voter, add the new one to the plan first, and change the role of the old one in a later `apply`.

A voter with an empty disk makes a new cluster beside the server that still has the state. Use the flag only if the voters still have their state on their disks. If they lost it, do not move the list away: the server that runs has the last copy of the state.

`apply` looks at the disks too. If a standby or an observer that runs already belongs to a cluster, `apply` starts no voter without the directory `server/raft` in its `data_dir`. This is also true with the flag, and if no list names the servers. `plan` shows it. The message names the servers, and what you do depends on where the state is:

- If another voter still has its state, start its agent by hand and run `apply` again. The other servers join it.
- If only a backup has the state of a voter, put the directory back and run `apply` again.
- If you give the cluster up, stop Norca on the servers that run and remove their data directories. If the list of installed nodes names the servers, move it away. Then run `apply` again, which sets up a new cluster.

If a first installation stopped, the next `apply` goes on with it. Its standbys and observers do not belong to a cluster before the voters have made one.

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

**State of an earlier cluster.** The digests in `.norca-deployer/` (`acl-policies/`, `secrets/`, `node-pools/`, `namespaces/`, `nodescaler/`) record what was written to the cluster. They are set aside as `<directory>.before-<time>`, and everything is written again, when an `apply` starts the servers from none running (the nodes may have been set up anew, for example after Norca was removed from them) and right before an ACL bootstrap. They are set aside before the servers start, so an `apply` that stops before the post-cluster phase leaves none of them to the next one. With `--start-stopped-cluster` they stay, because the cluster is the same one (see [A cluster whose servers all stopped](#a-cluster-whose-servers-all-stopped)).

The stored management token is never set aside or replaced. Every `apply` asks the cluster whether it accepts the token. Only the answer that the token is not found counts as a refusal; a cluster that cannot answer yet (no leader, an agent that does not answer) is asked again for up to `upgrade.health_timeout` seconds, and then the `apply` stops. A cluster that refuses the token is bootstrapped with it as the bootstrap secret (with `auto_bootstrap: true`; without it the `apply` stops):

- a cluster whose ACLs were never bootstrapped (a new cluster, also when the `apply` that started it stopped before the post-cluster phase) takes the stored token as its management token, so the token stays the same;
- a cluster whose ACLs were bootstrapped with another token refuses the bootstrap, and the `apply` stops: put the cluster's management token into the file.

## Failure handling

- An error on a node is reported with the node address. Servers: the run stops before restarts. Clients: the other clients of the batch finish, then the rollout stops.
- Fix the cause and run `apply` again. What was already done is skipped; a node whose files the failed run changed but whose agent it did not restart is restarted (the restart marker).

## Interrupting an apply

- **Ctrl-C (or SIGTERM) once:** the step in progress is finished and the apply stops. A server or client that is being restarted is restarted and checked healthy; the next server, the next batch of clients and the post-cluster phase are not started; in the post-cluster phase the step in progress (the ACL bootstrap, the secrets, the Rigger stack, ...) is finished and no other is started. Nodes that were not started yet are skipped. The exit code is `130`. Run `apply` again to continue: what was done is skipped, and the nodes that were changed but not restarted are restarted.
- **Ctrl-C a second time:** what is in progress is cut at once. The SSH sessions and local commands are closed, downloads and the wait for a node to become healthy end. A command that had already started on a node may run to its end there.
