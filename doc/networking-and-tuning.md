# Networking and Tuning

This page describes the addresses and ports of the nodes, the firewall rules, the kernel tuning, the names in `/etc/hosts`, the DNS forwarding for Consul, the CNI plugins, the drivers, and the paths and volumes.

## Addresses

| Setting | Effect |
| --- | --- |
| `node.host` | The SSH address of the node |
| `node.cluster_address` | The address that the other nodes use, for example a VPN address. See [The address of a node](#the-address-of-a-node) |
| `node.cluster_interface` | The network card with that address, in place of the address, for example `wg0` |
| `node.cluster_network` | The range of the network with that address, in place of the address, for example `10.8.0.0/16` |
| `network.cluster_network` | The same range for all nodes, and for the machines of the node scaling operator |
| `network.bind_address` | The listen address of HTTP, RPC and Serf. If it is empty (the default), each node listens only on its address in the cluster. HTTP also listens on `127.0.0.1`, which the calls of the deployer on the node use, unless the address is a wildcard (`0.0.0.0`, `::`) or `127.0.0.1`. With a wildcard and a network card or a range in the plan, Serf listens only at the address of the card |
| `network.ports` | `http` 4646, `rpc` 4647, `serf` 4648 |

If `bind_address` is not set, the agent gets an `addresses` block. RPC and Serf then listen on the address of the node in the cluster. HTTP listens on that address and on `127.0.0.1`, which the local CLI and the deployer use. Nothing listens on other interfaces, such as a public one. In this case, the address must be an IP address, or the plan must tell its network card, by the name or by the range. `validate` reports a DNS name.

With `bind_address: 0.0.0.0`, the agent listens on every interface, and only the firewall decides who can connect. There is one exception. If the plan tells the network card of a node, by its name or by a range, Serf listens only at the address of that card, because the other servers must notice when the old address of a server is gone. If `apply` does not find the card, because a script of the plan makes it later, Serf listens on every interface until the next `apply`.

To join the cluster, every server lists all servers of the plan on the Serf port. The clients list the servers on the RPC port.

`client_settings.network_interface` selects the interface that the client uses for the addresses of allocations.

### The address of a node

Often the deployer reaches a machine on one address, and the other nodes reach it on another one, for example in a VPN. The second one is on a network card of the machine, and the deployer can read it there. The plan tells which one it is, by the range of the network or by the name of the card.

If the provider gives the cards their names, a card can be `ens5` on one machine and `enp7s0` on the next. Then the range of the private network is what you know. One line is enough for all machines:

```yaml
network:
  cluster_network: 10.8.0.0/16
```

The address of a node is then the one of the machine that is in this range, whatever the name of its card is. If one node is in another network, give this node its own `cluster_network`.

If you give the card its name yourself, for example `wg0` for WireGuard, name the card:

```hcl
# inventory/us-east/defaults.hcl
node {
  cluster_interface = "wg0"
}

# inventory/us-east/servers.hcl
masters {
  hostname = "us-east-server-1"
  host     = "server-1.example.com"
}
```

The first of these that a node has is its address in the cluster:

1. `cluster_address` of the node.
2. `cluster_interface` or `cluster_network` of the node, or of the [defaults](inventory.md#defaults) of an inventory directory. The name of a card is exact: `wg0` is not `wg01`.
3. `network.cluster_network` for all nodes. Or `network.interface_prefix`, `network.interface_suffix` or `network.vpn` with `enabled: true`: they select the first card whose name fits, for example `wg0` for the prefix `wg`.
4. `host`.

One place in the plan can tell the card in only one way. The deployer refuses these:

- a node with both `cluster_interface` and `cluster_network`,
- a file of defaults with both keys, also if they are in two of its blocks,
- a plan with `network.cluster_network` beside one of the other keys of `network` for the card.

A more specific place replaces the way of a more general one. For example, a node with its own `cluster_interface` takes that card, also if the defaults have `cluster_network`.

A card can have several addresses. The deployer takes the first IPv4 address in the order of the system. Addresses in `127.0.0.0/8` and `169.254.0.0/16` do not count.

#### The range of cluster_network

`cluster_network` is one IPv4 range. The deployer refuses an IPv6 range. It also refuses an address with a prefix, such as `10.8.0.11/16`, and the message has the right range. The network of the card itself can be larger or smaller than the range.

The bridges for containers do not count, because their addresses lead to no other machine. The deployer and the agent leave out these cards:

- `docker0` and `docker_gwbridge`,
- `br-` with twelve hexadecimal digits, which are the networks of Docker,
- `nomad`, which is the default name of the bridge that a Norca client makes.

All other cards count, also a bridge with another name, such as `virbr0`. If `cluster_interface` names a card, the deployer always uses it, whatever its name is.

#### Where the address is used

All these places take the same address:

| Place | Address |
| --- | --- |
| The address the agent listens on and tells the others | With a card, the file of the agent has a template and not the address. The agent finds the address when it starts |
| `retry_join` in the files of all nodes | The address of each server |
| The certificate of a server | The address, beside `host` |
| The names of the servers in `/etc/hosts` ([`hosts.servers`](#names-in-etchosts)) | The address of each server |
| [`deployer_nodes`](rigger.md#the-nodes-of-the-inventory) for the Rigger stack | The address of each node |
| The [firewall rules](#firewall) for the direct migration | The address of each node with a client, if its datacenter has no `migrate_cidrs` |
| The [migration address](libvirt.md#the-migration-address) of libvirt | The address, if the plan gives no other one |

`apply` reads the cards of all nodes before it changes anything. On Linux, it uses `ip` of iproute2 or of BusyBox. `plan` shows each address that it read, and where it is from:

```text
Addresses in the cluster:
  us-east-server-1   10.8.0.11 (wg0)
  us-east-web-1      10.8.0.21 (wg0)
```

With `cluster_network` it shows the card that has the address: `10.8.0.11 (enp7s0)`. `plan --offline` and `validate` connect to nothing, so they say `wg0, read at apply` or `10.8.0.0/16, read at apply`.

### When there is no address to use

- The card of `cluster_interface` is not there, or it has no IPv4 address. The run stops before its first change. The message names the cards that the machine has, with their addresses. So the card must exist before the first `apply`, and a script of the plan cannot make it. If a script makes the card, use `cluster_address`.
- No address of a machine is in `cluster_network`, or more than one of its cards has an address there. The run stops before its first change, also with `network.cluster_network`. The message names the cards of the machine with their addresses. So the network must exist before the first `apply`. If a script of the plan makes the card, for example for a tunnel, use `cluster_address` or one of the other keys of `network`. If two cards have addresses in the range, write a smaller range or `cluster_interface`. An agent that starts by itself does not stop in this case: it takes the first of these cards in the order of the system.
- No card fits `interface_prefix`, `interface_suffix` or `vpn` of `network`. The run goes on with the `host` of the node and warns. If a script of the plan makes the card, the next `apply` finds it. That `apply` changes the lists of the servers on all nodes, and the agents restart again. `cluster_address` avoids that. In one case the run stops: the node is a server whose `host` is a name, and the plan has `hosts.servers`, because `/etc/hosts` needs an IP address.
- Two nodes have the same address. The run stops and names both. This finds a wrong name such as `docker0`, which has the same address on most machines.
- The deployer cannot read the cards of a machine, for example because `ip` is missing. If the machine is a server, the run stops before its first change. If it is a client, the run leaves it out with an error.
- A client does not answer. The address of its last `apply` counts, from the [list of installed nodes](adding-and-removing-nodes.md#the-list-of-installed-nodes). If the list has none, the run leaves out the firewall rules for this client, and the Rigger stack gets its `host`. The run warns about both.

### When the address of a server changes

The addresses of servers must stay the same, because all nodes have the addresses of all servers in their files. So give a server a fixed address on its card, and not one that DHCP can change.

If a server has another address than before, `plan` and `apply` warn. The next `apply` writes the new address into these files, and all agents restart. Until then, the other nodes look for the server at its old address. An `apply --limit` gives the new address only to the selected nodes, and the warning says so. Run `apply` without `--limit` afterwards.

If you have to change the addresses of servers, change them one server at a time, with an `apply` after each. That `apply` restarts the server with the new address first, and waits until it votes again (see [Server restarts](how-apply-works.md#3-server-restarts)).

If the addresses of most servers changed together, the cluster has no leader, and `apply` stops before its first change. It names the servers with their old and their new addresses. Then:

1. Give the network cards the old addresses back. If the plan tells the addresses itself, with `cluster_address` or `host`, put the old ones into the plan too.
2. Run `apply`. The agents still have these addresses, so the servers find each other again.
3. Change the address of one server, run `apply`, and go on with the next one.

`plan` shows this stop too, but it looks for a leader only once. `apply` waits up to a minute, because an election can be on.

#### A cluster with two servers

With two servers, the cluster loses its leader as soon as one of them has another address, so the steps above do not help. Do this instead:

1. Give the machine of one server the new address beside the old one.
2. Write the new address into `cluster_address` of this server, and run `apply`.
3. Take the old address away from the machine.

Or add a third server first.

#### A first installation with wrong addresses

If a first installation had wrong addresses, the servers do not reach each other, so they never have a leader. There are no old addresses to go back to. Correct the plan and run `apply` again.

If all servers run and say that they belong to no cluster, `apply` stops their agents and starts all of them together as a new cluster. `plan` says so in a warning.

If one of the servers cannot say that, for example because its agent does not run, `apply` stops before its first change and names the agents that you have to stop by hand. With `--limit` it stops too. After that, run `apply` without `--limit`.

### When a server still answers at its old address

If the address of a server changes, the other servers must first give up the old one. As long as something answers for the server at its old address, they keep that address. This is so in two cases:

- The agents listen on every interface, that is, with `bind_address: 0.0.0.0` and without a network card or a range in the plan.
- The old address still leads to the machine, as behind NAT.

`apply` finds this out. It stops the agent of the server, waits until the other servers see it as failed, and starts it with its new address. With three servers this takes about 40 seconds, and with six or more servers up to 70 seconds. After two minutes, `apply` starts the agent in any case. It never does this with two servers at the same time.

While the agent is stopped:

- A cluster with one or two voters has no leader.
- If the server also runs a client, Norca can move its allocations to other nodes.

`apply` needs a management token that the servers accept to see what they know. Without it, the agent stays stopped for the whole two minutes.

### When the address of a running agent changes

An agent reads its own card only when it starts. Until its next start, it tells the others the address from its last start. So `apply` restarts the agent of a node if its card has another address now than when the agent last started. The reason in `plan` is `the address on its network card changed`. Clients restart in batches, as after any other change, and `apply` changes the firewall rules of the other nodes too.

The [list of installed nodes](adding-and-removing-nodes.md#the-list-of-installed-nodes) has the address with which each agent last started. Two cases follow from that:

- If the agent started by itself since then, for example with its machine, it has the new address already. The next `apply` does not know that and restarts it once more.
- If the list has no such address, for example because an older version of the deployer wrote it, nothing restarts for the address. The next `apply` writes it into the list.

After a restart of the machine, the card can have another name. With `cluster_network` the agent finds its address all the same, and this is no change for the deployer either.

If the agent starts and finds no address, what happens depends on the key:

- With `cluster_network`, the agent stops with the message `this machine has no address in the network 10.8.0.0/16`. Its service starts it again until there is an address.
- With `cluster_interface`, it does the same with the message `this machine has no address on the network card wg0`.
- With `interface_prefix`, `interface_suffix` or `vpn` of `network`, nothing stops the agent. A client can then tell the others a wrong address, until it starts again with the card.

### The addresses on scaled machines

The machines of the [node scaling operator](node-scaling-machines.md) are not in the inventory. `network.cluster_network` counts for them too, and their agent looks for its address in this range (see [The address of a scaled machine](node-scaling-machines.md#the-address-of-a-scaled-machine)). The keys of a node and the other keys of `network` for the card do not reach them.

With `hosts.servers`, their install script has the addresses of the servers from the last `apply`. If no `apply` on this machine has read the address of a server, `node-scaling install-script` stops for `cluster_interface` and `cluster_network`. For the other keys of `network`, it writes the `host` of the server and warns on stderr.

### The address and the firewall

The firewall can shut a node out. With `tuning.firewall.default_deny`, the servers accept other nodes only from `cluster_cidrs`. If the address that `apply` or `plan` finds on a network card is in none of these ranges, both name the node and its address in a warning. The run goes on. So look at `plan` before the first `apply`.

> [!NOTE]
> If the plan has `network.interface_prefix`, `interface_suffix` or `network.vpn`, look at `norca-deployer plan` before the first `apply` with a new version of the deployer. If it shows an address that you do not want, set `cluster_address`, which counts more than these keys.

## Firewall

With `tuning.apply_firewall_rules: true`, the deployer opens the Norca ports on Linux nodes. It does not configure the firewalls of Windows nodes, so manage them yourself.

```yaml
tuning:
  apply_firewall_rules: true
  open_ephemeral_ports: true
  firewall:
    cluster_cidrs: [10.8.0.0/24]               # the node network
    api_cidrs: [10.8.0.0/24, 192.0.2.0/24]     # operators, load balancers
    leafnode_cidrs: [198.51.100.7/32]          # leaf nodes of the bus; default: api_cidrs
    ephemeral_cidrs: [10.8.0.0/24]             # default: cluster_cidrs
    default_deny: true
```

| Port | Nodes | Allowed from |
| --- | --- | --- |
| TCP 4646 (HTTP API, UI) | Servers | `api_cidrs` |
| TCP 4647 (RPC) | Servers | `cluster_cidrs` |
| TCP/UDP 4648 (Serf) | Servers | `cluster_cidrs` |
| TCP 4649 (system bus clients) | Servers | `cluster_cidrs` |
| TCP 4650 (system bus routes between the servers) | Servers | `cluster_cidrs` |
| TCP 4652 (system bus leaf nodes, with `bus.leafnodes`) | Servers | `leafnode_cidrs`, default `api_cidrs` |
| TCP 4651 (direct migration of allocation data, `ports.alloc_migrate`) | Nodes that run a client | `migrate_cidrs` of their datacenter. The default is the cluster addresses of the Linux clients of the same datacenter, see below |
| TCP/UDP 20000-32000, or the range of `network.dynamic_ports` (allocations) | Nodes that run a client, with `open_ephemeral_ports` | `ephemeral_cidrs`, default `cluster_cidrs`. For bridge mode, this limit works only with `nft` on the node, see below |
| TCP 16514 and 49152-49215 (live migration of VMs, `libvirt.migration`) | The VM hosts | `libvirt.migration.cidrs`, default the migration addresses of the other VM hosts (see [libvirt on the hosts](libvirt.md#firewall)) |
| SSH | All, with `default_deny` | Any source |
| `extra_ports` | Nodes of their `roles` (default: nodes that run a client) | Their `cidrs`, default `cluster_cidrs` |
| TCP/UDP 53 (DNS stub of the host on docker0) | Linux nodes with `consul.dns_forwarding.docker` | The subnet of `docker0` (see [DNS of the hosts](#dns-of-the-hosts-the-consul-domain)) |

If a list and its default are empty, the port is open for any source. `plan` prints `ANY source` for the HTTP API, for RPC and Serf, and for the allocations. It does not show the sources of the other ports.

### The port of the direct migration

On port 4651, a client takes the `ephemeral_disk { migrate = true }` data of an allocation straight from the client of its previous node. If the port is not 4651, the deployer writes it as `client.alloc_migrate.port`.

There is never a direct path between datacenters. There, the data goes through the servers. So the deployer opens the port only between the clients of one datacenter. A node that runs a client is a client, or a master with `client_settings`. It allows the port from these sources:

- `firewall.migrate_cidrs.<datacenter>`, if it is set.
- Otherwise, the cluster address of every Linux node of its datacenter that runs a client, itself included. Each address is a `/32` (`/128` for IPv6). Windows clients are left out without a warning. If the Linux nodes deny other incoming traffic, a migration from a Linux client to a Windows client then uses the relay. To allow the direct path, name the addresses of all clients of the datacenter in `migrate_cidrs`. For the other direction, open the port in the firewall of the Windows node yourself.

```yaml
tuning:
  firewall:
    migrate_cidrs:
      dc1: [10.1.0.0/24]     # a key must be a datacenter of the plan
```

The source is [the address of the node](#the-address-of-a-node), also when it is on a network card. These cases are special:

- A client that cannot be reached keeps the rule with the address of its last `apply`. If nobody knows its address, the deployer leaves it out. `apply` then warns that its peers get no rule for it. If a peer denies other incoming traffic, a migration from this peer to the client uses the relay with the mode `auto`. With the mode `direct`, the allocation starts without its data.
- If the address of a node is otherwise no IP address (a DNS name), the deployer leaves the node out with a warning too.
- If there is no source at all, the deployer does not open the port, because an empty list would mean any source.

Set `migrate_cidrs` for machines that the plan does not list (for example node-group machines), for a DNS name, or to name a range instead of single addresses.

The receiving client chooses the mode with `client_settings.alloc_migrate.mode`: `auto` (the default), `direct` or `relay`. You can also set it in `client_defaults`. The direct path needs `security.tls_enabled: true`. With `auto`, the data goes through the servers if there is no direct path. With `direct`, it never goes through the servers. So if there is no direct path, for example to another datacenter or without TLS, the allocation starts without its data.

`ports.alloc_migrate` must not be another port of the agent. This includes the leaf node port of the bus, even without `bus.leafnodes`. This is `ports.bus_leafnode` (default 4652), and also 4652 itself, which the agent keeps if the deployer writes no leaf node port.

### Extra ports

`extra_ports` opens static ports of workloads, which are outside of the allocation range, for example the client port 4222 of the `nats` module:

```yaml
tuning:
  firewall:
    extra_ports:
      - port: "4222"            # or a range "7422-7423"
        proto: tcp              # tcp (default), udp or both
        cidrs: [10.8.0.0/24]    # default cluster_cidrs
        roles: [client]         # default [client]
```

Allocation ports of host network mode are allowed from `ephemeral_cidrs` (`INPUT`). A static port that is mapped into the bridge (a workload in bridge mode) is also reached through the bridge filter, which the next part describes. The nftables table of the deployer lets in the sources of `extra_ports` at the port to which the connection was made (`ct original proto-dst`), and at no other port of the bridge.

### Allocations in bridge mode

> [!IMPORTANT]
> Make sure that a node with allocations in bridge mode has `nft`, because the nftables table of the deployer is what limits the access to them. Without `nft`, a mapped port of an allocation in bridge mode answers every network in which the node has an address. If `nft` is missing, install `nftables` with [host packages](host-packages-and-scripts.md).
>
> The CNI port mapping forwards the traffic to the allocation on the bridge of the client (`nomad`, the default of `bridge_network_name`), so the traffic never reaches `INPUT`. The forwarding chain of the client accepts it from every source, before the forward rules of ufw or firewalld are looked at. The table `inet norca` of the deployer drops new connections into the bridge that do not come from `ephemeral_cidrs`. A drop of one table is final, whatever the chains of the client accept.
>
> The backend decides where this filter is:
>
> - With the nftables backend and `default_deny`, it is in the `forward` chain of the table.
> - With ufw or firewalld, the deployer loads the table `inet norca` with only that `forward` filter and no `input` chain, because ufw and firewalld filter the input side. For ufw, it does this only if ufw denies incoming traffic, that is, with `default_deny`, or with an active ufw that has `deny (incoming)` or `reject (incoming)`.
> - iptables never filters bridge mode (its `INPUT` policy stays `ACCEPT`).
>
> With `default_deny`, bridge mode is closed with each of these backends that filters: only the sources of `extra_ports` and `open_ephemeral_ports` reach the mapped ports of allocations. Without `default_deny`, these ports are open to every source if the plan has no `open_ephemeral_ports`, although ufw or firewalld denies incoming traffic. `apply` warns about it, and `plan` shows it in the line `Bridge mode:`.
>
> With ufw or firewalld, the deployer warns in these cases:
>
> - The node has no `nft`. The deployer then does not load the table.
> - `nft` refuses the table. The warning has the output of `nft`.
> - The table is loaded, but the deployer cannot write its boot unit or service. The table stays loaded, and the warning says that it is not loaded at boot.
>
> Where the table filters bridge mode (the nftables backend, or ufw or firewalld with `nft`), it also filters a task on another bridge of the same node, such as `docker0`, that connects to a mapped port of bridge mode. The subnet of that bridge is not in `ephemeral_cidrs` unless you add it.
>
> With any source (empty `ephemeral_cidrs` and `cluster_cidrs`), there is nothing to filter and no bridge filter, and the nftables backend keeps its table with the `input` chain. Otherwise, `plan` prints where bridge mode is filtered (`Bridge mode:`).
>
> The deployer still writes the forwarding rule of ufw (`ufw status` shows it) and puts the bridge into the trusted zone of firewalld. They let the allocations reach the network, but they limit nothing.

### Deny by default

With `default_deny: true`, the node denies incoming traffic unless a rule allows it:

- With the nftables backend (see below), the table of the deployer gets the policy `drop`. It still lets in loopback, replies, ICMP and DHCP replies.
- If the node has a ufw that is not active, and no `nft`, the deployer turns ufw on with `ufw default deny incoming` and `allow outgoing`.
- A ufw that is already active gets `deny incoming` and keeps its outgoing policy.
- A running firewalld already denies by default. The deployer does not change its default zone, and it does not look at it. If your default zone is one that accepts everything, such as `trusted`, `default_deny` has no effect.

Without `nft`, ufw or a running firewalld, `default_deny` fails the node. Install `nftables` (or ufw) with [host packages](host-packages-and-scripts.md).

Before the deployer denies anything, it allows the SSH port on which it connected and every port on which `sshd` listens, so it cannot lock itself out. Without `ss`, as on Alpine without `iproute2`, it takes the ports of `sshd -T` on which a socket of `/proc/net/tcp` listens. If it finds none, or cannot list them, it allows port 22 and warns.

If you turn `default_deny` off again, the deployer does not turn ufw off. ufw stays on with `deny incoming`, so the deployer keeps the SSH rules that it made for `default_deny`, and the node stays reachable. If you no longer want them, turn ufw off or delete those rules yourself. The nftables table goes back to the policy `accept`.

### The backends

The deployer uses the first of these that applies to the node:

1. ufw, if it is active. The deployer writes `ufw allow` rules with the source, `ufw route allow out on nomad` rules for allocations in bridge mode, and `ufw route allow in on nomad` for their egress. If ufw denies incoming traffic and the node has `nft`, the deployer also loads the bridge filter of the table `inet norca` (see above). This filter is in the same file as with the nftables backend, and the same unit or service loads it at boot.
2. firewalld, if it runs (the default on RHEL). If a port is for any source, the deployer opens the port. If it is for restricted sources, the deployer writes rich rules. It puts the bridge `nomad` into the trusted zone, without masquerading there, because the CNI bridge masquerades the traffic of the allocations itself. A masquerade of that zone, which earlier versions set, hides the source of every connection into an allocation, so the deployer removes it. If the node has `nft`, the deployer also loads the bridge filter of the table `inet norca`, as with ufw.
3. nftables, if `nft` is installed (Debian 12 and RHEL ship it). See the next part.
4. ufw, if it is installed but not active, with `default_deny` and without `nft`. The deployer turns it on, as described above.
5. iptables, as the fallback without `nft`. The deployer writes `INPUT` and `FORWARD` rules with the source. A rule with an IPv6 source goes into `ip6tables`, and a rule for any source goes into both. Without `ip6tables`, or on a kernel without IPv6, where `ip6tables` fails, the deployer leaves the IPv6 rules out and warns. The iptables rules are not persistent across reboots. If the `INPUT` policy is `ACCEPT` (the default on a plain Debian), they restrict nothing, and the deployer warns about that.

### The nftables table of the deployer

With the nftables backend, the deployer owns the table `inet norca` (IPv4 and IPv6). It writes the whole table on every apply to `/etc/nftables.d/norca.nft` and loads it with one `nft -f`.

- The `input` chain holds the rules with their sources. Without `default_deny`, its policy is `accept`, so the rules restrict nothing. The deployer warns about that.
- The `forward` chain keeps the policy `accept`, so Docker and other bridges are left alone. With `default_deny`, it drops new connections into the bridge of the client from other sources than those of `ephemeral_cidrs`.

At boot, the unit `norca-nftables.service` loads the file again on nodes with systemd. On Alpine, the OpenRC service `/etc/init.d/norca-nftables` of the boot runlevel does it, after the `nftables` service and before the network. Both start after the `nftables`, `firewalld` and `ufw` services where those are installed, so the table is loaded after the other firewalls. They do not start these services.

The deployer does not enable the `nftables` service of Alpine, because its default ruleset drops every input that it does not list, SSH included.

A restart of `nftables.service` with a ruleset that starts with `flush ruleset` removes the table until the next `apply` or boot.

### When the backend of a node changes

A node that has `nft`, but no active ufw and no running firewalld (for example a Debian 12 node), uses the nftables backend. The iptables rules that an earlier version of the deployer made there stay in the running ruleset until the next reboot. They are `ACCEPT` rules and were never persisted.

If ufw or firewalld filters a node later, the deployer replaces its nftables table with the bridge filter in one transaction. This removes the `input` chain, whose `drop` policy would still filter what the other firewall lets in.

In these cases, the deployer removes the table, the file and the boot unit or service instead:

- No bridge filter is wanted: the node has no client, `open_ephemeral_ports` is off, any source is allowed, ufw allows incoming traffic, or the node has no `nft`.
- iptables filters the node.

### How the deployer manages its rules

Every rule has an identifier (`norca:<port>/<proto>:<source>`), which is a comment of ufw, iptables or nftables. A later `apply` first adds the rules that the plan asks for. Then it removes its own rules that the plan no longer asks for, for example after a CIDR changed. This includes the open rules of earlier versions of the deployer. The nftables backend replaces its whole table in one transaction.

With ufw, nftables and iptables, the deployer does not touch rules that it did not create. With firewalld, it also removes foreign rules for the Norca ports, as described below. If ufw already has the same rule without a comment of the deployer, for example `ufw allow 22/tcp` of an administrator, the deployer does not add it again. Otherwise, its comment would be on the rule of the administrator.

firewalld has no comments, so the deployer records the ports and rich rules that it added in `/var/lib/norca-deployer/firewalld`. It removes those that the plan drops (an old extra port, an old HTTP port, a replaced allocation range), and it treats the Norca ports of the plan in the same way. It never removes an SSH port. With firewalld, the deployer removes rules before it adds the new ones, because firewalld joins ranges that overlap. One reload at the end loads both, so a port that stays open is not closed in between. With firewalld, the Norca ports, the range of the allocations and the ports of `extra_ports` always belong to the deployer. If you opened one of them yourself, as a port or with a rich rule, and the plan does not ask for this rule on the node, `apply` removes it. So give more sources in the plan and not in firewalld. If another port was open before the plan asked for it, it is not in the record, and it stays open when the plan drops it.

### Notes

- Earlier versions of the deployer set `DEFAULT_FORWARD_POLICY="ACCEPT"` in `/etc/default/ufw`. ufw then does not filter forwarded traffic, and the deployer warns. We recommend that you set it back to `DROP`. The policy does not limit bridge mode in either case, because the table `inet norca` does that.
- Ports that the Docker daemon itself publishes, and not the bridge mode of Norca, bypass ufw through the iptables chains of Docker. On a node without `nft`, the mapped ports of the bridge mode of Norca bypass it too (see above). Keep such services off public interfaces.
- Most firewall problems are warnings and do not stop the node. These problems stop it:
  - With `default_deny`, the node has no `nft`, no ufw and no running firewalld.
  - With `default_deny`, `nft` refuses the table of the nftables backend.
  - With `default_deny`, ufw refuses the policy or cannot be turned on.
  - With `default_deny`, ufw refuses the rule for SSH, or for the HTTP, RPC or Serf port of a server. The step then ends before ufw denies anything.
  - With the nftables backend, the deployer cannot write the file of the table or its boot unit or service.

## Kernel tuning (Linux)

With `tuning.apply_sysctl: true`, the deployer writes `/etc/modules-load.d/norca-bridge.conf` (`bridge`, `br_netfilter`) and `/etc/sysctl.d/99-norca-production.conf`, and then runs `sysctl --system`. On Alpine, it runs `sysctl -p` with the file instead. There, the `modules` and `sysctl` services of OpenRC read both files at boot. If these services are in no runlevel, the deployer puts them into the boot runlevel.

The nodes of the [`vm` block](libvirt.md#the-vm-driver) also get `/etc/modules-load.d/norca-vm.conf` (`tun`), also when `tuning.apply_sysctl` is `false`.

The deployer sets these values:

```text
net.ipv4.ip_forward = 1
net.ipv6.conf.all.forwarding = 1
net.bridge.bridge-nf-call-iptables = 1
net.bridge.bridge-nf-call-ip6tables = 1
net.bridge.bridge-nf-call-arptables = 1
fs.file-max = 2097152
fs.inotify.max_user_watches = 524288
fs.inotify.max_user_instances = 8192
vm.max_map_count = 262144
vm.overcommit_memory = 1
vm.swappiness = 1
net.core.somaxconn = 32768
net.ipv4.tcp_max_syn_backlog = 16384
net.ipv4.neigh.default.gc_thresh1 = 1024
net.ipv4.neigh.default.gc_thresh2 = 2048
net.ipv4.neigh.default.gc_thresh3 = 4096
```

Other tuning keys:

- `file_descriptor_limit` (default 65536) is the `LimitNOFILE` of the agent service.
- With `setup_logrotate`, the agent writes `log_dir/norca.log` and rotates it itself (100 MB, 10 files).
- `windows_long_paths`: see [Windows nodes](windows.md).

## Names in /etc/hosts

The `hosts` section writes names into `/etc/hosts` of the Linux nodes: the servers of the inventory, and hosts of your own, for example a database, a package mirror or a registry.

```hcl
hosts {
  servers = true                       # Every master: its hostname at its address in the cluster.

  entries {
    address = "10.0.5.20"
    names   = ["db-1", "db-1.example.internal"]
  }
  entries {
    address = "10.0.5.30"
    names   = ["mirror"]
  }
}
```

The same in YAML:

```yaml
hosts:
  servers: true
  entries:
    - {address: 10.0.5.20, names: [db-1, db-1.example.internal]}
    - {address: 10.0.5.30, names: [mirror]}
```

The lines go into a section of their own, between `# BEGIN norca-deployer` and `# END norca-deployer`. The servers come first, then the entries in the order of the plan. The deployer leaves the rest of the file as it is.

If there is a begin line without its end line (edited by hand), the apply of the node fails and leaves the file as it is. Put the end line back, or delete the section.

- The deployer writes the section as the first step on a node, so the names are there for the `pre_install` scripts and the package repositories.
- It writes the file in place. So a bind-mounted `/etc/hosts` (a container), its SELinux label and its mode stay. A second `apply` changes nothing. If the section differs, the deployer writes it again, also if somebody edited it by hand.
- If the plan has no `hosts` section, the deployer removes the lines from the nodes that it reaches. The other lines stay.
- The machines of the node scaling operator get the same section from their install script (see [Machines of the node scaling operator](node-scaling-machines.md)). A machine that starts from an image keeps the names of the plan with which the image was built.
- The deployer leaves Windows nodes out, because their hosts file needs other rights. The apply warns once for each Windows node.

The deployer checks these rules:

- An `address` is an IPv4 or IPv6 address.
- Every name is a host name (letters, digits, hyphens, dots).
- A name is on one line only, the hostnames of the servers included. Case does not matter.
- With `servers`, every master needs a `hostname`, and its address must be an IP address. A master whose `host` is a name needs `cluster_address`, or a network card or a range in the plan (see [The address of a node](#the-address-of-a-node)).

The section is meant for a few names. Every change of it is written on every node, a machine of the node scaling operator is not in the inventory, and the C library reads the file line by line at every lookup. For the names of many nodes, use DNS. With Consul, this is `<node>.node.consul` through [the consul domain](#dns-of-the-hosts-the-consul-domain).

> [!NOTE]
> A task with a network of its own (`network { mode = "bridge" }`) gets an `/etc/hosts` of its allocation, without these lines. The lines reach tasks of the host network, and the `exec` and `raw_exec` tasks without a network of their own. A job reaches a service by its name with `service_address()` of Rigger or a template, and not through this file.

## DNS of the hosts: the consul domain

If every node has a Consul agent (for example from the `consul` module), `consul.dns_forwarding` makes the Linux nodes resolve `*.consul` through the DNS interface of the local agent (`127.0.0.1:8600` by default):

```yaml
consul:
  address: 127.0.0.1:8500
  dns_forwarding:
    enabled: true            # false or missing: the files written earlier are removed
    address: 127.0.0.1:8600  # the DNS interface of the Consul agent
    domain: consul
    method: auto             # auto, systemd-resolved, dnsmasq
    docker: false            # containers on docker0 resolve the domain too (systemd-resolved only)
```

This is conditional forwarding: Consul answers the `consul` domain, and the resolver that the node already has still answers every other name. The deployer does not make Consul the resolver of the node, and it sets no recursors in Consul.

> [!NOTE]
> systemd-resolved also asks Consul for other names, because the server of the drop-in is a global `DNS=` server. If a name matches no routing domain, systemd-resolved sends it to the servers of every link with `DefaultRoute=` and to the global ones, in parallel (see systemd-resolved.service(8), seen on Debian 12 with systemd 252). Consul refuses such a name (`REFUSED`, because it has no recursors), and systemd-resolved uses the answer of the servers of the node. So names resolve as before, and the Consul agent only sees the extra queries. dnsmasq sends only the domain to Consul.

### Which resolver the deployer configures

The deployer never installs a resolver. It configures the one that the node has, after the host packages and the tuning, and before it makes the directories of the agent:

- `systemd-resolved`, if it runs and the lookups of the node go through it. That is so if `/etc/resolv.conf` has `127.0.0.53` (or `127.0.0.54`), or if the `hosts` line of `/etc/nsswitch.conf` has `resolve`. For a port other than 53 in `DNS=`, it needs systemd 246 or newer.
- `dnsmasq`, if it runs, `/etc/resolv.conf` names `127.0.0.1` (or `::1`), and it reads `/etc/dnsmasq.d`. On Debian, the unit passes this directory. Elsewhere, `/etc/dnsmasq.conf` needs `conf-dir=/etc/dnsmasq.d/,*.conf`, which the package of Alpine has. Alpine nodes (OpenRC) have only this resolver: see [Alpine: dnsmasq](#alpine-dnsmasq).

`auto` takes the first that applies. An explicit `method` checks the same conditions for that one. If neither applies to a node, that is an error of the node. The deployer finds it before it changes the DNS of the node or Norca. The host packages, the programs and the tuning are on the node by then. The error says what it found:

```text
consul.dns_forwarding: 10.77.0.10 has no local resolver the deployer can forward the consul domain
from: systemd-resolved not installed, dnsmasq not installed, /etc/resolv.conf names 10.0.0.2.
Install systemd-resolved or dnsmasq with host_packages, or set consul.dns_forwarding.enabled = false
```

Debian 12 has neither. Install one with [host packages](host-packages-and-scripts.md), which run earlier in the same `apply`:

```yaml
host_packages:
  apt:
    install:
      - name: systemd-resolved   # takes over /etc/resolv.conf (127.0.0.53)
```

> [!WARNING]
> On Debian with ifupdown and DHCP, renew the lease after the package is installed (`ifdown`/`ifup` of the interface, or a reboot), or give systemd-resolved its servers with `DNS=` in a file of `/etc/systemd/resolved.conf.d`. Until then, names outside the `consul` domain do not resolve.
>
> The package points `/etc/resolv.conf` to the stub of systemd-resolved at once. But systemd-resolved gets the DNS servers of the DHCP lease only with the next lease, because dhclient hands them over through `resolvconf`. The deployer warns (`systemd-resolved has no DNS server but the Consul agent`) on every `apply` until `resolvectl dns` shows a server of the network. On nodes with systemd-networkd or NetworkManager, these programs hand the servers over themselves.

### What the deployer writes

Each file starts with `# Managed by norca-deployer. Do not edit.`, and the trust anchor has `;` at the start of this line.

| Method | File | Content |
| --- | --- | --- |
| systemd-resolved | `/etc/systemd/resolved.conf.d/norca-consul.conf` | `[Resolve]`, `DNS=127.0.0.1:8600`, `Domains=~consul` (and `DNSStubListenerExtra=` with `docker`) |
| systemd-resolved | `/etc/dnssec-trust-anchors.d/norca-consul.negative` | `consul`, a negative trust anchor. With it, DNSSEC validation (`DNSSEC=yes` or `allow-downgrade`) skips the domain, because Consul does not sign its answers. DNSSEC stays as it is for every other name. A `.negative` file replaces the built-in negative trust anchors of systemd-resolved, which are the private zones (`10.in-addr.arpa`, `local`, `home.arpa` and others). So the file lists them too (the list of systemd 252) |
| dnsmasq | `/etc/dnsmasq.d/norca-consul.conf` | `server=/consul/127.0.0.1#8600` |

The deployer writes a file only if its content differs. It restarts the resolver only if a file changed or was deleted (`systemctl restart systemd-resolved` or `dnsmasq`, on Alpine `rc-service dnsmasq restart`). So a second `apply` restarts nothing. The deployer does not restart the agent for these files.

A POSIX `sh` script does the work. The deployer uploads it to `/var/lib/norca-deployer/consul-dns.sh` and runs it. The install script of [scaled machines](node-scaling-machines.md) runs the same functions.

### Docker containers

With `docker: true`, containers resolve the domain too. This works only with systemd-resolved, and it needs systemd 247 or newer.

Containers do not use the stub on `127.0.0.53`, so systemd-resolved also listens on the address of `docker0` (`DNSStubListenerExtra=`). The deployer reads this address from `ip -4 addr show dev docker0`, and never assumes that it is `172.17.0.1`. A node without `docker0` is an error.

The Docker daemon gives that address to its containers. For this, the deployer merges `"dns": ["<docker0 address>"]` into `/etc/docker/daemon.json` with `jq` or `python3`. It keeps every other key. If the file is missing, the deployer makes it. If the file does not parse, the deployer refuses it. Every name of a container then goes through systemd-resolved, so other names resolve as on the node.

If `daemon.json` changed, the deployer restarts Docker and warns. This restarts running containers unless `live-restore` is on.

With `tuning.apply_firewall_rules`, the deployer allows TCP and UDP 53 from the `docker0` subnet (rule `norca:53/udp:<subnet>`), because `default_deny` drops this traffic without a rule. This covers the default bridge. Containers on other Docker networks come from other subnets.

### Turning the forwarding off

If you turn the forwarding off (`enabled: false` or no block), the deployer deletes the files above. If it deleted one, it restarts the resolver. The decommission of a node leaves the files, as it leaves the other settings of the machine.

The `dns` key of `daemon.json` stays. The deployer warns about it, because containers then ask an address on which nobody answers. Remove the key and restart Docker.

### Checking the forwarding

To check the forwarding on a node, run:

```bash
resolvectl query consul.service.consul        # systemd-resolved: answered by the Consul agent
getent hosts consul.service.consul            # the resolver of the host (NSS)
dig @127.0.0.1 -p 8600 consul.service.consul  # Consul itself
getent hosts deb.debian.org                   # other names still resolve
docker run --rm busybox nslookup consul.service.consul   # with docker: true
```

Consul answers DNS queries with the rights of its DNS token. The `consul` module (0.2.2 or newer) gives every agent one. Its bootstrap creates the `norca-dns` policy (read on nodes, services and prepared queries) and a DNS token, and sets the token as `acl.tokens.dns` on every agent. So the names resolve with no manual step. `acl.tokens.dns` needs Consul 1.17 or newer.

If the module did not install Consul and the ACLs of Consul deny by default, Consul answers nothing until every agent has a DNS token that can read nodes and services. Set `acl.tokens.dns` in its configuration, or run `consul acl set-agent-token dns <token>` on every agent.

### Alpine: dnsmasq

Alpine runs OpenRC and has no systemd-resolved, so an Alpine node forwards the domain with dnsmasq. `auto` takes it. In a plan with an Alpine node, `method: systemd-resolved` or `docker: true` is an error of the plan, before anything is changed on any node.

The deployer controls dnsmasq through OpenRC. `rc-service dnsmasq status` tells whether it runs. `rc-service dnsmasq restart` makes it read its new file, because the `reload` of the Alpine service only clears the cache.

The conditions are those of dnsmasq above: dnsmasq is started, `/etc/resolv.conf` names it as `127.0.0.1`, and it reads `/etc/dnsmasq.d`. The `/etc/dnsmasq.conf` of the Alpine package makes it read this directory.

Two things of an Alpine node need a setup that the plan does, because the deployer does not manage `/etc/resolv.conf`:

- dnsmasq needs servers other than those of `/etc/resolv.conf`. dnsmasq asks the servers that `/etc/resolv.conf` names. When that file names `127.0.0.1`, dnsmasq skips it as its own address (`ignoring nameserver 127.0.0.1 - local interface` in the log) and refuses every name that it cannot answer itself. Give it the servers of the network in a file of their own (`resolv-file=`) or as `server=` lines. If dnsmasq has neither, the deployer warns: `dnsmasq has no DNS server for names outside the consul domain`.
- The DHCP client rewrites `/etc/resolv.conf`. This is so with DHCP (`iface eth0 inet dhcp` in `/etc/network/interfaces`, the default of Alpine and of its cloud images). If dhcpcd is installed, as on the Alpine cloud images, ifupdown-ng starts it. Otherwise, ifupdown-ng starts the udhcpc of busybox. Both write the servers of each lease into `/etc/resolv.conf`, and so drop `127.0.0.1` at the next renewal or boot.

  With `RESOLV_CONF` in `/etc/udhcpc/udhcpc.conf`, udhcpc writes the servers to another file, which is the one that dnsmasq reads. With `nohook resolv.conf` in `/etc/dhcpcd.conf`, dhcpcd leaves `/etc/resolv.conf` alone, and its hook `/etc/dhcpcd.exit-hook` writes the servers to the file that dnsmasq reads.

This plan installs dnsmasq on the Alpine nodes and sets it up in that way. The script runs after the host packages and before the deployer forwards the domain:

```yaml
consul:
  dns_forwarding:
    enabled: true
host_packages:
  apk:
    install:
      - name: dnsmasq
scripts:
  - name: alpine-dnsmasq
    phase: post_packages
    interpreter: sh
    families: [alpine]
    inline: |
      set -eu
      # The servers of the network, once: those /etc/resolv.conf names now.
      up=/etc/resolv.dnsmasq
      if [ ! -s "$up" ]; then
        grep -E '^nameserver[[:space:]]' /etc/resolv.conf |
          grep -vE '^nameserver[[:space:]]+(127\.0\.0\.1|::1)[[:space:]]*$' >"$up.new" || true
        if [ ! -s "$up.new" ]; then
          rm -f "$up.new"
          echo "/etc/resolv.conf names no DNS server of the network: write them to $up" >&2
          exit 1
        fi
        mv "$up.new" "$up"
      fi
      # udhcpc writes the servers of the next leases there, not to resolv.conf.
      conf=/etc/udhcpc/udhcpc.conf
      if ! grep -qxF "RESOLV_CONF=$up" "$conf" 2>/dev/null; then
        mkdir -p /etc/udhcpc
        { grep -v '^RESOLV_CONF=' "$conf" 2>/dev/null || true; echo "RESOLV_CONF=$up"; } >"$conf.new"
        mv "$conf.new" "$conf"
      fi
      # dhcpcd (ifupdown-ng takes it when it is installed, as on the cloud
      # images): its resolv.conf hook off, and its exit hook writes the
      # servers of each lease there. A running dhcpcd reads nohook only when
      # it starts again; until then the exit hook names dnsmasq in
      # resolv.conf again after its resolv.conf hook.
      if [ -x /sbin/dhcpcd ]; then
        if ! grep -qxF 'nohook resolv.conf' /etc/dhcpcd.conf 2>/dev/null; then
          echo 'nohook resolv.conf' >>/etc/dhcpcd.conf
        fi
        cat >/etc/dhcpcd.exit-hook.new <<'EOF'
      # Written by the plan (alpine-dnsmasq): dnsmasq asks the servers of the
      # lease, /etc/resolv.conf names dnsmasq.
      if [ -n "$new_domain_name_servers" ]; then
        printf 'nameserver %s\n' $new_domain_name_servers >/etc/resolv.dnsmasq.new &&
          mv -f /etc/resolv.dnsmasq.new /etc/resolv.dnsmasq
      fi
      if [ "$(grep -E '^nameserver' /etc/resolv.conf)" != "nameserver 127.0.0.1" ]; then
        { grep -E '^(search|domain|options)[[:space:]]' /etc/resolv.conf
          echo "nameserver 127.0.0.1"; } >/etc/resolv.conf.new
        cat /etc/resolv.conf.new >/etc/resolv.conf
        rm -f /etc/resolv.conf.new
      fi
      EOF
        if cmp -s /etc/dhcpcd.exit-hook.new /etc/dhcpcd.exit-hook; then
          rm -f /etc/dhcpcd.exit-hook.new
        else
          mv /etc/dhcpcd.exit-hook.new /etc/dhcpcd.exit-hook
        fi
      fi
      # dnsmasq answers this host only, from the servers of the network.
      want="listen-address=127.0.0.1
      bind-interfaces
      resolv-file=$up"
      restart=0
      if [ "$(cat /etc/dnsmasq.d/local.conf 2>/dev/null)" != "$want" ]; then
        printf '%s\n' "$want" >/etc/dnsmasq.d/local.conf
        restart=1
      fi
      rc-update add dnsmasq default >/dev/null
      if [ -e /run/openrc/softlevel ]; then # OpenRC runs (not an image build)
        if [ "$restart" = 1 ]; then
          rc-service dnsmasq restart
        elif ! rc-service dnsmasq status >/dev/null 2>&1; then
          rc-service dnsmasq start
        fi
      fi
      # The host asks dnsmasq; search and options lines stay.
      if [ "$(grep -E '^nameserver' /etc/resolv.conf)" != "nameserver 127.0.0.1" ]; then
        { grep -E '^(search|domain|options)[[:space:]]' /etc/resolv.conf || true
          echo "nameserver 127.0.0.1"; } >/etc/resolv.conf.new
        cat /etc/resolv.conf.new >/etc/resolv.conf
        rm -f /etc/resolv.conf.new
      fi
```

The script does this:

- It writes the servers that `/etc/resolv.conf` names on its first run to `/etc/resolv.dnsmasq`. If that file names no server but dnsmasq, the script stops with an error. It also sets `RESOLV_CONF=/etc/resolv.dnsmasq` in `/etc/udhcpc/udhcpc.conf`, so udhcpc writes the servers of later leases there.
- With dhcpcd, it adds `nohook resolv.conf` to `/etc/dhcpcd.conf` and writes `/etc/dhcpcd.exit-hook`, which dhcpcd runs after its own hooks at every lease. The exit hook writes the servers of the lease to `/etc/resolv.dnsmasq`. If a dhcpcd that started before the change rewrote `/etc/resolv.conf` with its `resolv.conf` hook, the exit hook makes the file name `127.0.0.1` again.
- It writes `/etc/dnsmasq.d/local.conf`. With this file, dnsmasq asks the servers of `/etc/resolv.dnsmasq`, and reads that file again when the DHCP client changes it. dnsmasq then answers on `127.0.0.1` only (`listen-address`, `bind-interfaces`). Without these two, the `local-service` of the Alpine `dnsmasq.conf` lets dnsmasq answer every machine of the local subnets.
- It puts dnsmasq into the `default` runlevel and starts it. If the file of dnsmasq changed, it restarts dnsmasq instead. If OpenRC does not run, as in an image build, the script does not start or restart it.
- It makes `/etc/resolv.conf` name `127.0.0.1` only, with its `search`, `domain` and `options` lines.

A second run changes nothing.

If a node has a static address (`iface eth0 inet static`), no DHCP client rewrites `/etc/resolv.conf`, and the same script works there. If a node has another DHCP client (dhclient), use the means of that client to keep it from writing `/etc/resolv.conf`. The install script of [scaled machines](node-scaling-machines.md) does not run the scripts of the plan, so build the image with this setup.

To check the forwarding on an Alpine node, run:

```sh
nslookup consul.service.consul    # through dnsmasq on 127.0.0.1: answered by the Consul agent
nslookup dl-cdn.alpinelinux.org   # other names still resolve
rc-service dnsmasq status
cat /etc/resolv.dnsmasq           # the servers of the network that dnsmasq asks
```

## CNI plugins

Nodes that run a client get the CNI reference plugins in `paths.cni_bin_dir` (default `/opt/cni/bin`):

```yaml
cni:
  install: true
  version: v1.9.1
  source: official            # official | custom-url | local-path
  # download_base_url: https://mirror.example.com/containernetworking/plugins/releases/download
  # local_archive_path: dist/cni-plugins-linux-{arch}-v1.9.1.tgz
  # checksum_sha256: "<64 hex>"
```

The deployer downloads the archive on the machine of the operator, compares it with its `.sha256` file and caches it. It unpacks the archive on a node again only if its digest changed, and this does not restart the agent.

## Drivers

`client_settings.drivers` becomes the `driver.allowlist` of the client. The default is `[docker, exec]`. `raw_exec` runs tasks without isolation, so you must also enable it with `enable_raw_exec: true`. [`client_settings.driver_options`](configuration.md#driver-options) sets what a job can ask of the other drivers, such as privileged containers, devices of the node or capabilities.

The driver setting does not install the Docker engine itself. Install it with [host packages](host-packages-and-scripts.md).

## Paths and volumes

Set the paths for each platform in `paths.linux` / `paths.windows`, and for one node in `path_overrides`. The defaults are:

| Key | Linux | Windows |
| --- | --- | --- |
| `bin_dir` | `/usr/local/bin` | `C:\Program Files\norca\bin` |
| `config_dir` | `/etc/norca.d` | `C:\ProgramData\norca\config` |
| `data_dir` | `/var/lib/norca` | `C:\ProgramData\norca\data` |
| `log_dir` | `/var/log/norca` | `C:\ProgramData\norca\logs` |
| `tls_dir` | `/etc/norca.d/tls` | `C:\ProgramData\norca\config\tls` |
| `cni_bin_dir` | `/opt/cni/bin` | `C:\Program Files\norca\cni` |
| `cni_config_dir` | `/opt/cni/config` | `C:\ProgramData\norca\cni\config` |
| `apps_dir` | `/opt/norca/apps` | `C:\norca\apps` |
| `programs_dir` | `/opt/norca/programs` | `C:\norca-programs` |

An `apply` gives `config_dir`, `tls_dir`, `data_dir` and `log_dir` rights of their own, which close them for other users. So none of them can be the root, or a directory of the system that others use too, such as `/etc`, `/var/log` or `/etc/ssl/certs`. A directory for Norca alone in one of these is right, such as `/var/log/norca`. `bin_dir` and the CNI directories get mode 0755, and they cannot be `/root`, `/home`, `/tmp`, `/boot` or a directory of private keys such as `/etc/ssl/private`.

A new `data_dir` alone starts the agent without its state. If a node has its data in a refused directory, such as `/mnt`, do this on one node after the other:

1. Stop the agent.
2. Move the data to a directory for Norca alone, such as `/mnt/norca`.
3. Set this directory in the plan.
4. Run `apply`, for this node alone with `--limit`.

`purge_data` deletes `data_dir`, `log_dir` and `apps_dir`. If one of them is a directory of the system or the home of a user, or if a host volume is in it, the decommission stops before it changes something.

On Windows, `apps_dir`, `programs_dir` and the CNI directories cannot be in `config_dir`, `tls_dir` or `log_dir`. If the plan has `config_dir: C:\ProgramData\norca`, it needs another `cni_config_dir` too, because the default is in it. See [the rights of the directories](windows.md#the-rights-of-the-directories).

### The directory of the programs

`programs_dir` holds the [programs](host-packages-and-scripts.md#programs) of the plan. A node that gets a program must have a directory of its own for them. This directory must not be one of these, must not contain one and must not be inside one:

- On Linux: `/bin`, `/sbin`, `/lib` (also `/lib32`, `/lib64` and the like), `/libexec`, `/usr`, `/etc`, `/boot`, `/dev`, `/proc`, `/sys`, `/run`, `/var`, `/root`, `/home`, `/tmp`.
- On Windows: `C:\Windows`, `C:\Program Files`, `C:\Program Files (x86)`, `C:\ProgramData`, `C:\Users`.
- The other directories of the table, and the `custom_host_volumes` that jobs can write.

So what is left are directories below `/opt` and `/srv`, mount points of your own, and other drives on Windows. The deployer refuses the root, on Windows that of every drive (`D:\`), because the directory gets rights of its own, and the files of the whole drive would lose theirs.

`validate` compares the paths as they are written. `apply` compares them again on the node with all links resolved. It also checks that every directory on the way belongs to root and that nobody else can write to it. On Windows, the directory must belong to the Administrators, SYSTEM or TrustedInstaller. The deployer also refuses a directory to which a group can write. If a test fails, the node stops before a program is uploaded.

Give the programs a directory of their own. The deployer makes it, with all missing directories above it, and deletes it with the last program. If a `programs_dir` was there before, it stays, but it gets the owner root and the mode 0755. On Windows, it gets an access list of its own, which replaces the rights that the directory and the files in it had from above. So `/srv` itself, or a data directory such as `D:\data`, is a poor choice. Use a directory in it.

### Systems with /opt as a link into /var

If `/opt` is a link into `/var`, the deployer refuses a `programs_dir` in it, because it leads into a directory of the system. If only `/opt` is a link, set another one, such as `/srv/programs`.

On systems made with ostree (such as Fedora CoreOS), `/srv` and `/usr/local` are links into `/var` too, so none of these works. The target of a link, such as `/var/opt/norca/programs`, does not work either. What works there is a real directory directly below `/`, such as `/programs`, or a mount point there. The root of these systems is usually read-only, so the image of the system must bring that directory. Without it, the deployer cannot place programs on such a node. Then use a Norca job, or put the program into the image.

### Host volumes

With `client_settings.native_app_volumes.enable_defaults: true`, the deployer creates `bin/` (0755), `work/` (0770), `config/` (0750) and `data/` (0750) under `apps_dir`. It registers them as the host volumes `native-apps-bin`, `native-apps-work`, `native-apps-config` (read-only) and `native-apps-data`. Jobs that use `exec` or `raw_exec` can mount them.

The deployer also creates the directories of `client_settings.custom_host_volumes` and registers them as host volumes. Each entry can have these keys:

- `mode` is octal. `1777` and `2775` keep the sticky and setgid bits. The deployer sets the mode again on every apply. Without `mode`, a new directory gets 0755, and an existing one keeps its mode, because a workload may have restricted it.
- `owner` is for Linux nodes.

The agent refuses to start if the directory of a host volume is missing, so the deployer creates the directories first.
