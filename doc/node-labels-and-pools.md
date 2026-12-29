# Node Labels, Pools and Resources

The scheduler places allocations by the attributes of the nodes. The deployer sets the attributes that belong to the node's configuration (`norca.hcl`); changing them restarts the client agents one at a time, and the allocations keep running.

## Labels: meta and node class

Norca has no separate tag field: node labels are `meta` entries, key and value. Jobs use them in `constraint`, `affinity`, `spread` and `separate` blocks as `${meta.<key>}`, the class as `${node.class}`:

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

Meta keys may contain letters, digits, `_`, `.` and `-`. The datacenter (`datacenter`) and the region are attributes of their own (`${node.datacenter}`).

## Defaults for all clients

`client_defaults` takes the same keys as `client_settings` and is merged into every node that runs a client (the clients, and the servers with `client_settings`):

- a value of the node wins when it is set;
- `meta` entries are merged by key, the node's entries win;
- lists (`drivers`, `host_networks`, `custom_host_volumes`) and blocks (`reserved`, `drain_on_shutdown`, `native_app_volumes`) come from the defaults only when the node has none;
- `driver_options` is merged by driver: the block of a driver that the node sets replaces the one of the defaults, so a node can refuse what the defaults allow;
- booleans (`enable_raw_exec`) are on when either turns them on.

