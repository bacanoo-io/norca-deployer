# One Region over Several Datacenters

A region can span several datacenters, for example the availability zones of a cloud region or the buildings of a campus. In such a region:

- The servers form one Raft cluster across the datacenters.
- The clients of every datacenter run jobs.
- The native service catalog knows the datacenter of every instance, and it can prefer the datacenter of the caller.
- The system bus of the servers is replicated over the datacenters. It carries the event stream, the Consul KV and the usage reports of the autoscaler.

The example plan is [multi-datacenter.yaml](../examples/nodes/multi-datacenter.yaml), or [multi-datacenter.hcl](../examples/nodes/multi-datacenter.hcl) in HCL, with the stack as a block. It also runs a NATS cluster with one server per datacenter, as an example of a stateful service that is spread over the datacenters.

```mermaid
flowchart LR
    subgraph A["eu-a"]
        SA["server"]
        CA["clients"]
        NA["NATS server"]
    end
    subgraph B["eu-b"]
        SB["server"]
        CB["clients"]
        NB["NATS server"]
    end
    subgraph C["eu-c"]
        SC["server"]
        CC["clients"]
        NC["NATS server"]
    end
    SA ---|"Raft, Serf over the VPN"| SB
    SB --- SC
    SC --- SA
    NA ---|"routes :6222"| NB
    NB --- NC
    NC --- NA
    SA -.-|"system bus :4650 (events NORCA_EVENTS_eu)"| SB
```

## Datacenters or regions

Raft needs a majority of the servers to answer quickly. Across long distances, use [regions](multi-region.md).

| | Datacenters of one region | Regions |
| --- | --- | --- |
| Distance | Low latency (a few ms round trip) | Any (other cities, clouds) |
| Servers | One Raft cluster over all datacenters | One Raft cluster per region |
| Jobs | One job places over the datacenters (`datacenters = [...]`, `spread`) | One job per region. Each job is submitted on its own, and job-file variables carry the differences |
| Failure of a site | The region keeps running while a majority of the servers is up | Only that region stops |
| Service discovery | One catalog. Lookups can prefer the datacenter of the caller | One catalog per region. A lookup finds only the services of its own region |
| NATS | One cluster, with routes between the datacenters | One cluster per region |

## Servers and clients

