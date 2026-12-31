# Node Labels, Pools and Resources

The scheduler places allocations by the attributes of the nodes, and the deployer sets those attributes that belong to the configuration of a node. They are in `norca.hcl`. If you change them, the client agents restart in batches of `upgrade.max_parallel_clients` (one at a time by default), and the allocations keep running.

## Labels: meta and node class

Norca has no separate field for tags. The labels of a node are its `meta` entries, each with a key and a value. Jobs use a label in `constraint`, `affinity`, `spread` and `separate` blocks as `${meta.<key>}`, and the class of the node as `${node.class}`:

```yaml
inventory:
  clients:
    - host: 10.8.0.20
      hostname: worker-01
      client_settings:
        node_class: general
        meta:
          rack: r1
          storage: ssd
```

```hcl
# in a job
constraint {
  attribute = "${meta.storage}"
  value     = "ssd"
}
spread {
  attribute = "${meta.rack}"
}
```

A meta key can have letters, digits, `_`, `.` and `-`. The datacenter (`datacenter`) and the region are attributes of their own (`${node.datacenter}`).

## Defaults for all clients

`client_defaults` takes the same keys as `client_settings`. The deployer merges it into every node that runs a client, that is, the clients and the servers with `client_settings`. These rules apply:

- If the node sets a value, the value of the node wins.
- `meta` entries are merged by key, and the entries of the node win.
- Lists (`drivers`, `host_networks`, `custom_host_volumes`) and blocks (`reserved`, `drain_on_shutdown`, `native_app_volumes`) come from the defaults only if the node has none.
- `driver_options` is merged by driver. The block of a driver that the node sets replaces the block of the defaults, so a node can refuse what the defaults allow.
- Booleans (`enable_raw_exec`) are on if the node or the defaults turn them on.

