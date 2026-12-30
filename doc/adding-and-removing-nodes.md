# Adding and Removing Nodes

The inventory of the plan is the desired set of nodes. `apply` installs what is new, checks what exists, and removes what is listed under `inventory.decommission`. Examples: [add-node.yaml](../examples/nodes/add-node.yaml) and [decommission-node.yaml](../examples/nodes/decommission-node.yaml).

## The list of installed nodes

`apply` records each node in `.norca-deployer/nodes-<region>.json`: its role, the node definition from the plan (including the connection settings), the release, its state, the addresses that other nodes need of it, the address with which its agent last started if that is on a network card, and the time of installation and of the last update. A new node is recorded as `installing` before the first file of Norca is written to it (the binary), so that an apply that fails or is interrupted before its agent is healthy still leaves it in the list; it becomes `installed`, with the release of the plan, once its agent was restarted (or found running unchanged) and healthy. A node whose restart did not come (an earlier server or batch of clients failed) keeps its entry and release. Both states count as installed for the checks below. The file is 0600 and encrypted when a master key exists. Each region has its own file, so plans of several regions can share the state directory.

The list complements the comparison with the nodes themselves. Comparing a node with the plan only works for nodes the plan still names; the list also knows the nodes the plan no longer names. Before changing anything, `apply` checks:

| Situation | Result |
| --- | --- |
| Node in the plan, not in the list | New node: installed |
| Node in the plan and in the list | Checked and updated; restarted only when something changed |
| Node in the list, missing from the plan and from `decommission` | `apply` stops: put the node back, or decommission it |
| Node in the list with another role than in the plan | `apply` stops: a node cannot switch between server and client in place |
| Node under `decommission` | Removed from the cluster and uninstalled, then removed from the list |

`norca-deployer plan` shows the result of this comparison under `Node Status`, also with `--offline`:

```text
Node Status (6):
  - norca-server-01      10.8.0.10       master installed v0.2.0
  - norca-worker-01      10.8.0.20       client installed v0.2.0
  - norca-worker-03      10.8.0.22       client new
  - norca-worker-02      10.8.0.21       client decommission
```