- With three datacenters, put one server into each. The Raft quorum is then 2 of 3, so the region survives the loss of a whole datacenter. With two datacenters, the loss of one can take the majority with it. In this case use a third site as a tie-breaker, which can be a small one with only a server.
- Every node names its datacenter (`datacenter: eu-b`). `metadata.datacenter` is the default for nodes that name none.
- `cluster_interface: wg0` names the network card on the network between the datacenters, which is usually a VPN. The deployer reads the address of each node on this card, and the agents listen on this address and tell it to the others. If the provider makes the network and names its card, set `cluster_network` of the `network` section to the range of the network, for example `10.10.0.0/16`. The deployer then finds the address by the range. If a datacenter has a range of its own, set `cluster_network` on its nodes. `cluster_address` gives the address itself. All servers join each other over it, so the addresses of the servers must stay the same ([the address of a node](networking-and-tuning.md#the-address-of-a-node)).
- A `raft_multiplier` above 1 relaxes the Raft timing, for datacenters that are farther apart than a LAN.
- Put common client settings into `client_defaults`, and the labels of one node, such as its rack, into the `client_settings.meta` of the node ([node labels](node-labels-and-pools.md)).

### The heartbeat after the loss of a datacenter

If a datacenter is lost with its server, the clients that talked to that server wait for the RPC timeout (about 30s) before they send a heartbeat to another server. Set a `heartbeat_grace` that is longer than this timeout on the servers (`server_settings.extra: heartbeat_grace = "60s"`).

Without such a grace, these healthy nodes are marked down and their allocations are replaced. A NATS server that is replaced in this way starts with an empty store. The price of the grace is that a node that really failed is noticed later.

## Firewall

`cluster_cidrs` must cover the cluster network of every datacenter, for example the VPN `10.10.0.0/16`. It covers RPC and Serf between the servers, the connections of the clients to the servers, and the allocation ports between the datacenters.

Static ports of workloads that are reached across datacenters go into `extra_ports`. For NATS these are the client port 4222 and the route port 6222 ([networking](networking-and-tuning.md#firewall)).

## Placing jobs over the datacenters

```hcl
job "web" {
  datacenters = ["eu-a", "eu-b", "eu-c"]

  group "web" {
    count = 6

    # Even spread over the datacenters.
    spread {
      attribute = "${node.datacenter}"
    }
  }
}
```

For stateful services with one instance per datacenter, the `separate` block of Norca keeps the instances apart by a node attribute. The `selector` of the block is required, and it names the allocations by their `meta`:

```hcl
job "db" {
  meta {
    app = "db"
  }

  group "db" {
    count = 3

    separate {
      scope    = "${node.datacenter}"
      required = true      # false: a preference
      selector {
        app = "db"         # the instances of this job
      }
    }
  }
}
```

## Service discovery across the datacenters

The datacenter is the failure domain, so model every availability zone, rack or site as one datacenter.

Every service registration carries the datacenter of the node that made it, and the native service catalog works without Consul. So you find the instances of a service that run in several datacenters through one catalog.

We recommend that a consumer does not send every request to any instance. With a `discovery` block on the service, the catalog answers with the healthy instances of the datacenter of the caller first:

```hcl
service {
  name     = "api"
  port     = "http"
  provider = "nomad"

  discovery {
    prefer            = "datacenter"   # the caller's datacenter first, then the rest of the region
    min_local         = 2              # take the rest of the region while fewer than 2 are local
    overflow_fraction = 0.2            # ... or fewer than 20% of all instances are local
  }
}
```

These interfaces apply the block:

- The built-in DNS.
- The templates and the Task API of a workload.
- `GET /v1/service/:name?near=self`.
- The Consul-compatible API with `?near=_agent`.
- The sidecar upstreams of native mTLS.

Tools that read the whole catalog (the Traefik `nomad` provider, Prometheus service discovery) receive every instance. So run one Traefik per datacenter, with `datacenters` set to that datacenter. [Topology-aware routing](https://bacanoo-io.github.io/norca-doc/docs/features/service-discovery/topology/) has the rules and the default of the overflow fraction.

[External services](https://bacanoo-io.github.io/norca-doc/docs/features/service-discovery/external-services/) that are declared in a file can choose by datacenter which node runs their health checks. `checked_by { datacenters = ["eu-a*"] }` picks a client of a matching datacenter (and node pool), and if this client fails, another one takes over.

## NATS across the datacenters (an example)

NATS is an example of a stateful service with one instance per datacenter, and the example plan runs it. The `nats` module of the global registry is in the stack of the `rigger` section, and it runs one NATS server per datacenter:

| Value of the module | Meaning |
| --- | --- |
| `datacenters = ["eu-a", "eu-b", "eu-c"]`, `count = 3` | Three servers |
| `separate_scope = "$${node.datacenter}"`, `separate_required = true` | One server per datacenter, and one per node (`distinct_hosts`). `$$` leaves the reference to the scheduler |
| `jetstream_enabled = true` | Streams and KV buckets. With 3 replicas they keep a majority without one datacenter |
| `jetstream_unique_tag = "dc"` | Every server has the tag `dc:<datacenter>`, and the replicas of every stream go to different datacenters, also if there are more servers than datacenters |
| `cluster_compression = "s2_auto"` | The routes are compressed by their round trip time: more between datacenters, little inside one |
| `auth_mode = "userpass"`, `users` | Users in accounts. Their passwords are the secrets `nats/users/<user>` |

The servers find each other through the native service catalog (`<job>-cluster`) and connect with routes on port 6222. Clients connect to any server on port 4222, and the service `nats` lists the servers.

The deployer prepares everything that the module reads before the stack is applied:

```yaml
secrets:
  bootstrap:
    - path: nats/users/app
      items: {password: "!generate:nats-app"}       # generated once, kept locally
```

The passwords of the users are in `.norca-deployer/generated/<name>` on the machine of the operator, for the applications that connect.

## The system bus

The servers have an embedded NATS with JetStream, and the servers of a region form one NATS cluster, which is the system bus. It carries the traffic of Norca itself:

| What | Where on the bus |
| --- | --- |
| The event stream of the region | Stream `NORCA_EVENTS_<region>`, 72 hours by default |
| The Consul KV of the Consul-compatible API (backend `auto`) | Key-value bucket `consul-kv`, which every node of the region shares |
| The task group usage that the clients report to the autoscaler and the metrics store | Stream `NORCA_TELEMETRY_<region>`, 1 hour |
| The logs of the operations of Rigger | Stream `NORCA_RIGGER_LOGS_<region>`, 30 days and 256 MiB by default |
| The bundles of Rigger that are imported into the cluster | An object store, 1 GiB by default |

Every stream and the bucket have one replica per server, up to three. With one server per datacenter, every datacenter holds a copy, and a majority stays after the loss of one.

The bus is not a broker for applications. They keep their own NATS, as in the example above. [System bus](https://bacanoo-io.github.io/norca-doc/docs/features/system-bus/) describes them.

### The event stream

The leader publishes the event stream of the region on the bus. The events are about jobs, deployments, evaluations, allocations, nodes, services, scaling and other changes.

- The subjects are `norca.<region>.<namespace>.<topic>`, for example `norca.eu.default.Allocation`. Events without a namespace have `_` in its place, such as `norca.eu._.Node`.
- The stream `NORCA_EVENTS_<region>` has one replica per server (up to three), so the event history survives the loss of a datacenter. An event is delivered at least once, with a stable message ID for deduplication. A new leader continues after the newest event of the stream.
- The stream keeps 72 hours and 1 GiB by default and drops the oldest events first. It is compressed with S2. The limits are in the `bus` block of the servers, which you set with `extra`. Do this only if the plan has no section [`bus`](configuration.md#bus), because the servers must not get two `bus` blocks.
- The routes between the servers use `network.ports.bus_cluster` (4650), and consumers connect to `network.ports.bus` (4649). With `apply_firewall_rules`, both ports are opened to `cluster_cidrs`.
- A consumer needs an ACL token whose policy has a `cdc` rule, for example [events-reader.hcl](../examples/nodes/policies/events-reader.hcl). This file is for the region `eu-central`. Write the name of your region into its `receive` rule.

```sh
nats --server tls://10.10.1.10:4649 --tlsca certs/norca-ca.pem --user "$TOKEN" \
  sub 'norca.eu.>'
norca operator bus status               # streams, routes and JetStream state of a server
```

The address must be that of a server, because only the servers have the bus. `certs/norca-ca.pem` is the CA that the deployer made, next to the plan. If the plan names your own CA in `security.pki.ca_cert_path`, use that file instead.

## When a datacenter fails

| Component | Behavior with eu-b down |
| --- | --- |
| Norca servers | Two of three remain, so leader election and scheduling continue. If the lost server was the leader, the new leader waits up to 5 minutes (failover heartbeat TTL) before it marks the nodes of eu-b down |
| Clients in eu-a, eu-c | The clients that were connected to the lost server switch to another one. `heartbeat_grace` keeps them from being marked down in the meantime |
| Jobs | The allocations of eu-b are rescheduled to eu-a and eu-c (within the limits of `datacenters`, `spread` and `separate`) |
| Service lookups | The lookups stop returning the instances of eu-b when their health checks fail or their nodes are marked down. Consumers in eu-a and eu-c with `prefer = "datacenter"` keep using the instances of their own datacenter, and the others are served from the rest of the region |
| NATS | Two servers remain. JetStream streams with 3 replicas keep their majority |
| System bus | Two of three replicas of every stream and of the Consul KV bucket remain. So events, usage reports and the Consul KV keep working, and the leader (or a new one) keeps publishing |

While eu-b is down, `separate_required: true` keeps the third NATS server pending and does not put two NATS servers into one datacenter. The third server is placed again when eu-b comes back.

## Operations

- Servers restart one at a time in a rollout, so every datacenter keeps its share of the quorum. `upgrade.max_parallel_clients` limits the clients that restart together across all datacenters.
- To add a datacenter, add its nodes with their `datacenter`, extend `cluster_cidrs` if this is needed, and add the datacenter to the `datacenters` of the jobs and of the modules of the stack. Keep the number of servers odd (3 or 5).
- To remove nodes, move them to `inventory.decommission` ([adding and removing nodes](adding-and-removing-nodes.md)).

## Tested in the lab

The `multidc` case of the `norca-lab` repository runs this plan on three VMs, one per datacenter. It has three Raft peers, NATS with one server per datacenter, and the system bus over the three servers with the event stream in three replicas.

The case then powers one datacenter off. A leader remains, a job is scheduled, and the events of the job reach the stream on the other two servers. After the datacenter is started again, everything is back.