For nodes of an [inventory directory](inventory.md#which-value-counts) the last three rules differ: a written `false` or an empty list of the node wins, and blocks are joined key by key.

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

A node can be kept out of the [rebalancer](configuration.md#rebalancer) with a meta entry; the rebalancer never drains a node that has it, whatever its `trigger` is:

```yaml
client_settings:
  meta:
    norca.rebalance.protect: "true"
```

A node of the plan can stand by for node groups, so that they buy no node for their minimum and headroom while it is ready. Name the groups in its `meta`, separated by commas:

```yaml
client_settings:
  node_pool: workers
  meta:
    norca.scale_standby: "workers-dc-a, batch-dc-a"
```

The groups must be in the node pool and datacenter of the node. Set it on single nodes, not in `client_defaults`: there every client of the plan would stand by.

## Node pools

`client_settings.node_pool` puts a node into a pool; a pool is created when the first node of it registers. `node_pools` adds a description and meta:

```yaml
node_pools:
  - name: apps
    description: Linux application nodes
    meta:
      owner: platform
```

The pools are written after the cluster is up, in the region of the plan, and again only when they change. **Scheduler settings of a pool (`scheduler_config`) are not supported by Norca.**

**Jobs only run in their pool.** A job without `node_pool` runs in the pool `default`. When the clients are in another pool, set `node_pool` in the jobs and in the values of the modules (most modules have a `node_pool` variable), as the cluster example does.

## Host networks

A node with several networks (for example a public and a private interface) can name them, and job ports choose one:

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

`reserved` keeps CPU (MHz), memory and disk (MB) and ports for the operating system and for the services outside Norca (Docker, sshd, monitoring agents); the scheduler does not offer them to allocations. The disk is taken once from the size of the volume of the alloc dir:

```yaml
client_settings:
  reserved:
    cpu: 200
    memory: 512
    disk: 1024
    reserved_ports: "22,9100"
```

## Draining on shutdown

With `drain_on_shutdown`, stopping the agent (for example for a reboot) drains the node first, so its allocations move before it goes away:

```yaml
client_settings:
  drain_on_shutdown:
    deadline: 30m            # default 1h
    force: false
    ignore_system_jobs: false
```

The agent drains the node when it leaves gracefully, on SIGINT. The deployer writes `leave_on_interrupt = true` into
the `norca.hcl` of such a client, and the service stops the agent with SIGINT: `systemctl stop norca`,
`rc-service norca stop` and a reboot drain the node. The agent waits for the drain before it exits: after the
deadline and a 5 second margin it stops waiting; with `force` it waits up to the `max_kill_timeout` of the client
(30s by default, see [`client_settings.max_kill_timeout`](configuration.md#client_settings)); with `deadline: "0"` it waits until the drain ends. A second SIGINT or SIGTERM ends the wait at once. When the
agent starts again and the drain was its own, it marks the node eligible again.

The restarts of the deployer (`apply`, `upgrade`, `gitops`) are rolling and do not drain: they set the flag file
`/run/norca/restart-without-drain` before the restart, and the stop of the service sends SIGTERM instead of SIGINT
when the flag is there. The agent ends at once, with exit status 1; systemd and OpenRC do not count this as a
crash, because the stop was asked for, and start the agent once. The start removes a flag that was left. A
`systemctl restart norca` by hand drains the node, like a stop.

The stop timeout of the service covers the drain: the deadline and 2 minutes, or 2 minutes and the
`max_kill_timeout` with `force` (the key of `client_settings`, else a literal `max_kill_timeout` in its `extra`), and no limit with `deadline: "0"` (`TimeoutStopSec=infinity`; one year in the
OpenRC script). Every other node keeps 90 seconds, and a master at least its `worker_shutdown_timeout` and a
minute. When the stop timeout runs out, systemd sends SIGINT once more, which ends the agent, and SIGKILL after the
same time again.

Masters do not drain on shutdown: the drain needs `leave_on_interrupt`, which would make the server leave Raft on
every stop. `drain_on_shutdown` in the `client_settings` of a master is an error; a master does not take it from
`client_defaults`, and `validate` warns, naming the masters that run a client. Windows clients get no
`leave_on_interrupt` either, because a Windows service has a single stop, which the deployer's restart sends too;
`validate` warns about them.

Scaled nodes ([machines of node scaling](node-scaling-machines.md)) get the same: the install script of their machines writes the unit
(or the OpenRC script) of an inventory client, with the stop timeout of the drain, and the agent template of
`node_scaling.client` merged with `client_defaults` gets `leave_on_interrupt = true` with `drain_on_shutdown`.

> [!NOTE]
> The first `apply` after an upgrade of the deployer changes the unit (or the OpenRC script) of every Linux node,
> so it restarts each agent once, rolling as usual, with SIGTERM and no drain. The workloads keep running
> (`KillMode=process`). The clients with `drain_on_shutdown` also get `leave_on_interrupt` in `norca.hcl` in the
> same restart.

## Dynamic ports

`network.dynamic_ports` sets the range of the dynamic allocation ports on all clients, and the firewall opens the same range ([Networking and tuning](networking-and-tuning.md#firewall)):

```yaml
network:
  dynamic_ports:
    min: 21000
    max: 29000
```

Without it the agents keep their default range 20000-32000 and the configuration is not changed.

## Settings the deployer does not model

`client_settings.extra` and `server_settings.extra` are appended inside the client or server block of `norca.hcl`, for keys such as `gc_interval`, `cpu_total_compute` or `num_schedulers`. The blocks of Norca that the plan has sections for are written from those sections, which the deployer checks: on the servers [`mtls`](configuration.md#mtls), [`keyring`](configuration.md#keyring), [`admission`](configuration.md#admission), [`autoscaler`](configuration.md#autoscaler), [`native_service_discovery`](configuration.md#native_service_discovery), [`rigger.server`](configuration.md#riggerserver), [`secrets.server`](configuration.md#secretsserver), `backup`, `metrics_store`, `bus` and [`rebalancer`](configuration.md#rebalancer); on the clients the [Norca blocks of `client_settings`](configuration.md#client-blocks-of-norca). Do not write those blocks in `extra` as well:

```yaml
client_settings:
  extra: |
    gc_interval       = "1m"
    cpu_total_compute = 8000
```

In an HCL plan the settings are the body of an `extra` block ([content keys](configuration.md#content-and-reference-keys)):

```hcl
client_settings {
  extra {
    gc_interval       = "1m"
    cpu_total_compute = 8000
  }
}
```

**The deployer does not check these lines**; a mistake shows up when the agent starts (and stops the rollout).
