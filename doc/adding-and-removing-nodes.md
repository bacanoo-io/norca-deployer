# Adding and Removing Nodes

To add nodes to a cluster or to remove them, change the inventory of the plan, which is the set of nodes that you want. `apply` installs what is new, checks what exists, and removes what is listed under `inventory.decommission`. There is an example for each: [add-node.yaml](../examples/nodes/add-node.yaml) and [decommission-node.yaml](../examples/nodes/decommission-node.yaml).

## The list of installed nodes

`apply` records each node in `.norca-deployer/nodes-<region>.json`, with:

- Its role.
- Its definition from the plan, including the connection settings.
- The release and the state of the node.
- The addresses that other nodes need of it.
- The address with which its agent last started, if that is on a network card.
- The time of the installation and of the last update.

The file also has the nodes that `apply` removed (see [An entry that stays in the plan](#an-entry-that-stays-in-the-plan)). The file has mode 0600, and it is encrypted when a master key exists. Each region has its own file, so plans of several regions can share the state directory.

The list knows a node by its name, and not by the file in which the node is written. If you move a node from the plan into an [inventory directory](inventory.md), or from one file there to another, it stays the same node.

If a cluster was installed before the deployer had this list, the cluster gets it on its next `apply`. The list does not know the nodes that were removed from the plan of such a cluster earlier.

### The state of a node

A node in the list has the state `installing` or `installed`. Both count as installed for the checks below.

- `apply` records a new node as `installing` before it writes the first file of Norca to the node (the binary). So the node is in the list even if the `apply` fails or is interrupted before the agent of the node is healthy.
- The node becomes `installed`, with the release of the plan, when its agent was restarted (or found running unchanged) and is healthy.
- If the restart of a node did not come, because an earlier server or batch of clients failed, the node keeps its entry and its release.

### The checks before the first change

The list complements the comparison with the nodes themselves. The deployer can compare a node with the plan only while the plan still names the node. The list also knows the nodes that the plan no longer names. Before it changes anything, `apply` checks:

| Situation | Result |
| --- | --- |
| Node in the plan, not in the list | `apply` installs it as a new node |
| Node in the plan and in the list | `apply` checks and updates it, and restarts it only when something changed |
| Node in the list, missing from the plan and from `decommission` | `apply` stops. Put the node back into the plan, or decommission it |
| Node in the list with another role than in the plan | `apply` stops, because a node cannot switch between server and client in place |
| Node under `decommission` | `apply` removes it from the cluster and uninstalls Norca from it. Then it moves the node to the removed nodes in the list |

`norca-deployer plan` shows the result of this comparison under `Node Status`, also with `--offline`:

```text
Node Status (6):
  - norca-server-01      10.8.0.10       master installed v0.2.0
  - norca-worker-01      10.8.0.20       client installed v0.2.0
  - norca-worker-03      10.8.0.22       client new
  - norca-worker-02      10.8.0.21       client decommission
```

After this list, `plan` shows [what an `apply` will change](how-apply-works.md#see-the-changes-first-with-plan) on each node. It also names each check of the table at which the `apply` stops.

If a node was recorded during an `apply` that failed, its line shows `installing v0.2.0 (its agent was never healthy)`.

## Adding a node

Add the node to `inventory.masters` or `inventory.clients` and run `apply`. With an [inventory directory](inventory.md), add it to a file of the region. The new node gets a certificate from the existing CA, the existing gossip key and the same release.

### A new client

`apply` installs only the new client. Other nodes do not change and are not restarted.

To add the client without a visit to all other nodes, use [`apply --limit`](how-apply-works.md#change-only-some-nodes). Run `apply` without the flag later.

### A new server

Keep an odd number of servers, and add them one plan change at a time.

One `apply` is enough for a new server, but every other agent of the cluster restarts in it:

1. `apply` starts the new server first. The new server joins the running servers through its join list and becomes a Raft peer.
2. The configuration of every server changes (join list, `bootstrap_expect`), so the existing servers then restart one at a time, with health, leader and peer checks.
3. The configuration of the clients lists the servers too, so every client also restarts. The clients restart in batches, and the allocations keep running.

## Removing a node

Move the node from `masters`/`clients` to `inventory.decommission`. With an [inventory directory](inventory.md), move it to `decommission` in a file of the region.

```yaml
inventory:
  decommission:
    - hostname: norca-worker-02   # from the installed list: role and connection are known
      drain_deadline: 900         # seconds, default 600
      purge_data: true            # also delete data, log and application directories
```

If the machine is gone for good, the entry is a different one. See the part "A machine that is gone for good" below.

### What an entry needs

An entry needs the hostname or the host of a node in the list of installed nodes. The rest of the node (hostname, platform, architecture, paths) comes from the list.

Each key that the entry sets under `connection` counts. The others stay as they were when the node was installed. But two groups of keys belong together:

- If the entry has an SSH key, `ssh_agent` or a password, this replaces all stored credentials together with their certificate.
- If the entry has another `ssh_user`, the stored `become` keys do not count.

`ssh_certificate_path` alone is a new certificate for the stored key. `become: false` alone does not switch off a stored `become`, and `ssh_agent: false` alone does not switch off a stored `ssh_agent`.

A node can be missing from the list, because it was installed before the list existed or from another state directory. For such a node, write `role` (`master` or `client`), `host`, `hostname` and the connection settings into the entry, as in an inventory entry.

### A node behind a bastion

The list of installed nodes keeps the name of the [bastion](configuration.md#bastions) of a node and its `forward_port`. An entry takes them from there, or it sets them itself:

| `connection` of the entry | How the deployer reaches the node |
| --- | --- |
| without `bastion` and `forward_port` | As it was installed |
| only `forward_port` | Through this port of the stored bastion |
| another `bastion` | Through a tunnel, or through the `forward_port` of the entry. The deployer does not use the stored port, because it belongs to the old bastion |
| the stored `bastion` without `forward_port` | As it was installed. A stored port stays |
| `bastion: ""` | Directly |

If the entry has no user or no login, the deployer uses the stored one.

To change from a stored port to a tunnel through the same bastion, add the machine of the bastion to `bastions` once more. Give it another name and a login, and use this name in the entry.

In these cases, `apply` stops and nothing is changed:

- The inventory no longer has the stored bastion.
- The way leads to a node of the plan now.
- Two entries have the same way.
- Two entries (one by name, one by host) are the same installed node.

`plan` names the reason under `An apply stops:`, and `plan --offline` ends with it as an error. Put the bastion back, or write another way into the entry. An entry with `unreachable: true` needs no way to the machine.

### The order of the removal

The removal runs in the post-cluster stage of the `apply`, after the remaining nodes were rolled out and after the ACL bootstrap. With ACLs, it needs the management token. Clients go first, then servers one at a time. `apply --limit` removes no node.

The deployer connects to the leaving node before it changes anything for it. `norca-deployer plan` connects to it too, and it says before the `apply` whether the node answers and [what goes from the machine](how-apply-works.md#nodes-that-leave).

If a node cannot be reached, or if its uninstall fails, the `apply` fails. The node stays in the list of installed nodes, and the next `apply` tries again. A node that cannot be reached is not changed. If the uninstall fails, a client is not purged, but a server left Raft already.

### An entry that stays in the plan

After the removal, the entry can stay in the plan. The deployer remembers each node that it decommissioned, in the list of installed nodes (`.norca-deployer/nodes-<region>.json`, key `removed`). A later `apply` says that the node was decommissioned earlier. It does not connect to the machine and changes nothing. This is also so for an entry with a login of its own or with `purge_data: true`.

The name of the node decides. If the entry has only a `host`, the deployer compares the host.

If you add `purge_data: true` after the removal, nothing is deleted. A warning names the directories that are still on the machine, so delete them by hand.

The deployer forgets a removed node in two cases:

- You install a node with the same name again.
- You take the entry out of the plan and run `apply` without `--limit`.

To decommission the same machine once more, take the entry out, run `apply`, add the entry again, and run `apply`.

### A machine that has another owner now

Before the deployer changes anything for a leaving node, it makes sure that the machine is still this node. It compares the CA on the machine with the CA of the plan, and the `region` and the `name` in the `norca.hcl` of the machine with the entry. If one of them differs, `apply` stops at this node. Nothing changes on the machine, and the node stays in the cluster. `plan` shows the same stop.

If the old node is gone for good, set `unreachable: true` in the entry. The next `apply` then takes the node out of the cluster and does not connect to the machine.

If the machine has no CA and its `norca.hcl` does not have both values, the deployer cannot tell which cluster the machine belongs to. It prints a warning and uninstalls Norca.

If there is no Norca on the machine, the deployer takes the node out of the cluster and uninstalls nothing. In this case `purge_data: true` deletes nothing, and a warning names the directories that are there.

### Removing a client

A client leaves in these steps:

1. `apply` drains the node (`/v1/node/<id>/drain`) with `drain_deadline`. Its allocations are rescheduled on the other clients. Whatever still runs at the deadline is stopped.
2. The drained allocations are garbage-collected on the client (`/v1/client/gc`). This also removes their networks (the pause containers of bridge mode).
3. `apply` stops the agent and uninstalls Norca. If Docker containers of Norca allocations are still there on a Linux node, for example because the garbage collection could not reach the client, `apply` removes them.
4. `apply` purges the node from the cluster (`/v1/node/<id>/purge`).

### Removing a server

If other servers are down, bring them back before you remove a server. Otherwise the `apply` can stop before it touches the leaving server (step 2). If one of the other servers is gone for good, put its entry with `unreachable: true` before the entry of the leaving server.

If you go from two servers to one, the cluster has no leader for the short time in which the leaving server restarts (step 3), because one of two servers is no majority. Its leave from Raft then commits with the remaining server alone.

Several servers can leave in one `apply`. They leave one after the other.

A server leaves in these steps:

1. Before the post-cluster stage, `apply` already restarted the remaining servers one at a time, without the leaving server in their configuration and under the checks of the rolling restart.
2. Before `apply` touches the leaving server, it asks the leader about the other voting servers (`/v1/operator/autopilot/health`). It waits up to `upgrade.health_timeout` seconds until every one of them is healthy, or until the healthy ones keep a majority of the configuration while the leaving server restarts. If this does not happen in that time, the `apply` stops and the leaving server is left as it is. For a server without a vote (see [Server roles](server-roles.md)), `apply` does not wait for the others.
3. The leaving server leaves Raft while it still runs, so that the remaining servers keep their quorum. For this, `apply` does the following:
   - It adds `leave_on_interrupt = true` to the `norca.hcl` of the server.
   - It restarts the agent, because Norca does not reload this setting, and waits until the agent is healthy and sees a leader.
   - It stops the agent with SIGINT, the stop signal of its service. The graceful leave of Norca then takes the server out of Raft.
4. `apply` waits until the Raft configuration (`/v1/operator/raft/configuration`) no longer lists the server. If the server did not leave by itself, the part "A server that does not leave Raft" below says what `apply` does.
5. Only then, `apply` uninstalls Norca, and with `purge_data` it also deletes the data. Then it removes the server from Serf (`force-leave`).

If the server runs a client too (`client_settings`), `apply` first drains it and garbage-collects its allocations, as for a client. This comes before step 2. After the uninstall, `apply` purges the client node of the server.

### A server that does not leave Raft

If the server did not leave by itself, `apply` stops it and removes it through the leader (`/v1/operator/raft/peer`). `apply` does this only when the healthy remaining servers, without the leaving one, are a majority of the configuration.

Otherwise `apply` does not stop the server, and the `apply` fails. Then do the following:

1. If the agent of the server is not running, start it again, so that the cluster has its leader back.
2. Find out from the log of the agent why the server did not leave.
3. Run `apply` again.

### What the uninstall removes

The uninstall removes these things from a node:

- The [programs](host-packages-and-scripts.md#programs) of the deployer, with and without `purge_data`.
- On Linux, the service, `norca.hcl`, the TLS files, the binary, what the deployer added for [libvirt](libvirt.md), and `/var/lib/norca-deployer`.
- On Windows, the service, the binary, the configuration, the TLS files and `C:\ProgramData\norca-deployer`.

The uninstall removes `norca.hcl` last. So if an uninstall breaks off, the next `apply` finds this file and goes on.

With `purge_data`, the uninstall also deletes the data directory, the log directory and the application directory. On Linux, it unmounts the allocation mounts before it deletes the data directory.

On Linux, the uninstall also kills what the agent leaves running when it stops, because the service keeps the task executors and log plugins over a restart of the agent. With cgroup v2, it also kills what still runs in the cgroups of the tasks of the agent.

On Windows, a directory can still be there after the deletion, for example because a file in it is open. Then the uninstall fails, and the error names the directory.

Host packages, CNI plugins, sysctl and firewall settings are left in place. With firewalld, the record of the ports that the deployer opened (`/var/lib/norca-deployer/firewalld`) stays with the rules. So the deployer still knows its own ports if you add the node again.

### A machine that is gone for good

Do not use `unreachable: true` for a machine that may come back. If it comes back, its agent joins the cluster again.

If a machine is gone for good, because it was deleted or its disk was wiped, set `unreachable: true` in its entry, and take `purge_data` out of it:

```yaml
inventory:
  decommission:
    - hostname: norca-worker-05
      unreachable: true     # the machine is gone; nothing to uninstall
```

`apply` then takes the machine out of the cluster without a connection to it, and remembers it as removed. Nothing is uninstalled.

This also works for a node that is not in the list of installed nodes. The first `apply` with the entry looks for the `hostname` in the cluster. If the cluster does not know this name, the output says so.

- A client is drained and purged.
- A server marked `unreachable` is removed from Raft and Serf. The removal from Raft goes through the leader, which needs the quorum of the remaining servers.

## Replacing a node

To replace a machine under the same name, decommission the old node in one `apply`. For the next one, remove its entry from `inventory.decommission` and add the new machine. The deployer refuses a plan in which both have the same name or address. To change the role of a node, do the same: decommission it, and then add it with the new role.

### Replacing servers

Do not replace all servers in one `apply`. If no voter of the plan runs while `inventory.decommission` lists servers, the deployer refuses the `apply` before the first change. Without this check, the new servers bootstrap a second, empty cluster, and the decommission then uninstalls the servers that hold the state of the cluster. Servers that are marked `unreachable: true`, because they are gone for good, do not count.

Add the new servers first, and then remove the old ones:

1. Add the new servers to `masters` while the old ones are still there, and run `apply`. The new servers join the running cluster.
2. Move the old servers to `inventory.decommission`, and run `apply` again.

## Renaming a node

A rename is not a removal. To rename a node, use two applies:

1. Take the node out of `masters`/`clients`, list its old name under `inventory.decommission`, and run `apply`. This uninstalls Norca from the node.
2. Remove the entry of the old name, add the node under the new name, and run `apply` again.

The deployer refuses two other ways:

- The `hostname` of an installed node changes in the plan while its host stays. `apply` stops before anything changes and names the node as renamed.
- The host of a decommission entry is the host of a node of the plan. Without this check, the decommission uninstalls Norca from the node that runs under the new name.

An entry with `unreachable: true` that has only the `hostname` is not refused, because it uninstalls nothing and takes the old node out of the cluster by its name. So you can decommission a machine that is gone for good after a new node got its address.
