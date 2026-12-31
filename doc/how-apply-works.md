# How `apply` Works

This page explains what `apply` does to a cluster, stage by stage, and how `plan` shows the changes before you run it.

`apply` brings every node to the state that the plan describes. It is idempotent: if you run it again on an unchanged plan, it changes nothing and restarts nothing. The exceptions are the scripts with `always: true`, which run each time, and the GitOps bindings, which apply what changed in their repositories. Before you run it, [`norca-deployer plan`](#see-the-changes-first-with-plan) shows what it will change.

## Stages

An `apply` has five stages, which its output names:

```text
==> [1/5] Preparing Security, PKI and artifacts...
==> [2/5] Provisioning Master (Server) nodes (3 nodes)...
==> [3/5] Rolling restart of Master nodes...
==> [4/5] Provisioning Client (Worker) nodes (3 nodes)...
==> [5/5] Post-Cluster phase (ACL, decommission, secrets, Rigger stack & GitOps)...
```

### 1. Preparation (operator machine)

On the machine of the operator, the deployer does the following:

- It loads the list of installed nodes and compares it with the plan. The run stops before anything changes if a node was installed but is neither in the inventory nor under `decommission`, or if a node changed its role (see [Adding and removing nodes](adding-and-removing-nodes.md)).
- It loads the CA, or creates it (see [Security](security.md)).
- It checks each login with an [SSH agent or a certificate](configuration.md#ssh-agent-and-certificates). If, for example, the agent does not answer or a certificate ended, the run stops before the deployer connects to a machine.
- It connects to every node and finds out what the node is: the family of its operating system, its package manager, its init system, and how commands get root (`sudo` or `doas`). For each node it prints a `Host:` line. If a server cannot be reached, or if the deployer cannot work with it, the run stops before anything changes. If it is a client, the deployer reports it and goes on without it, and the run ends with an error.
- If the plan names a network card or a range for the address of a node in the cluster, it reads the address from the machine. The run stops here if the card of `cluster_interface` is not there or has no IPv4 address, or if the machine does not have exactly one address in the range of `cluster_network`. It also stops here if two nodes have the same address (see [The address of a node](networking-and-tuning.md#the-address-of-a-node)).
- It checks the plan against the nodes: the block of `host_packages` for the package manager of each node, the package of `release.source: host-package`, and the interpreter of the scripts. If the plan does not fit a node, the run stops before anything changes.
- It reads the disks of the nodes for the [`storage` block](storage.md). If a disk is not empty, or if nobody can say so, the run stops before anything changes. If a command for this is missing on a node, the deployer first installs its package there.
- It looks at the directories of the [VM pools](libvirt.md#the-directory-of-a-pool). If the file system of a pool is not mounted, or if a pool leaves the plan while VMs have disks in it, the run stops before anything changes.
- It compares the CA of the nodes with its own (see "Lost state" under [Local state](#local-state)).
- It looks whether the servers of an installed cluster all stopped. If so, the run stops here (see [A cluster whose servers all stopped](#a-cluster-whose-servers-all-stopped)).
- It asks the stores of the backups from each server, with a request that only reads (see [The check of a destination](configuration.md#the-check-of-a-destination)). If a store of a new destination is not reached or refuses the login, the run stops before anything changes.
- It gets the artifacts for the platforms of the nodes, that is, for their operating system, architecture and C library. It downloads the Norca binary and the CNI archive once, compares them with their SHA-256 and keeps them in `.norca-deployer/cache/`. It does the same with the files of [`programs`](host-packages-and-scripts.md#programs). If `release.version` is wrong, if a checksum does not match or if a file that is not in the cache cannot be downloaded, the run stops before anything changes on a node.
- It loads the gossip key, or generates it.

### 2. Server preparation (in parallel, no restarts)

The deployer prepares all servers in parallel. On every server, it does these steps in this order:

1. On Linux, it makes and mounts the file systems of the [`storage` block](storage.md#what-apply-does).
2. On Linux, it writes the names of the `hosts` section into `/etc/hosts` (see [Names in /etc/hosts](networking-and-tuning.md#names-in-etchosts)).
3. It runs the `pre_install` scripts.
4. It sets up the repositories and the packages of the package manager of the node (`host_packages.apt`, `dnf` or `apk`).
5. On OpenRC (Alpine), it reads the dependencies of the services again and mounts the cgroups, so that a `post_packages` script can start a service of the packages (see [Host packages and scripts](host-packages-and-scripts.md)).
6. On a VM host, it sets up libvirt (see [libvirt on the hosts](libvirt.md#what-apply-does)).
7. It copies the programs (`programs`), but only those whose SHA-256 differs, and it removes the programs that the node no longer gets.
8. It runs the `post_packages` scripts.
9. It applies the kernel tuning (sysctl and modules, with `tuning.apply_sysctl`) or the Windows tuning (with `tuning.windows_long_paths`).
10. On Linux, it sets up the DNS of the node for the Consul domain (`consul.dns_forwarding`).
11. It makes the directories for the binary, the configuration, the data, the logs and the TLS files. On a node that runs a client, it also makes those for CNI and for the app volumes. Then it makes the directories of `custom_host_volumes` and, on a VM host, those of the [VM pools](libvirt.md#the-directory-of-a-pool).
12. It copies the Norca binary, but only if its SHA-256 differs.
13. It installs the CNI plugins on a Linux node that runs a client.
14. It writes the TLS certificates. It keeps a certificate that is still valid for the node.
15. On a server, it writes the files of the admission webhooks, the key that signs the backups, and the logins and the CAs of the backup stores. On a node that runs a client, it writes the credentials of the docker driver.
16. It writes `norca.hcl`.
17. On Linux, it sets the firewall rules (`tuning.apply_firewall_rules`).
18. It installs the service unit for systemd or OpenRC, or the Windows service.
19. On RHEL with SELinux, it restores the labels of what was written.

If any server fails in this stage, the run stops before any agent is restarted.

A second `apply` changes nothing, because nearly every item of the list is a step with a check. These have no check and run at each `apply`: the loading of the kernel modules and the sysctl settings, the rights of the directories on Windows, the SELinux labels, and the scripts with `always: true`. The deployer writes the files of a step only when their content differs, and it runs the change of a step only when the check finds something to do.

The commands run in `sh` on the node (dash on Debian and Ubuntu). Each command starts with a comment that names its step (`# apply: apt packages`). The install script of a scaled machine is made of the same steps (see [Node scaling machines](node-scaling-machines.md)).

#### The restart marker

The deployer records for each node whether something changed that needs a restart (see [What triggers a restart](#what-triggers-a-restart)). Before the first step that can cause this, it writes a restart marker on the node (`/var/lib/norca-deployer/restart-pending`, on Windows `C:\ProgramData\norca-deployer\restart-pending`). It removes the marker after the agent was restarted and is healthy, or at once if nothing changed.

If a node still has the marker at the next `apply`, the deployer restarts its agent, although the files of the node are unchanged by then. A node has the marker if its restart failed, if another node failed first, or if the `apply` was interrupted.

### 3. Server restarts

In this stage, `apply` starts and restarts the agents of the servers. After that, the `post_install` scripts run on each server.

#### A new cluster

If no server agent runs yet, the cluster is new, and all servers start at once. One server alone cannot elect a leader before `bootstrap_expect` servers joined.

If no server agent runs but an earlier `apply` installed servers of the plan, the cluster is not new but stopped. `apply` then stops before its first change (see [A cluster whose servers all stopped](#a-cluster-whose-servers-all-stopped)).

If the servers of a first installation run but never had a leader, there is no cluster yet either. This happens, for example, when the plan had wrong addresses. After you corrected the plan, `apply` stops these agents and starts all of them at once again.

#### An existing cluster

In a cluster that runs, `apply` first starts each server whose agent does not run, such as a server that you added to the plan. This server joins the servers that run. Then `apply` restarts only the servers that changed, one at a time. After each restart it waits until:

- `/v1/agent/health?type=server` is OK,
- a leader is elected (`/v1/status/leader`),
- all servers of the plan are Raft peers (`/v1/status/peers`).

Before `apply` restarts a server, every other server of the plan must answer its health check and see a leader. The number of the Raft peers cannot show a stopped server, because such a server stays in the Raft configuration.

If the plan has three or more voters, `apply` also reads who has a vote before it stops a server. The voters that stay must be more than half of all voters. If they are not, `apply` waits for `upgrade.health_timeout` seconds, and for at least 60 seconds. If there are still too few, the run stops, and the remaining servers are not restarted. The error names the servers that have no vote. A server that no longer exists can still be in Raft. It counts among all voters, but not among those that stay. If it is gone for good, take it out of Raft with the command in the error (`norca operator raft remove-peer -peer-id=<ID>`).

If you make a voter of a standby or an observer, the server gets its vote only after its restart. So `apply` restarts it before the servers that already vote. If `--limit` leaves such a server out and its vote is needed, the run stops and names it. Select it too.

If a server is not healthy within `upgrade.health_timeout` seconds, the rollout stops, and `apply` does not restart the remaining servers. This holds for the server that was restarted and for each other one. So a restart never takes away the quorum that is left when a server is stopped. A cluster of one or two servers has no failure tolerance, so its restart is an outage either way.

#### A server with another address on its network card

If a server has another address on its network card, or in its range, than before (see [The address of a node](networking-and-tuning.md#the-address-of-a-node)), `apply` restarts it before the others, wherever it stands in the plan. The others do not reach it until then.

After the restart, the other servers must first give up the old address. Then the server is in Raft without a vote, and autopilot gives it the vote again. This takes two to three minutes. The cluster can lose fewer servers until then, so `apply` waits for the vote before it stops the next server. It waits up to five minutes until the server is healthy, and up to five minutes for the vote, also if `upgrade.health_timeout` is shorter. If the vote does not come, the run stops, and the next `apply` begins with this server again.

If something still answers for the server at its old address, the others do not give this address up. `apply` then keeps the agent stopped until they do, for two minutes at most (see [When a server still answers at its old address](networking-and-tuning.md#when-a-server-still-answers-at-its-old-address)). If the `apply` ends in this time, the agent stays stopped. The next `apply` starts it first.

`apply` does the same if the address of a server changes in the plan. Such a server restarts after those that the others do not reach, and before the rest.

`apply` reads the votes with the stored management token. If the servers do not accept a token, `apply` waits until the new address is in Raft, prints a warning, and waits 25 seconds more.

There is no wait for a server with the role `standby` or `observer`, and none in a cluster with only one voter.

### 4. Clients

The deployer prepares the clients in parallel, as it does the servers. Then it restarts them in batches of `upgrade.max_parallel_clients`. Each client reports one of these results:

```text
    [10.0.0.21] restarting...
    [OK] [10.0.0.21] healthy
    [10.0.0.22] unchanged, not restarted
```

Allocations keep running while the agent of a client restarts. The `post_install` scripts of a client run after the client is healthy.

If the restart or a `post_install` script of a client fails, or if the client does not become healthy, the other clients of its batch finish. After them, `apply` restarts no more clients. If a client was not reached or failed in its preparation, `apply` leaves it out and goes on with the others.

In both cases, `apply` without `--limit` still does the last stage, also the decommissions, the Rigger stack and the GitOps bindings. The run then ends with the errors of the clients and the exit code `1`.

### 5. Post-cluster tasks (through the first server)

The last stage does the tasks for the running cluster. For them, `apply` uses the `norca` CLI on the first server (`norca operator api`), so the API does not have to be reachable from the machine of the operator.

With ACLs, these tasks need the management token. There is none in two cases: `auto_bootstrap` is off and no token is stored, or the ACLs were bootstrapped before and the file of the token is gone. `apply` then skips each of these tasks that the plan has, with a `[WARN]` line, and still ends with success. Only a decommission stops the run. To have the tasks done, put the management token into the file `security.acl.management_token_output` and run `apply` again.

- If `security.acl.auto_bootstrap` is set, `apply` bootstraps the ACLs once and stores the token locally.
- It decommissions the nodes under `inventory.decommission`. A client is drained, uninstalled and purged. A server leaves Raft while it still runs, and then it is uninstalled (see [Adding and removing nodes](adding-and-removing-nodes.md)).
- It compares the keys of the `autopilot` section with the autopilot configuration of the region, and writes those that differ into this configuration (see [Server roles](server-roles.md)).
- With `security.region_links`, it looks after the link CA (see "The link CA" at the end of this part).
- It writes the ACL policies of `security.acl.policies`, which can be bound to jobs, and the node pools of `node_pools` (description and meta).
- It creates each namespace that is missing: `norca-system`, which is the namespace of the operator modules, and those of `namespaces`. If a namespace of `namespaces` exists already, it gets the description and the meta of the plan and keeps its other settings. `apply` deletes no namespace (see [Namespaces](secrets-and-policies.md#namespaces)).
- It writes the secrets and Variables of `secrets.bootstrap` (see [Bootstrap secrets and ACL policies](secrets-and-policies.md)). With `node_scaling.enabled`, it also writes the Variables of the node scaling operator.
- It packs the stack of the `rigger` section. Once the servers answer, it sends the package to them through the CLI of the first server. The servers evaluate and apply the stack (see [Rigger stacks](rigger.md)). After a [restore](restore.md#after-the-restore), `apply` leaves the stack out until you run it once with `--after-restore`. This is so in every directory with a plan of this region.
- It fetches the stack of each enabled GitOps binding into memory, and the servers plan the stack. If a stack is not in sync, it is applied. With `plan-only`, its plan is shown instead. `apply` leaves out a binding that is paused, that is outside its change window or whose version was rejected, and gives the reason (see [GitOps](gitops.md#on-apply)).
- It applies the workbook that the `workbook` block of the plan names (see [Platform workbook](workbook.md)). It leaves the workbook out while it is [paused](gitops.md#pause-the-workbook-of-the-plan).

With `apply --adopt`, the Rigger stack and the workbook of the plan take over what belongs to another owner or to no release. This holds only for that `apply`.

#### The link CA

This part is about a plan with `security.region_links`. With `ca: AUTO_GENERATE`, `apply` creates the link root once in `ca_dir`. With files of your own in `ca`, it uses these. It reads and checks the root key on every run.

`apply` also gives the region its link intermediate. The region gets a new one when less than a third of the lifetime of its own is left, or when a request is pending (`norca mtls link-ca request`).

With `ca: AUTO_GENERATE`, `apply` also does the steps of a rotation of the link root that are due. It prepares the next root and makes the region trust it. After the activation delay, it switches the region to this root. After 24 hours and `previous_root_grace` (default `1h`), the previous root leaves. See [Region links](multi-region.md#region-links) and [Rotating the link root](multi-region.md#rotating-the-link-root).

## What triggers a restart

| Change | Restart |
| --- | --- |
| Norca binary (new `release.version` or a different local file) | Yes |
| A certificate that is issued again, for example because of new SANs, another SPIFFE ID or a missing key, or because it ends within 30 days ([When a node certificate is issued again](security.md#when-a-node-certificate-is-issued-again)) | Yes |
| `norca.hcl` content (any setting that ends up in the agent config) | Yes |
| The address of a node on its network card, if the plan names the card or a range ([The address of a node](networking-and-tuning.md#the-address-of-a-node)) | Yes |
| A step of a [rotation of the cluster CA](ca-rotation.md) | Every agent, rolling, once in each step |
| systemd unit or Windows service definition | Yes |
| The files of the admission webhooks, the key that signs the backups, the logins and the CAs of the backup stores, or the files of `security.pki.distrusted_ca_files` | Yes (servers) |
| Host packages, scripts, CNI plugins, firewall, sysctl | No |
| The Rigger stack, its values and `vars` | No (Rigger upgrades the releases that changed) |
| `apply --force-restart` | Every agent, rolling. With `--limit` only those of the selected nodes |
| A change of an earlier `apply` whose restart did not happen (the restart marker is on the node) | Yes |

If the agent of a node does not run, `apply` always starts it.

`apply` records a node in the list of installed nodes as `installing` before it writes the first file of Norca to the node. It records the node as `installed` after the restart, or a check without a restart, found the node healthy (see [Adding and removing nodes](adding-and-removing-nodes.md#the-list-of-installed-nodes)).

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

If the deployer finds the address of a node by its network card or by a range, the part `Addresses in the cluster` before the nodes shows what `plan` read there. If a node has another address than before, its line has both addresses:

```text
Addresses in the cluster:
  norca-server-01   10.8.0.13 (wg0), and 10.8.0.10 before: the server lists of all nodes change
  norca-worker-01   10.8.0.21 (wg0)
```

If more than 20 nodes have such a line, the output leaves out the rest, but never a node whose address changed. `--full` shows all of them.

The line of a node says whether its agent restarts. If the agent does not run now, the line says that it starts. A restart can also come without another change, and the line then gives the reason, for example `an earlier apply left a restart open` (see [What triggers a restart](#what-triggers-a-restart)). If more than 20 nodes have no change, one line gives their number, and `-o json` names each of them.

The part `Cluster` has what the [last stage](#5-post-cluster-tasks-through-the-first-server) of an `apply` will change. For the Rigger stack it gives the plan that the servers make, and they store nothing for it. If a [decommission](adding-and-removing-nodes.md) removes a node, the node has the sign `-` there (see [Nodes that leave](#nodes-that-leave)). The client certificates beside the plan file (`certs/client-pool.pem` and `certs/cli.pem`) are in this part too.

What each `apply` does again on the nodes, such as loading the kernel modules, is in one line below the nodes and does not count as a change. In the cluster, the things that each `apply` does again are the GitOps bindings, the workbook and the registries of `sync_registries`. The line of a binding also says if the binding follows a tag or branch that somebody pushed, or why an `apply` leaves it out now. To see what a binding or a workbook changes, use `norca-deployer gitops run --mode plan-only` or `norca-deployer workbook plan`.

`plan` never shows a secret. It says that the content of a file differs, or it names the setting, as in `differs too, but is not shown: client.meta.db_password`. For the same reason, the first part of the output has only the names of the `meta` keys and not their values.

If there is something to say, four more parts follow the part `Cluster`:

- `An apply stops:` lists the checks at which an `apply` stops, for example because a server does not answer, because a node was set up with [another CA](#local-state), or because an installed node is missing from the plan.
- `New host keys, which an apply records:` lists the SSH host keys that this machine sees for the first time, with their fingerprints. `plan` does not record them.
- `Made by the first apply:` names what does not exist yet, for example the CA of the cluster.
- `Note:` says what is no fault and needs no action, for example that Norca makes the directory of the backups with the first backup.

Warnings go to stderr as `[WARN] ...`. If several nodes have the same warning, it is one line, which ends with the number of the nodes and the first names.

### Nodes that leave

`plan` also connects to the nodes under `inventory.decommission`, as the `apply` will do. One line of the part `Cluster` says for each of them what the `apply` does:

```text
Cluster:
  - node norca-worker-05   the apply decommissions it and removes Norca from the machine (files and directories: 9); its data, logs and applications stay, and so do its firewall rules
```

With `--full` the files and directories follow below the line, and `-o json` always has them. With `purge_data: true` the line says that the data, the logs and the applications go too. The firewall rules always stay (see [Uninstall](adding-and-removing-nodes.md#removing-a-node)).

If `plan` cannot reach such a node, the line has the sign `!`, and with `--detailed-exitcode` the exit code is `3`. An `apply` stops at this node too. By then, the nodes of the plan are done, and so are the decommissions before it. The `apply` changes nothing for this node, and it does not get to the rest of the changes in the cluster. Clients leave before servers.

The line has the sign `!` too in these cases:

- The machine is a node of another cluster, or another node of this one, or it has Norca in other directories than the node (see [A machine that has another owner now](adding-and-removing-nodes.md#a-machine-that-has-another-owner-now)).
- Nobody can tell which node of the cluster leaves (see [Which node of the cluster leaves](adding-and-removing-nodes.md#which-node-of-the-cluster-leaves)).

If the machine is gone for good, set `unreachable: true` on its entry. `plan` then does not connect to it, and the `apply` only takes it out of the cluster.

With ACLs, a decommission also needs the management token of the cluster in the file `security.acl.management_token_output`. If the file is not there and `auto_bootstrap` is off, the `apply` stops at the first of these nodes, so its line has the sign `!`. With `auto_bootstrap` the line has the sign `?`, because the `apply` makes a token only if nobody bootstrapped the ACLs before.

### What plan needs and where it writes

`plan` needs the same access as `apply`: the SSH keys, the directories `certs/` and `.norca-deployer/` beside the plan file, and the master key of the encrypted values.

#### The token for the cluster

For the cluster, `plan` sends requests through the `norca` program on the first server. The requests use the first of these tokens that is there:

1. The ACL token in the file that `--token-file` names. The file can be encrypted with the master key.
2. The token in the environment variable `NORCA_TOKEN`.
3. The management token that `apply` stored.

A token that is not a management token needs these rights:

- `operator:read` for the autopilot configuration and the link CA,
- the right to read the namespaces of the plan,
- the right to list the secrets and Variables of `secrets.bootstrap`,
- `node:read`, if `inventory.decommission` has an entry with `unreachable: true`,
- for the Rigger stack, the rights of a [binding that only plans](gitops.md#only-the-stacks-that-changed), and the right to read the Variable `gitops/_rigger/after-restore` in the namespace `default`,
- for the GitOps bindings, the right to read the Variables `gitops/<binding>/status`. If a deployment of a binding waits for an approval, also the right to read its releases.

With `--limit` it needs only `agent:read`, for the release of the servers.

If the token does not have one of these rights, the line of that part has the sign `?` and names the missing right. The other parts are still compared.

The servers can also refuse a job of the Rigger stack because of a right that your token lacks. An `apply` does not ask with your token, so this line has the sign `?` too, and not `!`.

If the `apply` changes nothing before the Rigger stack, an error of the servers for the stack has the sign `!`. If it changes something before, for example with a script or a new node pool, that change can repair the error. The sign is `?` then.

#### Where plan writes

`plan` writes in three places:

- In the cache `.norca-deployer/cache/`, it keeps the files that it downloads. So the first `plan` can make this directory. It also removes parts of downloads there that are older than a day.
- In the temporary directory of the machine that it runs on, each run of `plan`, of `status` and of the [check of the nodes](gitops.md#check-the-nodes) has a directory `norca-deployer-read-*`, which it removes at its end. If a run was killed, its directory stays there. A later run of the same user removes it when it is older than a day.
- On the first server, there are private files with the token for the moment of a request. If the connection breaks at that moment, such a file can stay there. The next request through the same server removes the private files that are older than an hour. It also removes the temporary copies of the deployer in `/tmp` of the server that are older than an hour.

On a node with `dnf`, the programs `dnf` and `rpm` can also write to their own logs and caches, although `plan` only asks them for versions.

#### Time limits

`plan` reads 20 nodes at a time. It waits 15 seconds for a connection, 15 seconds for the login and 3 minutes for each answer of a node. It does not read an answer with more than 64 MiB, and what needs this answer has the reason `the answer is too large`.

For the Rigger stack, `plan` waits 3 minutes for the sources, and 30 seconds for another operation of the stack that runs.

The whole run has no time limit, so set one in a job that nobody watches.

### What plan cannot see

`plan` looks at the nodes before the `apply`, so it cannot know everything that happens during one.

A step can depend on an earlier change. For example, an `apply` first adds a package repository, and only then the version of a package in it is known. The line of such a step says so, with `version known after ...` or `depends on: ...`. If another package replaces the one that the plan names, the version in the line can be wrong. `plan` says that a script will run, and not what the script does.

`plan` does not open the key of the CA. If the key is damaged and a certificate is due, only the `apply` finds out. If the key is not encrypted and there is a master key, an `apply` encrypts it, or it stops because the key does not belong to the CA. `plan` cannot tell which, so the line has the sign `?`.

In the cluster, `plan` does not find what somebody changed by hand in an ACL policy, a node pool, a secret with `overwrite` or a Variable of the node scaling operator. As `apply` does, it compares these with the record of the last `apply` on this machine, and not with the cluster. If the first server runs Windows, `plan` compares nothing in the cluster.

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

`plan` compares the nodes after all of them answered or failed to answer, so an early interrupt shows no change. If a server was reached and then gave an error, it counts as not compared and has the code `2`. An `apply` can stop there too.

A CI job can use the exit code and keep the result as a JSON document:

```sh
timeout 1800 norca-deployer plan -c cluster-deploy.yaml --detailed-exitcode -o json > plan.json
```

The same line in a nightly job finds nodes that do not match the plan anymore. The GitOps daemon can do this too and send a message (see [node_drift_interval](gitops.md#check-the-nodes)).

The document has these keys, beside those of the plan file:

| Key | Content |
| --- | --- |
| `nodes[]` | One entry for each node: `key`, `host`, `role`, `status`, `restart` and `starts` with the `reason`, `changes[]`, and an `error` for a node that was not reached or not compared |
| `nodes[].address`, `address_from`, `address_before` | Only for a node whose address the deployer finds by a network card or a range: the address, the card or the reason for another address, and the address that the node had before if that was another one. `plan --offline` has only `address_from`, for example `wg0, read at apply` or `10.8.0.0/16, read at apply` |
| `nodes[].changes[]` | `kind` (`create`, `update`, `delete`, `mode`, `run` or `unknown`), `what`, `detail` and `diff[]`. `every_time` marks what each `apply` does again, and `secret` marks a difference that is not shown. For a node that leaves, the first change is the node itself (`delete`, or `refused` if an `apply` stops there), and the others are what goes from its machine |
| `selected_nodes[]` | For `libvirt`, `vm` and each entry of `storage`: the `block`, the names of all `nodes` that it selects, and `left_out`, which counts the nodes of its `node_pools` that it cannot take. The key is there only if the plan has one of these blocks. `plan --offline` and `validate` have it too |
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

You can repeat the flag, and the nodes of all values count. The first line of the output names the selected nodes. A value that fits no node is an error, and the command then connects to nothing. There are no patterns such as `norca-worker-*`, because a mistyped pattern leaves machines out without a word. You cannot select a node under `inventory.decommission`.

### What a limited apply does

The whole plan file is loaded and checked. Then the selected nodes are prepared and restarted by the same rules as always: servers one at a time while the others are healthy, and clients in batches. `--force-restart` restarts the selected nodes only.

`apply` also connects to the servers that you did not select, but it only reads them. For these servers it has the limits of `plan`: 3 minutes and 64 MiB for each answer. [When a server does not answer](#when-a-server-does-not-answer) says what happens if one of them is down.

The run does not connect to a client that you did not select, with one exception. A firewall rule or the libvirt migration of a selected node can need the address of such a client. If the list of installed nodes does not have this address yet, the run connects to the client to read it. If it cannot read this address, for example because the login to the client does not work, it warns and goes on.

The last stage does not run. So a limited `apply` changes nothing in the cluster: no ACLs, namespaces, secrets, Rigger stack or GitOps bindings. It also decommissions no node. The flag `--adopt` is about that stage and does not go with `--limit`.

During a [rotation of the cluster CA](ca-rotation.md), a limited `apply` gives the selected nodes the certificates of the present step. It never begins the next step.

At its end the run names what is left:

```text
==> [5/5] The last stage is left out with --limit (ACL, decommission, secrets, Rigger stack & GitOps).
    Left out: norca-server-01, norca-server-02, norca-server-03, norca-worker-01, norca-worker-03
    Run `norca-deployer plan` to see what is left, and apply without --limit to do it.

[SUCCESS] The selected nodes are deployed: norca-worker-02
```

If the run added a node or gave it a new address, the others do not know that yet. They keep the old firewall rules, and for a server also the old server list and the old line in `/etc/hosts`. The run names these nodes at its end. If an earlier `apply` stopped before all nodes had the new address of a node, the next limited `apply` of that node says that others can still have the old one.

New machines of the [node scaling operator](node-scaling-machines.md) start with the old release until the next `apply` without `--limit`.

If a node is no VM host in the plan anymore, the removal of its migration setup can wait for the end of a migration (see [libvirt](libvirt.md)). A limited `apply` does not know whether this removal is done on a client that you did not select. So the selected nodes keep their firewall rules for it, and the run says so at its end.

### When a limited apply stops

A limited `apply` never starts a cluster. It stops before it changes anything in these cases:

- No server of the plan runs.
- The run has to start a voter, and no other voter of the plan runs. A standby or an observer that runs does not count, because it does not vote (see [Server roles](server-roles.md)).
- A server of the plan is not installed yet. The exception is a server that you select while another one runs. It joins the running servers.
- The release for a selected client is newer than the release of a server that runs and that you did not select.

Servers are upgraded before clients, and Norca does not enforce this order. So try a new release in two steps:

```sh
norca-deployer apply -c cluster-deploy.yaml --limit role=master
norca-deployer apply -c cluster-deploy.yaml --limit norca-worker-02
```

With `release.source: local-path` or `host-package` there is no version to compare. If you select a client and leave out a server that runs, the run then stops too, and it goes on only with the flag `--yes`. Use the flag when you know that the servers have this release already. The run also stops in this way when a server does not say its version, or when the stored management token is missing in a cluster with ACLs.

A server whose agent does not run cannot be asked for its release. If the list of installed nodes has an older one for it, the run warns and goes on. Upgrade this server before it starts again.

You can upgrade one server alone. The run then warns that the servers have different releases, so upgrade the others soon.

### When a server does not answer

If you select only clients, a server that does not answer does not stop the run. So you can repair a client while one of three servers is down. This needs a cluster that works: more than half of the servers in the plan must answer, and one of them must know a leader. The same rule holds for a server that stops answering while the run makes its checks.

The run prints a warning with the name of the server, and names it again at the end. Nobody knows the release of this server, so the run needs the flag `--yes`. If another server is known to be older than the release of the plan, the run stops also with `--yes`.

If a server does not answer, the run stops in these cases:

- You select a server. A server that also runs a client counts as a server.
- Half or more of the servers in the plan do not answer. In a plan with one or two servers, one is enough.
- No server that answers knows a leader.
- The deployer finds the address of the server by a network card or a range, and no `apply` recorded it yet. Set `cluster_address` then.

A server that answers with an error always stops the run, for example if its host key changed or if it refuses the login. Another machine can have its address then.

A login that fails on your machine also stops the run, for example when a [certificate](configuration.md#ssh-agent-and-certificates) ended, or when a token of the SSH agent waited for a touch and nobody touched it. Then nobody knows whether the server answers.

### plan and status with --limit

`plan --limit` shows what an `apply` with the same `--limit` will change, and it stops at the same checks. It compares only the selected nodes. The part `Cluster` says that it is left out, and has only the certificates and keys beside the plan file, which each `apply` looks after. With `--detailed-exitcode` the exit code is about the selected nodes. `plan` has no flag `--yes`, so for a release without a version to compare, or with a server that does not answer, it shows the check that `--yes` passes.

To compare the versions, `plan --limit` and `apply --limit` ask the servers that are not selected. For the moment of the request, a private file with the token is on each of them. `apply` uses the stored management token, and `plan` uses the token that you give it, as described in [What plan needs and where it writes](#what-plan-needs-and-where-it-writes).

If no management token is stored, or its file is empty, `plan` shows that the `apply` will need `--yes`, also when you give `plan` a token. It shows the same if the cluster refuses the stored token. To find that out, `plan` asks one server with the stored token.

`status --limit` is described in [Status of a cluster](status.md#only-some-nodes).

## A cluster whose servers all stopped

If the list of installed nodes names servers of the plan and none of them runs, `apply` cannot know what happened. The machines can be switched off for maintenance, or somebody set them up anew. In the second case, a start makes a new, empty cluster. So `apply` stops before its first change. `plan` shows this under `An apply stops:`.

If the cluster was only stopped, start it:

```sh
norca-deployer apply -c cluster-deploy.yaml --start-stopped-cluster
```

All servers start at once, and `apply` keeps its records of what it wrote to the cluster. A cluster with one server needs the flag too, when its agent does not run. The flag has no effect while a voter runs, and it does not go with `--limit`.

If the machines were set up anew and the state of the cluster is lost, move the file `.norca-deployer/nodes-<region>.json` away and run `apply` again. It then sets up a new cluster.

### Only a standby or an observer runs

`apply` also stops if a standby or an observer runs and no voter does. The roles in the plan count here. If the plan makes an observer of a voter that runs, that server still votes until it starts again with the new role. To replace a voter, add the new one to the plan first, and change the role of the old one in a later `apply`.

A voter with an empty disk makes a new cluster beside the server that still has the state. So use the flag `--start-stopped-cluster` only if the voters still have their state on their disks. If they lost it, do not move the list of installed nodes away, because the server that runs has the last copy of the state.

`apply` looks at the disks too. If a standby or an observer that runs already belongs to a cluster, `apply` starts no voter without the directory `server/raft` in its `data_dir`. This is also true with the flag, and if no list names the servers. `plan` shows it. The message names the servers, and what you do depends on where the state is:

- If another voter still has its state, start its agent by hand and run `apply` again. The other servers join it.
- If only a backup has the state of a voter, put the directory back and run `apply` again.
- If you give the cluster up, stop Norca on the servers that run and remove their data directories. If the list of installed nodes names the servers, move it away. Then run `apply` again, which sets up a new cluster.

If a first installation stopped, the next `apply` goes on with it. Its standbys and observers do not belong to a cluster before the voters made one.

## Local state

`apply` keeps its state next to the plan file:

| Path | Content |
| --- | --- |
| `certs/norca-ca.pem`, `certs/norca-ca-key.pem` | The CA of the cluster and its key, generated on the first run. A rotation of the CA has [more files](ca-rotation.md#the-files-of-a-rotation) in `certs/` |
| `certs/client-pool.pem` | The reusable client certificate (`pki.generate_worker_pool_cert`) |
| `certs/cli.pem` | The certificate of the operator (`security.verify_https_client`) |
| `.norca-deployer/gossip.key` | The gossip key (`AUTO_GENERATE`) |
| `.norca-deployer/management-token-<region>` | The ACL management token of the region. The file `management-token-<region>.pending` has the secret that was chosen for the bootstrap, until the token is stored |
| `.norca-deployer/nodes-<region>.json` | The installed nodes with role, node definition, release and state, and the nodes that were removed. If a master key exists, the file is encrypted |
| `.norca-deployer/known_hosts` | The host keys that were trusted on first use |
| `.norca-deployer/rigger-stack/` | The stack of `rigger.stack` (the `stack.hcl` written in the plan) and its lock file |
| `.norca-deployer/generated/`, `nkeys/` | The generated values and the NATS NKey seeds. If a master key exists, they are encrypted |
| `.norca-deployer/secrets/`, `acl-policies/`, `node-pools/`, `namespaces/`, `nodescaler/` | The digests of the written secrets, policies, node pools and node scaling Variables, and of the namespace entries |
| `.norca-deployer/restore-<region>.json`, `restore-<region>/` | How far a [restore](restore.md) is that is not over, and its copy of the backup. The copy is encrypted |
| `certs/libvirt-ca-<region>.pem`, `certs/libvirt-ca-<region>-key.pem` | The CA of the VM hosts and its key, with `libvirt.migration` (see [The libvirt CA](libvirt.md#the-libvirt-ca)) |
| `.norca-deployer/cache/` | The downloaded Norca and CNI artifacts, and the programs of `programs` |

On the nodes, the deployer uses `/var/lib/norca-deployer/` for the markers of the scripts, the restart marker, the records of the programs, of libvirt, of the VM pools and of the file systems, copied `.deb` files and temporary files of the CLI. On a Windows node, this directory is `C:\ProgramData\norca-deployer`, and the temporary files of the CLI are in the directory `deployer` of `data_dir`.

### Lost state

If `certs/` is missing, an `apply` makes a new CA. The rest of the cluster does not trust agents that restart with its certificates ("x509: certificate signed by unknown authority", "No cluster leader").

So `apply` compares the `ca.pem` in the TLS directory of each node with its own CA. It does this after it connected to the nodes and before it changes anything. If a node was set up with another CA, the run stops. The error names the nodes and the SHA-256 fingerprints of both CAs. Nothing is changed on a node, and the new CA is not kept. Then do one of these:

- Restore `certs/` and `.norca-deployer/` from a backup of the directory that set up the cluster. If their files are encrypted, the deployer also needs the same [master key](security.md#the-master-key), which is in neither of these directories.
- Set `security.pki.ca_cert_path` and `ca_key_path` to the CA of the cluster, and `security.gossip_encryption_key` to its gossip key.
- If there is no backup, write a new directory from the running cluster with [`norca-deployer import`](import.md).
- To set up a new cluster, decommission the nodes, or remove Norca from them.

The same check stops an `apply` whose `ca_cert_path` names another CA than the cluster has. To give a running cluster another CA, use `pki rotate-ca` (see [A CA of your own](ca-rotation.md#a-ca-of-your-own)).

If the CA is there and only `.norca-deployer/` is lost, `apply` stops too, when the plan has `AUTO_GENERATE` for the gossip key and a server has one. Restore the directory from a backup, or set `security.gossip_encryption_key` to the value of `encrypt` in the `norca.hcl` of a server. `secret encrypt` encrypts it for the plan. The list of installed nodes and the management token are in this directory too, so the backup is the better way.

### State of an earlier cluster

The digests in `.norca-deployer/` (`acl-policies/`, `secrets/`, `node-pools/`, `namespaces/`, `nodescaler/`) record what was written to the cluster. In two cases, `apply` sets them aside as `<directory>.before-<time>` and writes everything again. The first case is an `apply` that starts the servers when none of them runs, because somebody may have set up the nodes anew, for example after Norca was removed from them. The second case is right before an ACL bootstrap.

`apply` sets the digests aside before the servers start. So an `apply` that stops before the last stage leaves none of them to the next one. With `--start-stopped-cluster` they stay, because the cluster is the same one (see [A cluster whose servers all stopped](#a-cluster-whose-servers-all-stopped)).

#### The stored management token

`apply` never sets the stored management token aside and never replaces it. Every `apply` asks the cluster whether it accepts the token. Only the answer that the token is not found or expired counts as a refusal. If the cluster cannot answer yet, because it has no leader or an agent does not answer, `apply` asks again for up to `upgrade.health_timeout` seconds, and then it stops.

If the cluster refuses the token, `apply` bootstraps the cluster with this token as the bootstrap secret. It does this only with `auto_bootstrap: true`. Without it, the `apply` stops. What the bootstrap does depends on the cluster:

- If the ACLs of the cluster were never bootstrapped, the cluster takes the stored token as its management token, so the token stays the same. This is a new cluster, also when the `apply` that started it stopped before the last stage.
- If the ACLs of the cluster were bootstrapped with another token, the cluster refuses the bootstrap, and the `apply` stops. Put the management token of the cluster into the file.

### After the loss of all servers

If the state of all servers is lost, do not use `apply`. It cannot bring the state back, and the clients that survived drop their tasks when they reach an empty cluster. Use [`norca-deployer restore`](restore.md) to build the region again from a backup. While a restore is not over, `apply` stops before its first change.

## Failure handling

If a node has an error, `apply` reports the error with the address of the node. If a server fails in its preparation, the run stops before any agent is restarted. If a server fails at its restart, the run stops there, and the other servers and the clients are not restarted. If a client fails, the run goes on to the last stage and ends with an error (see [Clients](#4-clients)).

Fix the cause and run `apply` again. It skips what was already done. If the failed run changed the files of a node but did not restart its agent, the next `apply` restarts the agent, because the node still has the restart marker.

## Interrupting an apply

If you press Ctrl-C once, or send SIGTERM, `apply` finishes the step in progress and stops:

- If a server or a client is being restarted, `apply` finishes the restart and checks that the node is healthy. It does not start the next server, the next batch of clients or the last stage.
- If `apply` still waits for the other servers before it stops the next one, the wait ends, and that server is not restarted.
- In the last stage, `apply` finishes the step in progress (the ACL bootstrap, the secrets, the Rigger stack, ...) and starts no other.
- `apply` skips the nodes that were not started yet.

The exit code is `130`. To continue, run `apply` again. It skips what was done, and restarts the nodes that were changed but not restarted.

If you press Ctrl-C a second time, `apply` cuts what is in progress at once. It closes the SSH sessions and local commands, and it ends downloads and the wait for a node to become healthy. A command that already started on a node may run to its end there. If `apply` keeps an agent stopped at that moment because of [its old address](#a-server-with-another-address-on-its-network-card), the agent stays stopped until the next `apply`, so run `apply` again soon.

If the terminal closes, for example because your connection to the machine of the operator breaks, `apply` ends at once and does not finish the step in progress. Run `apply` again then. On such a connection, start `apply` in a program that keeps the terminal, for example `tmux`.