After it, `plan` shows [what an `apply` will change](how-apply-works.md#see-the-changes-first-with-plan) on each node, and it names each check of the table at which the `apply` stops.

A node recorded during a failed apply shows `installing v0.2.0 (its agent was never healthy)`.

The list knows a node by its name, not by the file it is written in. A node that moves from the plan into an [inventory directory](inventory.md), or from one file there to another, stays the same node.

Clusters installed before the list existed get it on their next `apply`; nodes removed from those plans earlier are not known to it.

## Adding a node

Add the node to `inventory.masters` or `inventory.clients` and run `apply`. With an [inventory directory](inventory.md), add it to a file of the region.

- **Client:** only the new node is installed. Other nodes do not change and are not restarted. To add it without a visit to all other nodes, use [`apply --limit`](how-apply-works.md#change-only-some-nodes), and run `apply` without the flag later.
- **Server:** the new server is started first; it joins the running servers through its join list and becomes a Raft peer. Every server's configuration changes (join list, `bootstrap_expect`), so the existing servers then restart one at a time with health, leader and peer checks. The clients' configuration lists the servers too, so every client restarts as well (in batches; allocations keep running). One `apply` is enough. **Keep an odd number of servers and add them one plan change at a time.**

The new node gets a certificate from the existing CA, the existing gossip key and the same release.

## Removing a node

Move the node from `masters`/`clients` to `inventory.decommission` (with an [inventory directory](inventory.md), to `decommission` in a file of the region):

```yaml
inventory:
  decommission:
    - hostname: norca-worker-02   # from the installed list: role and connection are known
      drain_deadline: 900         # seconds, default 600
      purge_data: true            # also delete data, log and application directories
```

An entry needs the hostname or host of a node in the installed list. Each key that the entry sets under `connection` counts, and the others stay as the node was installed. Two groups belong together: a key, `ssh_agent` or a password of the entry replaces all stored credentials with their certificate, and with another `ssh_user` the stored `become` keys do not count. `ssh_certificate_path` alone is a new certificate for the stored key. `become: false` alone does not switch off a stored `become`, and `ssh_agent: false` alone does not switch off a stored `ssh_agent`. The rest of the node (hostname, platform, architecture, paths) still comes from the list. For a node that is not in the list (installed before the list existed, or from another state directory), give `role` (`master` or `client`), `hostname` and the connection settings explicitly, like an inventory entry.

### A node behind a bastion

The list of installed nodes keeps the name of the [bastion](configuration.md#bastions) of a node and its `forward_port`. An entry takes them from there, and it can set them itself:

| `connection` of the entry | How the deployer reaches the node |
| --- | --- |
| without `bastion` and `forward_port` | As it was installed |
| only `forward_port` | Through this port of the stored bastion |
| another `bastion` | Through a tunnel, or through the `forward_port` of the entry. The stored port belongs to the old bastion and is not used |
| the stored `bastion` without `forward_port` | As it was installed. A stored port stays |
| `bastion: ""` | Directly |

The user and the login are the stored ones when the entry has none. To change from a stored port to a tunnel through the same bastion, add the machine to `bastions` once more under another name, with a login, and use this name in the entry.

`apply` stops when the inventory no longer has the stored bastion, when the way leads to a node of the plan now, when two entries have the same way, or when two entries (one by name, one by host) are the same installed node. Nothing is changed then. `plan` names the reason under `An apply stops:`, and `plan --offline` ends with it as an error. Put the bastion back, or write another way into the entry. An entry with `unreachable: true` needs no way to the machine.

The removal runs in the post-cluster stage, after the remaining nodes were rolled out and after the ACL bootstrap; with ACLs the management token is required. Clients go first, then servers one at a time.

**Client:**
1. The node is drained (`/v1/node/<id>/drain`) with `drain_deadline`; its allocations are rescheduled on the other clients. Whatever still runs at the deadline is stopped.
2. The drained allocations are garbage-collected on the client (`/v1/client/gc`), which also removes their networks (the pause containers of bridge mode).
3. The agent is stopped and Norca is uninstalled; Docker containers of Norca allocations that are still there (for example because the node could not be reached) are removed.
4. The node is purged from the cluster (`/v1/node/<id>/purge`).

**Server:**
1. Before this stage, the remaining servers were already restarted one at a time without the leaving server in their configuration, under the checks of the rolling restart.
2. Before the leaving server is touched, `apply` asks the leader about the other voting servers (`/v1/operator/autopilot/health`) and waits up to `upgrade.health_timeout` seconds until every one of them is healthy, or the healthy ones keep a majority of the configuration while the leaving server restarts. Otherwise the `apply` stops and the leaving server is left as it is: bring the servers that are down back first. A server that is gone for good is listed with `unreachable: true` before it.
3. The leaving server leaves Raft while it still runs, so that the remaining servers keep their quorum: `leave_on_interrupt = true` is added to its `norca.hcl`, its agent is restarted to read it (Norca does not reload this setting) and waited for until it is healthy and sees a leader, then it is stopped with SIGINT (the stop signal of its service), and Norca's graceful leave takes it out of Raft. **From two servers to one** the cluster has no leader for the short time the leaving server restarts (one of two servers is no majority); the leave then commits with the remaining server alone.
4. `apply` waits until the Raft configuration (`/v1/operator/raft/configuration`) no longer lists the server. A server that did not leave by itself is stopped and removed through the leader (`/v1/operator/raft/peer`) only when the healthy remaining servers are a majority of the configuration without it. Otherwise it is not stopped and the `apply` fails: if its agent is not running, start it again so that the cluster has its leader back, find out from its log why it did not leave, and apply again. A server marked `unreachable` is removed through the leader, which needs the quorum of the remaining servers.
5. Only then is Norca uninstalled (with `purge_data` its data deleted), and the server is removed from Serf (`force-leave`).

A server that runs a client too (`client_settings`) is drained and its allocations garbage-collected first, as a client is, before step 2; after the uninstall its client node is purged.

Several servers can leave in one `apply`; they leave one after the other.

**Uninstall** removes the [programs](host-packages-and-scripts.md#programs) of the deployer (with and without `purge_data`), the service, `norca.hcl`, the TLS files, the binary and `/var/lib/norca-deployer`; on Windows the service, the binary, the configuration, the TLS files and `C:\ProgramData\norca-deployer`. On Linux it also kills what the agent leaves running when it stops (the service keeps the task executors and log plugins over a restart of the agent) and, with cgroup v2, what still runs in the cgroups of its tasks. With `purge_data` the data directory (after unmounting allocation mounts), the log directory and the application directory are deleted too. On Windows a directory that is still there afterwards, for example because a file in it is open, fails the uninstall, and the error names it. **Host packages, CNI plugins, sysctl and firewall settings are left in place.** With firewalld, the record of the ports that the deployer opened (`/var/lib/norca-deployer/firewalld`) stays with the rules, so that the deployer still knows its own ports if the node is added again.

The deployer connects to the leaving node before it changes anything for it. `norca-deployer plan` connects to it too, and says before the `apply` whether the node answers and [what goes from the machine](how-apply-works.md#nodes-that-leave). A node that cannot be reached, or whose uninstall fails, fails the `apply`: it is not purged or removed from Raft, it stays in the list of installed nodes, and the next `apply` tries again. A machine that is gone for good (deleted, its disk wiped) gets `unreachable: true`: it is taken out of the cluster without a connection (a client is drained and purged, a server is removed from Raft and Serf) and forgotten, and nothing is uninstalled. Do not use it for a machine that may come back: its agent would join the cluster again.

```yaml
inventory:
  decommission:
    - hostname: norca-worker-05
      unreachable: true     # the machine is gone; nothing to uninstall
```

The entries can stay in the plan: a later `apply` reports them as decommissioned earlier and does nothing.

## Replacing a node

To replace a machine under the same name, decommission the old node in one `apply`, then add the new machine in the next. To change a node's role, do the same: decommission it, then add it with the new role.

**Replacing servers:** add the new servers first, then remove the old ones. Add the new servers to `masters` while the old ones are still there and apply: they join the running cluster. Then move the old ones to `inventory.decommission` and apply again. An `apply` that would replace all servers at once (no voter of the plan runs, and `inventory.decommission` lists servers) is refused before the first change: the new servers would bootstrap a second, empty cluster, and the decommission would then uninstall the servers that hold the cluster's state. Servers marked `unreachable: true` (gone for good) do not count.

## Renaming a node

A rename is not a removal. When the `hostname` of an installed node changes in the plan while its host stays, `apply` stops before anything changes and names the node as renamed; a decommission entry whose host is the host of a node of the plan is refused too, because it would uninstall Norca from the node that runs under the new name. An entry with `unreachable: true` is not refused: it uninstalls nothing and takes the old node out of the cluster by its name, so a machine that is gone for good can be decommissioned after a new node got its address. To rename a node, use two applies: take it out of `masters`/`clients` and list its old name under `inventory.decommission`, apply (Norca is uninstalled from it), then add it under the new name and apply again.