For nodes of an [inventory directory](inventory.md#which-value-counts), the last three rules differ. A written `false` or an empty list of the node wins, and blocks are joined key by key.

```yaml
client_defaults:
  node_pool: apps
  meta:
    environment: production
  reserved:
    cpu: 200
    memory: 512
```

`norca-deployer plan --offline` prints the resulting labels of every node. `norca-deployer plan` prints only the names of the `meta` keys, because a value can be a secret.

You can keep a node out of the [rebalancer](configuration.md#rebalancer) with a meta entry. The rebalancer never drains a node that has this entry, whatever the `trigger` of the rebalancer is:

```yaml
client_settings:
  meta:
    norca.rebalance.protect: "true"
```

A node of the plan can stand by for node groups, so that they buy no node for their minimum and headroom while this node is ready. Name the groups in the `meta` of the node, separated by commas:

```yaml
client_settings:
  node_pool: workers
  meta:
    norca.scale_standby: "workers-dc-a, batch-dc-a"
```

The groups must be in the node pool and the datacenter of the node. Set this entry on single nodes and not in `client_defaults`, because there it makes every client of the plan stand by.

## Node pools

`client_settings.node_pool` puts a node into a pool. A pool is created when its first node registers. `node_pools` adds a description and meta:

```yaml
node_pools:
  - name: apps
    description: Linux application nodes
    meta:
      owner: platform
```

`apply` writes the pools after the cluster is up, in the region of the plan. It writes them again only when they change. Norca does not support a scheduler configuration of a pool (`scheduler_config`).

Jobs run only in their pool. A job without `node_pool` runs in the pool `default`. If the clients are in another pool, set `node_pool` in the jobs and in the values of the modules, as the cluster example does. Most modules have a `node_pool` variable.

### Select nodes by their pool

The blocks [`libvirt`](libvirt.md), [`vm`](libvirt.md#the-vm-driver) and [`storage`](storage.md) of the plan select nodes. With many machines, a list of names in `hosts` is long and easy to forget. Write the node pool in `node_pools` in its place:

```yaml
libvirt:
  node_pools: [kvm]
vm:
  node_pools: [kvm]
  pools:
    - name: local
      path: /srv/vms
storage:
  - name: vms
    node_pools: [kvm]
    hosts: [server-01]          # hosts still works, and it adds this node
    mount: /srv/vms
```

`hosts` and `node_pools` together select the nodes that are in `hosts`, and the nodes that are in one of the pools. If a block has neither, it selects its default, for example all clients for `libvirt`. The roles of `libvirt` count for both keys.

The deployer takes the pool from the plan and does not ask the cluster:

- The pool of a node is its `client_settings.node_pool`, also if the value comes from `client_defaults` or from the defaults of an [inventory directory](inventory.md#one-block-for-many-machines).
- A client without `node_pool` is in the pool `default`.
- A server without `client_settings` runs no client, so it is in no pool.
- A `node_pool` that you write in `extra` does not count here.
- The machines of [node scaling](node-scaling-machines.md) are not in the inventory. No block selects them, also if they are in the same pool.

A block leaves out a node of a pool that it cannot take. For all three blocks, this is a Windows node. `libvirt` leaves out the nodes that are not in its `roles`, and `vm` leaves out a node whose `arch` is not `amd64`. If you name such a node in `hosts`, this is still an error.

These are errors of `validate`:

- No node of the inventory is in the pool. The error names some of the pools that have nodes.
- The pool has nodes, but the block can take none of them.
- `vm.node_pools` has a node that `libvirt` does not select.

`validate` and `plan` show how many nodes each block selects, with the first names, and how many nodes it leaves out:

```text
Selected Nodes:
  - libvirt: 412 nodes (kvm-001, kvm-002, kvm-003, kvm-004, kvm-005 and 407 more). Left out of its pools: 2 (Windows)
  - vm: 412 nodes (kvm-001, kvm-002, kvm-003, kvm-004, kvm-005 and 407 more). Left out of its pools: 2 (Windows)
  - storage[vms]: 413 nodes (server-01, kvm-001, kvm-002, kvm-003, kvm-004 and 408 more). Left out of its pools: 2 (Windows)
```

With `-o json`, `selected_nodes` has the names of all these nodes.

> [!IMPORTANT]
> A new machine in the pool gets all blocks of the pool with the next `apply`. For `storage`, this means that an empty disk is formatted. `plan` shows it as `FORMATS` first.

If you change `node_pool` of a node, the node leaves the blocks of the old pool and enters those of the new one. This is the same as a change in `hosts`: `apply` stops while VMs have disks in a [pool of the VM driver](libvirt.md#the-directory-of-a-pool) that leaves, and a file system stays mounted with everything in it.

## Host networks

If a node has several networks (for example a public and a private interface), you can name them in the plan, and the ports of a job choose one:

```yaml
client_settings:
  host_networks:
    - name: public
      interface: eth0          # or cidr: 203.0.113.0/24
      reserved_ports: "22"
```

```hcl
# in a job
network {
  port "http" {
    static       = 443
    host_network = "public"
  }
}
```

## Reserved resources

`reserved` keeps CPU (MHz), memory and disk (MB) and ports for the operating system and for the services outside of Norca (Docker, sshd, monitoring agents). The scheduler does not offer them to allocations. The disk is subtracted once from the size of the volume that has the alloc dir:

```yaml
client_settings:
  reserved:
    cpu: 200
    memory: 512
    disk: 1024
    reserved_ports: "22,9100"
```

## Draining on shutdown

With `drain_on_shutdown`, the agent drains the node first when you stop the agent, for example for a reboot. So the allocations of the node move before the node goes away:

```yaml
client_settings:
  drain_on_shutdown:
    deadline: 30m            # default 1h
    force: false
    ignore_system_jobs: false
```

The agent drains the node when it leaves gracefully, on SIGINT. So the deployer writes `leave_on_interrupt = true` into the `norca.hcl` of such a client, and the service stops the agent with SIGINT. `systemctl stop norca`, `rc-service norca stop` and a reboot then drain the node.

The agent waits for the drain before it exits:

- With a deadline, it stops waiting after the deadline and a margin of 5 seconds.
- With `force`, it waits up to the `max_kill_timeout` of the client (30s by default, 5m on a VM host, see [`client_settings.max_kill_timeout`](configuration.md#client_settings)) and the same margin of 5 seconds.
- With `deadline: "0"`, it waits until the drain ends.

A second SIGINT or SIGTERM ends the wait at once. When the agent starts again and the drain was its own, it marks the node eligible again.

The restarts of `apply` are rolling and do not drain. Before the restart, the deployer sets the flag file `/run/norca/restart-without-drain`. If the flag is there, the stop of the service sends SIGTERM instead of SIGINT, and the agent ends at once with exit status 1. systemd and OpenRC do not count this as a crash, because the stop was asked for, and they start the agent once. The start removes a flag that was left. If you run `systemctl restart norca` by hand, it drains the node, as a stop does.

The stop timeout of the service covers the drain:

- With a deadline, it is the deadline and 2 minutes.
- With `force`, it is 2 minutes and the `max_kill_timeout`. This is the key of `client_settings`, or else a literal `max_kill_timeout` in the `extra` of `client_settings`. Without both, it is the default.
- With `deadline: "0"`, there is no limit (`TimeoutStopSec=infinity`, and one year in the OpenRC script).

Every other node keeps 90 seconds, and a master has at least its `worker_shutdown_timeout` and a minute. If the stop timeout runs out, systemd sends SIGINT once more, which ends the agent. After the same time again, it sends SIGKILL.

Masters do not drain on shutdown. The drain needs `leave_on_interrupt`, and with it the server leaves Raft on every stop. So the deployer refuses `drain_on_shutdown` in the `client_settings` of a master. A master does not take it from `client_defaults` either, and `validate` warns about this with the names of the masters that run a client.

Windows clients get no `leave_on_interrupt` either, because a Windows service has a single stop, which the restart of the deployer sends too. `validate` warns about these clients.

Scaled nodes ([machines of node scaling](node-scaling-machines.md)) get the same as a client of the inventory. The install script of their machines writes the same unit (or the same OpenRC script), with the stop timeout of the drain. Their agent template is `node_scaling.client` merged with `client_defaults`. With `drain_on_shutdown`, the template gets `leave_on_interrupt = true`.

> [!NOTE]
> The first `apply` after an upgrade of the deployer changes the unit (or the OpenRC script) of every Linux node. So it restarts each agent once, rolling as usual, with SIGTERM and no drain. The workloads keep running (`KillMode=process`). The clients with `drain_on_shutdown` also get `leave_on_interrupt` in `norca.hcl` in the same restart.

## Dynamic ports

`network.dynamic_ports` sets the range of the dynamic ports of allocations on all clients. The firewall opens the same range ([Networking and tuning](networking-and-tuning.md#firewall)):

```yaml
network:
  dynamic_ports:
    min: 21000
    max: 29000
```

Without it, the agents keep their default range 20000-32000 and the configuration does not change.

## Settings the deployer does not model

The deployer appends `client_settings.extra` and `server_settings.extra` inside the client or server block of `norca.hcl`. Use them for keys such as `gc_interval`, `cpu_total_compute` or `num_schedulers`.

Some blocks of Norca have a section in the plan. The deployer checks these sections and writes the blocks from them, so do not write these blocks in `extra` as well:

- On the servers, they are [`mtls`](configuration.md#mtls), [`keyring`](configuration.md#keyring), [`admission`](configuration.md#admission), [`autoscaler`](configuration.md#autoscaler), [`native_service_discovery`](configuration.md#native_service_discovery), [`rigger.server`](configuration.md#riggerserver), [`secrets.server`](configuration.md#secretsserver), `backup`, `metrics_store`, `bus` and [`rebalancer`](configuration.md#rebalancer).
- On the clients, they are the [Norca blocks of `client_settings`](configuration.md#client-blocks-of-norca).

This is an example of `extra`:

```yaml
client_settings:
  extra: |
    gc_interval       = "1m"
    cpu_total_compute = 8000
```

In an HCL plan, these keys are the body of an `extra` block ([content keys](configuration.md#content-and-reference-keys)):

```hcl
client_settings {
  extra {
    gc_interval       = "1m"
    cpu_total_compute = 8000
  }
}
```

The deployer checks almost nothing in these lines. In the `extra` of `client_settings` it refuses only `options`, a `max_kill_timeout` that `client_settings` also has, and a NUL byte. A mistake shows up when the agent starts, and the rollout then stops.
