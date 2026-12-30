# Networking and Tuning

## Addresses

| Setting | Effect |
| --- | --- |
| `node.host` | SSH address of the node |
| `node.cluster_address` | Address the other nodes use (e.g. a VPN address). See [The address of a node](#the-address-of-a-node) |
| `node.cluster_interface` | The network card with that address, in place of the address (e.g. `wg0`) |
| `node.cluster_network` | The range of the network with that address, in place of the address (e.g. `10.8.0.0/16`) |
| `network.cluster_network` | The same range for all nodes, and for the machines of the node scaling operator |
| `network.bind_address` | Listen address of HTTP, RPC and Serf. Empty (default): each node listens on its address in the cluster only. HTTP also listens on `127.0.0.1`, which the deployer's calls on the node use, unless the address is a wildcard (`0.0.0.0`, `::`) or `127.0.0.1` |
| `network.ports` | `http` 4646, `rpc` 4647, `serf` 4648 |

**Listen address.** Without `bind_address`, the agent gets an `addresses` block: RPC and Serf on the node's address in the cluster, HTTP on that address and on `127.0.0.1` (used by the local CLI and by the deployer). Nothing listens on other interfaces, such as a public one. The address must then be an IP address, or be on a network card (see [The address of a node](#the-address-of-a-node)); `validate` reports a DNS name. **With `bind_address: 0.0.0.0` the agent listens on every interface, and only the firewall decides who can connect.**

**Joining:** every server lists all servers of the plan on the Serf port; clients list the servers on the RPC port.

`client_settings.network_interface` selects the interface the client uses for allocation addresses.

### The address of a node

Often the deployer reaches a machine on one address, and the other nodes reach it on another one, for example in a VPN. The second one is on a network card of the machine, and the deployer can read it there. The plan tells which one it is, by the range of the network or by the name of the card.

**The provider gives the card its name:** `ens5` on one machine and `enp7s0` on the next. Then the range of the private network is what you know. One line is enough for all machines:

```yaml
network:
  cluster_network: 10.8.0.0/16
```

The address of a node is the one of the machine that is in this range, whatever the name of its card is. If one node is in another network, it has its own `cluster_network`.

**You give the card its name,** for example `wg0` for WireGuard. Then name the card:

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

**One place has only one way.** A node with both `cluster_interface` and `cluster_network` is refused. So is a file of defaults with both, also in two of its blocks, and a plan with `network.cluster_network` beside another key of `network` for the card. A more specific place replaces the way of a more general one: a node with its own `cluster_interface` takes that card, also if the defaults have `cluster_network`.

`cluster_network` is one IPv4 range. An IPv6 range is refused, and so is an address with a prefix, such as `10.8.0.11/16`. The message has the right range then. The network of the card itself can be larger or smaller than the range.

**The bridges for containers do not count for `cluster_network`,** because their addresses lead to no other machine. The deployer and the agent leave out the cards `docker0`, `docker_gwbridge`, `br-` with twelve hexadecimal digits (the networks of Docker) and `nomad` (the bridge that a Norca client makes). All other cards count, also a bridge with another name such as `virbr0`. A card that `cluster_interface` names is always used, whatever its name is.

A card can have several addresses. The first IPv4 address in the order of the system counts, and those in `127.0.0.0/8` and `169.254.0.0/16` do not.

All places take the same address:

| Place | Address |
| --- | --- |
| The address the agent listens on and tells the others | With a card, the file of the agent has a template and not the address. The agent finds the address when it starts |
| `retry_join` in the files of all nodes | The address of each server |
| The certificate of a server | The address, beside `host` |
| The names of the servers in `/etc/hosts` ([`hosts.servers`](#names-in-etchosts)) | The address of each server |
| [`deployer_nodes`](rigger.md#the-nodes-of-the-inventory) for the Rigger stack | The address of each node |
| The [firewall rules](#firewall) for the direct migration | The address of each node with a client, if its datacenter has no `migrate_cidrs` |
| The [migration address](libvirt.md#the-migration-address) of libvirt | The address, if the plan tells no other one |

`apply` reads the cards of all nodes before it changes anything. On Linux it uses `ip` of iproute2 or of BusyBox. `plan` shows each address that it read, and where it is from:

```text
Addresses in the cluster:
  us-east-server-1   10.8.0.11 (wg0)
  us-east-web-1      10.8.0.21 (wg0)
```

With `cluster_network` it shows the card that has the address: `10.8.0.11 (enp7s0)`. `plan --offline` and `validate` connect to nothing, so they say `wg0, read at apply` or `10.8.0.0/16, read at apply`.

**When there is no address to use:**

- **The card of `cluster_interface` is not there or has no IPv4 address:** the run stops before its first change. The message names the cards that the machine has, with their addresses. So the card must exist before the first `apply`: a script of the plan cannot make it. If a script makes the card, use `cluster_address`.
- **No address is in `cluster_network`, or addresses on more than one card are:** the run stops before its first change, also for `network.cluster_network`. The message names the cards of the machine with their addresses. The network must exist before the first `apply`. For a tunnel that a script of the plan makes, use `cluster_address`, or the other keys of `network`. If two cards have addresses in the range, write a smaller range or `cluster_interface`. An agent that starts by itself does not stop then: it takes the first of these cards in the order of the system.
- **No card fits `interface_prefix`, `interface_suffix` or `vpn` of `network`:** the run goes on with the `host` of the node and warns. If a script of the plan makes the card, the next `apply` finds it. That `apply` changes the lists of the servers on all nodes, and the agents restart again. `cluster_address` avoids that. The run stops only for a server whose `host` is a name when the plan has `hosts.servers`, because `/etc/hosts` needs an IP address.
- **Two nodes have the same address:** the run stops and names both. This finds a wrong name such as `docker0`, which has the same address on most machines.
- **The cards of a machine cannot be read,** for example because `ip` is missing: a server stops the run before its first change, and a client is left out with an error.
- **A client does not answer:** the address of its last `apply` counts, from the [list of installed nodes](adding-and-removing-nodes.md#the-list-of-installed-nodes). Without one, the firewall rules for this client are left out, and the Rigger stack gets its `host`. The run warns about both.

**The addresses of servers must stay the same.** All nodes have the addresses of all servers in their files. If a server has another address than before, `plan` and `apply` warn. The next `apply` writes the new address into these files, and all agents restart. Until then the other nodes look for the server at its old address. An `apply --limit` gives only the selected nodes the new address, and the warning says so. Run `apply` without `--limit` afterwards. So give a server a fixed address on its card, and not one that DHCP can change.

If you have to change the addresses of servers, change them **one server at a time, with an `apply` after each**. That `apply` restarts the server with the new address first and waits until it votes again (see [Server restarts](how-apply-works.md#3-server-restarts)). If the addresses of most servers changed together, the cluster has no leader, and `apply` stops before its first change. It names the servers and their old addresses. Then:

1. Give the network cards the old addresses back. If the plan tells the addresses itself, with `cluster_address` or `host`, put the old ones into the plan too.
2. Run `apply`. The agents still have these addresses, so the servers find each other again.
3. Change the address of one server, run `apply`, and go on with the next one.

**With two servers this is not enough,** because the cluster loses its leader as soon as one of them has another address. Give the machine the new address beside the old one, write the new one into `cluster_address` of this server and run `apply`. Take the old address away afterwards. Or add a third server first.

If `plan` finds no leader, it looked only once. `apply` waits up to a minute, because an election can be on.

**If a first installation had wrong addresses,** there are no old ones to go back to: the servers do not reach each other, so they never have a leader. Correct the plan and run `apply` again. If all servers run and say that they belong to no cluster, `apply` stops their agents and starts all of them together as a new cluster. `plan` says so in a warning. If one of the servers cannot say that, for example because its agent does not run, `apply` stops before its first change and names the agents that you have to stop by hand.

**An agent reads its own card only when it starts.** With `cluster_network` it finds its address also when the card has another name after a restart of the machine. For the deployer this is no change either. If no address is in the range when the agent starts, the agent stops with the message `this machine has no address in the network 10.8.0.0/16`, and its service starts it again until there is one. With `cluster_interface` it does the same if the card has no address: `this machine has no address on the network card wg0`. With `interface_prefix`, `interface_suffix` and `vpn` of `network` nothing stops the agent. A client can then tell the others a wrong address, until it starts again with the card.

While an agent runs, it does not look at its card again. Until its next start it tells the others the address from its last start. So `apply` restarts the agent of a node whose card has another address now than when the agent last started. The reason in `plan` is `the address on its network card changed`. Clients restart in batches as after any other change, and `apply` changes the firewall rules of the other nodes too. The [list of installed nodes](adding-and-removing-nodes.md#the-list-of-installed-nodes) has the address with which each agent last started. Two cases follow from that:

- If the agent started by itself since then, for example with its machine, it has the new address already. The next `apply` does not know that and restarts it once more.
- If the list has no such address, for example because an older version of the deployer wrote it, nothing restarts for the address. The next `apply` writes it into the list.

The machines of the [node scaling operator](node-scaling-machines.md) are not in the inventory. `network.cluster_network` counts for them too: their agent looks for its address in this range (see [The address of a scaled machine](node-scaling-machines.md#the-address-of-a-scaled-machine)). The keys of a node and the other keys of `network` for the card do not reach them. With `hosts.servers`, their install script has the addresses of the servers from the last `apply`. If no `apply` on this machine has read the address of a server, `node-scaling install-script` stops for `cluster_interface` and `cluster_network`. For the other keys of `network` it writes the `host` of the server and warns on stderr.

**The firewall can shut a node out.** With `tuning.firewall.default_deny` the servers accept other nodes only from `cluster_cidrs`. If the address that `apply` or `plan` finds on a network card is in none of these ranges, both name the node and its address in a warning. The run goes on. So look at `plan` before the first `apply`.

> [!NOTE]
> **A plan with `network.interface_prefix`, `interface_suffix` or `network.vpn` changes with this version.** Before, only the agent itself took the address of the card, and the other places took `cluster_address` or `host`. Now all of them take the same one. `cluster_address` counts more than these keys, also for the agent. The template in the file of the agent is another one too, so the agents restart once at the next `apply`. Look at `norca-deployer plan` first. If it shows an address that you do not want, set `cluster_address`.

## Firewall

With `tuning.apply_firewall_rules: true` the deployer opens the Norca ports on **Linux** nodes. Windows firewalls are not configured; manage them yourself.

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
| TCP 4651 (direct migration of allocation data, `ports.alloc_migrate`) | Nodes running a client | `migrate_cidrs` of their datacenter, default the cluster addresses of the clients of the same datacenter, see below |
| TCP/UDP 20000-32000 (allocations) | Nodes running a client, with `open_ephemeral_ports` | `ephemeral_cidrs`, default `cluster_cidrs`; **bridge mode only with `nft` on the node**, see below |
| SSH | All, with `default_deny` | Any source |
| `extra_ports` | Nodes of their `roles` (default: nodes running a client) | Their `cidrs`, default `cluster_cidrs` |
| TCP/UDP 53 (DNS stub of the host on docker0) | Linux nodes with `consul.dns_forwarding.docker` | The subnet of `docker0` (see [DNS of the hosts](#dns-of-the-hosts-the-consul-domain)) |

The port 4651 is the one on which a client takes the `ephemeral_disk { migrate = true }` data of an allocation straight from the client of its previous node (`client.alloc_migrate.port`, written when it is not 4651). There is never a direct path between datacenters: there the data goes through the servers. So the deployer opens the port only between the clients of one datacenter. A node running a client (a client, or a master with `client_settings`) allows, from the sources `firewall.migrate_cidrs.<datacenter>` if set, else the cluster address of every node of its datacenter that runs a client, as a `/32` (`/128` for IPv6) each, itself included:

```yaml
tuning:
  firewall:
    migrate_cidrs:
      dc1: [10.1.0.0/24]     # a key must be a datacenter of the plan
```

The source is [the address of the node](#the-address-of-a-node), also when it is on a network card. A client that cannot be reached keeps the rule with the address of its last `apply`. If nobody knows its address, it is left out: `apply` warns that its peers get no rule for it and that a migration from it uses the relay (mode `auto`). A node whose address is otherwise no IP address (a DNS name) is left out with a warning too, and with no source at all the port is not opened (an empty list would mean any). Set `migrate_cidrs` for machines the plan does not list (for example node-group machines), for a DNS name, or to name a range instead of single addresses. The receiving client chooses the mode with `client_settings.alloc_migrate.mode` (`auto`, the default, `direct` or `relay`; it can also be set in `client_defaults`); `ports.alloc_migrate` must not be another port of the agent. That includes the leaf node port of the bus even without `bus.leafnodes`: `ports.bus_leafnode` (default 4652), and also 4652 itself, which the agent keeps when the deployer writes no leaf node port.

`extra_ports` opens static ports of workloads, which are outside the allocation range, e.g. the client port 4222 of the `nats` module:

```yaml
tuning:
  firewall:
    extra_ports:
      - port: "4222"            # or a range "7422-7423"
        proto: tcp              # tcp (default), udp or both
        cidrs: [10.8.0.0/24]    # default cluster_cidrs
        roles: [client]         # default [client]
```

An empty list means **any source**; `plan` prints `ANY source` for such ports. Allocation ports of host network mode are allowed from `ephemeral_cidrs` (`INPUT`). A static port mapped into the bridge (a workload in bridge mode) is reached through the bridge filter below as well: the table lets the sources of `extra_ports` in at the port the connection was made to (`ct original proto-dst`), and to no other port of the bridge.

> [!IMPORTANT]
> **Allocations in bridge mode are limited by the deployer's nftables table, so the node needs `nft`.** The CNI port mapping forwards the traffic to the allocation on the bridge of the client (`nomad`, the default of `bridge_network_name`), so it never reaches `INPUT`, and the forwarding chain of the client accepts it from every source before the forward rules of ufw or firewalld are looked at. The table `inet norca` of the deployer drops new connections into the bridge that do not come from `ephemeral_cidrs`, and a drop of one table is final whatever the chains of the client accept:
>
> - **nftables** backend: with `default_deny`, in the `forward` chain of its table.
> - **ufw** (when it denies incoming traffic: with `default_deny`, or an active ufw with `deny (incoming)` or `reject (incoming)`) and **firewalld**: the deployer loads the table `inet norca` with **only that `forward` filter**, no `input` chain (ufw and firewalld filter the input side). **Without `nft` on the node it does not**: the deployer warns, and a mapped port of an allocation in bridge mode answers every network the node has an address in; install `nftables` with [host packages](host-packages-and-scripts.md). A table that `nft` refuses is a warning too, with the output of `nft`; a table that is loaded but whose boot unit or service cannot be written stays loaded, with a warning that it is not loaded at boot.
> - **iptables** never filters bridge mode (its `INPUT` policy stays `ACCEPT`).
>
> Where the table filters bridge mode (the nftables backend, ufw or firewalld with `nft`), it also filters a task on another bridge of the same node, such as `docker0`, that connects to a mapped port of bridge mode: its subnet is not in `ephemeral_cidrs` unless you add it.
>
> With any source (empty `ephemeral_cidrs` and `cluster_cidrs`) there is nothing to filter and no bridge filter (the nftables backend keeps its table with the `input` chain); otherwise `plan` prints where bridge mode is filtered (`Bridge mode:`). The deployer still writes the forwarding rule of ufw (`ufw status` shows it) and puts the bridge into the trusted zone of firewalld: they let the allocations reach the network, but limit nothing.

**`default_deny: true`** denies incoming traffic unless a rule allows it: the nftables table of the deployer gets the policy `drop` (it still lets in loopback, replies, ICMP and DHCP replies), or ufw is turned on with `ufw default deny incoming` and `allow outgoing` when the node has ufw but no `nft`; a ufw that is already active gets `deny incoming` and keeps its outgoing policy. Before that, the deployer allows the SSH port it connected on and every port `sshd` listens on, so it cannot lock itself out (without `ss`, as on Alpine without `iproute2`: the ports of `sshd -T` that a socket of `/proc/net/tcp` listens on; when it finds none, or cannot list them, port 22 with a warning). A running firewalld already denies by default. Without `nft`, ufw or a running firewalld, `default_deny` fails the node; install `nftables` (or ufw) with [host packages](host-packages-and-scripts.md).

Turning `default_deny` off again does not turn ufw off: it stays on with `deny incoming`, so the deployer keeps the SSH rules it made for `default_deny` and the node stays reachable; turn ufw off or delete those rules yourself if you no longer want them. (The nftables table goes back to the policy `accept`.)

**Backends**, in this order:

- **ufw**, when active: `ufw allow` rules with the source, `ufw route allow out on nomad` rules for bridge-mode allocations and `ufw route allow in on nomad` for their egress. When ufw denies incoming traffic and the node has `nft`, the bridge filter of the table `inet norca` (see above), in the same file and loaded at boot by the same unit or service as with the nftables backend.
- **firewalld**, when running (the default on RHEL): ports open to any source, rich rules for restricted sources, the bridge `nomad` in the trusted zone, without masquerading there (the CNI bridge masquerades the traffic of the allocations itself; a masquerade of that zone, which earlier versions set, would hide the source of every connection into an allocation and is removed); with `nft` on the node, the bridge filter of the table `inet norca` as with ufw.
- **nftables**, when `nft` is installed (Debian 12 and RHEL ship it): the deployer owns the table `inet norca` (IPv4 and IPv6) and writes it whole on every apply to `/etc/nftables.d/norca.nft`, loaded with one `nft -f`. Its `input` chain holds the rules with their sources; its `forward` chain keeps the policy `accept` (Docker and other bridges are left alone) and, with `default_deny`, drops new connections into the client's bridge from other sources than those of `ephemeral_cidrs`. The unit `norca-nftables.service` loads the file again at boot (systemd hosts); on Alpine the OpenRC service `/etc/init.d/norca-nftables` of the boot runlevel does it (after the `nftables` service, before the network). Both start after the `nftables`, `firewalld` and `ufw` services where those are installed, so the table is loaded after the other firewalls; they do not start them. The deployer does not enable the `nftables` service of Alpine: its default ruleset drops every input it does not list, SSH included. Without `default_deny` the policy is `accept`, so the rules restrict nothing; the deployer warns about that.
- **ufw**, when installed but not active, with `default_deny` and without `nft`: it is turned on as above.
- **iptables** (fallback without `nft`): `INPUT` and `FORWARD` rules with the source; a rule with an IPv6 source goes into `ip6tables`, a rule for any source into both (without `ip6tables`, or on a kernel without IPv6 where it fails, the IPv6 rules are left out, with a warning). **They are not persistent across reboots, and if the `INPUT` policy is `ACCEPT` (the default on a plain Debian) they restrict nothing;** the deployer warns about that.

A node that has `nft` and no active ufw (a Debian 12 node, for example) uses the nftables backend; the iptables rules an earlier deployer version made there stay in the running ruleset until the next reboot (they are `ACCEPT` rules and were never persisted). When ufw or firewalld filters a node later, the deployer replaces its nftables table with the bridge filter in one transaction (the `input` chain, whose `drop` policy would still filter what the other firewall lets in, is gone), or removes the table, file and boot unit or service when no bridge filter is wanted (no client, `open_ephemeral_ports` off, any source, a ufw that allows incoming traffic, no `nft`) and when iptables filters the node. A restart of `nftables.service` with a ruleset that starts with `flush ruleset` removes the table until the next `apply` or boot.

**Rule management.** Every rule carries an identifier (`norca:<port>/<proto>:<source>`, as a ufw, iptables or nftables comment). A later `apply` adds the rules the plan asks for first, then removes its own rules the plan no longer asks for (for example after a CIDR change), including the open rules of earlier deployer versions; the nftables backend replaces its whole table in one transaction. Rules it did not create are not touched: when ufw already has the same rule without a comment of the deployer (an administrator's `ufw allow 22/tcp`), the deployer does not add it again, as that would put its comment on the administrator's rule. With firewalld, which has no comments, it records the ports and rich rules it added in `/var/lib/norca-deployer/firewalld` and removes those the plan drops (an old extra port, an old HTTP port, a replaced allocation range), besides the Norca ports of the plan; it never removes an SSH port. It removes them before it adds the new ones, because firewalld joins ranges that overlap; one reload at the end loads both, so a port that stays open is not closed in between. A port that was open before the plan asked for it is not in the record and stays open when the plan drops it.

**Notes**

- Earlier deployer versions set `DEFAULT_FORWARD_POLICY="ACCEPT"` in `/etc/default/ufw`. Forwarded traffic is then not filtered by ufw; the deployer warns, and you should set it back to `DROP`. The policy does not limit bridge mode either way: the table `inet norca` does.
- Ports published by the Docker daemon itself (not by Norca's bridge mode) bypass ufw through Docker's own iptables chains, and so do the mapped ports of Norca's bridge mode on a node without `nft` (see above). Keep such services off public interfaces.
- Firewall problems other than a failed `default_deny` are warnings and do not stop the node.

## Kernel tuning (Linux)

`tuning.apply_sysctl: true` writes `/etc/modules-load.d/norca-bridge.conf` (`bridge`, `br_netfilter`) and `/etc/sysctl.d/99-norca-production.conf`, then runs `sysctl --system` (on Alpine `sysctl -p` of the file, and the `modules` and `sysctl` services of OpenRC, which read both files at boot, are put into the boot runlevel when they are in none):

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

- `file_descriptor_limit` (default 65536): `LimitNOFILE` of the agent service.
- `setup_logrotate`: the agent writes `log_dir/norca.log` and rotates it itself (100 MB, 10 files).
- `windows_long_paths`: see [Windows nodes](windows.md).

## Names in /etc/hosts

The `hosts` section writes names into `/etc/hosts` of the Linux nodes: the servers of the inventory, and hosts of your own (a database, a package mirror, a registry).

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

The lines go into **a section of their own**, between `# BEGIN norca-deployer` and `# END norca-deployer`; the rest of the file is left as it is. A begin line without its end line (edited by hand) fails the apply of the node and leaves the file as it is: put the end line back, or delete the section. The servers come first, then the entries in the order of the plan.

- It is the **first step on a node**, so the names are there for the `pre_install` scripts and the package repositories.
- The file is written **in place**: a bind-mounted `/etc/hosts` (a container), its SELinux label and its mode stay. A second `apply` changes nothing; a section that differs is written again, also one edited by hand.
- **A plan without the section removes it** from the nodes it reaches; the other lines stay.
- The machines of the node scaling operator get the same section from their install script (see [Machines of the node scaling operator](node-scaling-machines.md)); a machine of an image keeps the names of the plan the image was built with.
- **Windows nodes are left out** (their hosts file needs other rights); the apply warns once per Windows node.

The checks: an `address` is an IPv4 or IPv6 address, every name is a host name (letters, digits, hyphens, dots), and a name stands on one line only (case does not matter), the hostnames of the servers included. With `servers`, every master needs a `hostname`, and its address must be an IP: a master whose `host` is a name needs `cluster_address`, `cluster_interface` or `cluster_network` (see [The address of a node](#the-address-of-a-node)).

**The section is meant for a few names.** Every change of it is written on every node, a machine of the node scaling operator is not in the inventory, and the C library reads the file line by line at every lookup. For the names of many nodes use DNS: with Consul, `<node>.node.consul` through [the consul domain](#dns-of-the-hosts-the-consul-domain).

> [!NOTE]
> A task with a network of its own (`network { mode = "bridge" }`) gets an `/etc/hosts` of its allocation, without these lines. They reach tasks of the host network and the `exec` and `raw_exec` tasks without a network of their own. A job reaches a service by its name with `service_address()` of Rigger or a template, not through this file.

## DNS of the hosts: the consul domain

With a Consul agent on every node (for example the `consul` module), `consul.dns_forwarding` makes the Linux nodes resolve `*.consul` through the DNS interface of the local agent (`127.0.0.1:8600` by default):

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

This is **conditional forwarding**: the `consul` domain is answered by Consul, every other name keeps being answered by the resolver the host already has. The deployer does not make Consul the resolver of the host and sets no recursors in Consul.

> [!NOTE]
> **systemd-resolved also asks Consul for other names.** The server of the drop-in is a global `DNS=` server, and systemd-resolved sends a name that matches no routing domain to the servers of every link with `DefaultRoute=` *and* to the global ones, in parallel (systemd-resolved.service(8); seen on Debian 12, systemd 252). Consul refuses such a name (`REFUSED`, it has no recursors) and the answer of the servers of the host is used, so names resolve as before; the Consul agent only sees the extra queries. dnsmasq sends only the domain to Consul.

**The deployer never installs a resolver.** It configures the one the node has, before the directories of the agent are made (after the host packages and the tuning):

- **`systemd-resolved`**, when it runs and the lookups of the host go through it: `127.0.0.53` (or `127.0.0.54`) in `/etc/resolv.conf`, or `resolve` in the `hosts` line of `/etc/nsswitch.conf`. It needs systemd 246 or newer for a port other than 53 in `DNS=`.
- **`dnsmasq`**, when it runs, `/etc/resolv.conf` names `127.0.0.1` (or `::1`), and it reads `/etc/dnsmasq.d` (the unit of Debian passes it; elsewhere `conf-dir=/etc/dnsmasq.d/,*.conf` in `/etc/dnsmasq.conf`, which the package of Alpine has). Alpine nodes (OpenRC) have only this one: see [Alpine: dnsmasq](#alpine-dnsmasq).

`auto` takes the first that applies; an explicit `method` checks the same conditions for that one. A node where neither applies is an error of that node, found before anything is changed on it, with what was found:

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
> **Debian with ifupdown and DHCP:** the package points `/etc/resolv.conf` to the stub of systemd-resolved at once, but systemd-resolved gets the DNS servers of the DHCP lease only with the next lease (dhclient hands them over through `resolvconf`). Until then names outside the `consul` domain do not resolve; the deployer warns (`systemd-resolved has no DNS server but the Consul agent`) on every `apply` until `resolvectl dns` shows a server of the network. Renew the lease (`ifdown`/`ifup` of the interface, or a reboot), or give systemd-resolved its servers with `DNS=` in a file of `/etc/systemd/resolved.conf.d`. Hosts with systemd-networkd or NetworkManager hand the servers over themselves.

**What it writes** (each file starts with `# Managed by norca-deployer. Do not edit.`, or `;` in the trust anchor):

| Method | File | Content |
| --- | --- | --- |
| systemd-resolved | `/etc/systemd/resolved.conf.d/norca-consul.conf` | `[Resolve]`, `DNS=127.0.0.1:8600`, `Domains=~consul` (and `DNSStubListenerExtra=` with `docker`) |
| systemd-resolved | `/etc/dnssec-trust-anchors.d/norca-consul.negative` | `consul`: a negative trust anchor, so that DNSSEC validation (`DNSSEC=yes` or `allow-downgrade`) skips the domain, whose answers Consul does not sign; DNSSEC stays as it is for every other name. A `.negative` file replaces the built-in negative trust anchors of systemd-resolved (the private zones: `10.in-addr.arpa`, `local`, `home.arpa`, ...), so the file lists them too (the list of systemd 252) |
| dnsmasq | `/etc/dnsmasq.d/norca-consul.conf` | `server=/consul/127.0.0.1#8600` |

A file is written only when its content differs, and the resolver is restarted (`systemctl restart systemd-resolved` or `dnsmasq`; on Alpine `rc-service dnsmasq restart`) only when a file changed or was removed; a second `apply` restarts nothing. The agent is not restarted for it. The work is done by a POSIX `sh` script that the deployer uploads to `/var/lib/norca-deployer/consul-dns.sh` and runs; the install script of [scaled machines](node-scaling-machines.md) runs the same functions.

**Docker containers** (`docker: true`, systemd-resolved only, systemd 247 or newer): containers do not use the stub on `127.0.0.53`, so systemd-resolved also listens on the address of `docker0` (`DNSStubListenerExtra=`, read from `ip -4 addr show dev docker0`, never assumed to be `172.17.0.1`), and the Docker daemon gives that address to its containers: `"dns": ["<docker0 address>"]` is merged into `/etc/docker/daemon.json` (every other key kept; the file is made when it is missing; a file that does not parse is refused; the merge uses `jq` or `python3`). Every name of a container then goes through systemd-resolved, so other names resolve as on the host. When `daemon.json` changed, the deployer restarts Docker and warns: **running containers are restarted unless `live-restore` is on**. A node without `docker0` is an error. With `tuning.apply_firewall_rules` the deployer allows TCP and UDP 53 from the `docker0` subnet (rule `norca:53/udp:<subnet>`), which `default_deny` would drop. This covers the default bridge; containers on other Docker networks come from other subnets.

**Turning it off** (`enabled: false` or no block) removes the files above and restarts the resolver when it removed one. The `dns` key of `daemon.json` stays; the deployer warns, because containers then ask an address nobody answers on: remove the key and restart Docker. Decommissioning a node leaves the files, as it leaves the other host settings.

**How to check** on a node:

```bash
resolvectl query consul.service.consul        # systemd-resolved: answered by the Consul agent
getent hosts consul.service.consul            # the resolver of the host (NSS)
dig @127.0.0.1 -p 8600 consul.service.consul  # Consul itself
getent hosts deb.debian.org                   # other names still resolve
docker run --rm busybox nslookup consul.service.consul   # with docker: true
```

Consul answers DNS queries with the rights of its DNS token. The `consul` module (0.2.2 or newer) gives every agent one: its bootstrap creates the `norca-dns` policy (read on nodes, services and prepared queries) and a DNS token, and sets it as `acl.tokens.dns` on every agent, so the names resolve with no manual step (`acl.tokens.dns` needs Consul 1.17 or newer). A Consul not installed by the module, with ACLs that deny by default, answers nothing until every agent has a DNS token that may read nodes and services: set `acl.tokens.dns` in its configuration, or run `consul acl set-agent-token dns <token>` on every agent.

### Alpine: dnsmasq

Alpine runs OpenRC and has no systemd-resolved, so an Alpine node forwards the domain with dnsmasq: `auto` takes it, and `method: systemd-resolved` or `docker: true` is an error of the plan before anything is changed on any node. The deployer drives dnsmasq through OpenRC: `rc-service dnsmasq status` tells whether it runs, and `rc-service dnsmasq restart` makes it read its new file (the `reload` of the Alpine service only clears the cache). The conditions are those of dnsmasq above: started, named in `/etc/resolv.conf` as `127.0.0.1`, and reading `/etc/dnsmasq.d`, which the `/etc/dnsmasq.conf` of the Alpine package does.

Two things of an Alpine host need a setup that the plan does, because the deployer does not manage `/etc/resolv.conf`:

- **dnsmasq needs servers other than those of `/etc/resolv.conf`.** dnsmasq asks the servers `/etc/resolv.conf` names. Once that names `127.0.0.1`, dnsmasq skips it as its own address (`ignoring nameserver 127.0.0.1 - local interface` in the log) and refuses every name it cannot answer itself. Give it the servers of the network in a file of their own (`resolv-file=`) or as `server=` lines. The deployer warns when dnsmasq has neither: `dnsmasq has no DNS server for names outside the consul domain`.
- **The DHCP client rewrites `/etc/resolv.conf`.** With DHCP (`iface eth0 inet dhcp` in `/etc/network/interfaces`, the default of Alpine and of its cloud images) ifupdown-ng starts dhcpcd when it is installed, as on the Alpine cloud images, and else the udhcpc of busybox. Both write the servers of each lease into `/etc/resolv.conf`, and so drop `127.0.0.1` at the next renewal or boot. udhcpc writes them to another file with `RESOLV_CONF` in `/etc/udhcpc/udhcpc.conf`: the one dnsmasq reads. dhcpcd leaves `/etc/resolv.conf` alone with `nohook resolv.conf` in `/etc/dhcpcd.conf`, and its hook `/etc/dhcpcd.exit-hook` writes the servers to that file.

This plan installs dnsmasq on the Alpine nodes and sets it up that way, in a script that runs after the host packages and before the deployer forwards the domain:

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

The script:

- writes the servers that `/etc/resolv.conf` names on its first run to `/etc/resolv.dnsmasq` (it stops with an error when that names no server but dnsmasq), and sets `RESOLV_CONF=/etc/resolv.dnsmasq` in `/etc/udhcpc/udhcpc.conf`, so udhcpc writes the servers of later leases there;
- with dhcpcd, adds `nohook resolv.conf` to `/etc/dhcpcd.conf` and writes `/etc/dhcpcd.exit-hook`, which dhcpcd runs after its own hooks at every lease: it writes the servers of the lease to `/etc/resolv.dnsmasq` and makes `/etc/resolv.conf` name `127.0.0.1` again when the `resolv.conf` hook of a dhcpcd that started before the change rewrote it;
- writes `/etc/dnsmasq.d/local.conf`: dnsmasq asks the servers of `/etc/resolv.dnsmasq` (and reads the file again when the DHCP client changes it), and answers on `127.0.0.1` only (`listen-address`, `bind-interfaces`; the `local-service` of the Alpine `dnsmasq.conf` would answer every host of the local subnets);
- puts dnsmasq into the `default` runlevel and starts it, or restarts it when its file changed (not while OpenRC does not run: an image build);
- makes `/etc/resolv.conf` name `127.0.0.1` only, with its `search`, `domain` and `options` lines.

A second run changes nothing. A host with a static address (`iface eth0 inet static`) has no DHCP client rewriting `/etc/resolv.conf`; the same script works there. A host with another DHCP client (dhclient) must keep that client from writing `/etc/resolv.conf` in the client's own way. The install script of [scaled machines](node-scaling-machines.md) does not run the scripts of the plan: build the image with this setup.

**How to check** on an Alpine node:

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

The archive is downloaded on the operator machine, verified against its `.sha256` file and cached. It is unpacked on a node again only when its digest changed; this does not restart the agent.

## Drivers

`client_settings.drivers` becomes the client's `driver.allowlist`. The default is `[docker, exec]`. `raw_exec` runs tasks without isolation, so it must also be enabled with `enable_raw_exec: true`. What a job may ask of the other drivers, such as privileged containers, devices of the node or capabilities, is set in [`client_settings.driver_options`](configuration.md#driver-options). The Docker engine itself is not installed by the driver setting; install it with [host packages](host-packages-and-scripts.md).

## Paths and volumes

Paths are set per platform in `paths.linux` / `paths.windows`, and per node in `path_overrides`. Defaults:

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

**Windows:** `config_dir`, `tls_dir`, `data_dir` and `log_dir` get rights of their own, so they cannot be a directory of the system or the root of a drive, and `apps_dir`, `programs_dir` and the CNI directories cannot be in `config_dir`, `tls_dir` or `log_dir`. A plan with `config_dir: C:\ProgramData\norca` needs another `cni_config_dir` too, because the default is in it. See [the rights of the directories](windows.md#the-rights-of-the-directories).

**The directory of the programs:** `programs_dir` holds the [programs](host-packages-and-scripts.md#programs) of the plan. A node that gets a program must have a directory of its own for them, which is not one of these, does not contain one and is not inside one:

- on Linux `/bin`, `/sbin`, `/lib` (also `/lib32`, `/lib64` and the like), `/libexec`, `/usr`, `/etc`, `/boot`, `/dev`, `/proc`, `/sys`, `/run`, `/var`, `/root`, `/home`, `/tmp`
- on Windows `C:\Windows`, `C:\Program Files`, `C:\Program Files (x86)`, `C:\ProgramData`, `C:\Users`
- the other directories of the table, and the `custom_host_volumes` that jobs can write

So directories below `/opt` and `/srv` and mount points of your own are left, and other drives on Windows. The root is refused, on Windows that of every drive (`D:\`): the directory gets rights of its own, and the files of the whole drive would lose theirs. `validate` compares the paths as they are written. `apply` compares them again on the node with all links resolved. It also checks that every directory on the way belongs to root and that nobody else can write to it (on Windows: to the Administrators, SYSTEM or TrustedInstaller). A directory that a group can write is refused too. If a test fails, the node stops before a program is uploaded.

Give the programs a directory of their own. The deployer makes it, with all missing directories above it, and deletes it with the last program. A `programs_dir` that was there before stays, but it gets the owner root and the mode 0755 (on Windows an access list of its own, which replaces the rights that the directory and the files in it had from above). So `/srv` itself, or a data directory such as `D:\data`, is a poor choice: use a directory in it.

**Systems with `/opt` as a link into `/var`:** such a `programs_dir` is refused, because it leads into a directory of the system. If only `/opt` is a link, set another one, such as `/srv/programs`. On systems made with ostree (such as Fedora CoreOS), `/srv` and `/usr/local` are links into `/var` too, and none of these works, nor does the target of a link, such as `/var/opt/norca/programs`. What works there is a real directory directly below `/`, such as `/programs`, or a mount point there. The root of these systems is usually read-only, so the image of the system must bring that directory. Without it, the deployer cannot place programs on such a node: use a Norca job, or put the program into the image.

**Native application volumes:** `client_settings.native_app_volumes.enable_defaults: true` creates `bin/` (0755), `work/` (0770), `config/` (0750) and `data/` (0750) under `apps_dir` and registers them as host volumes `native-apps-bin`, `native-apps-work`, `native-apps-config` (read-only) and `native-apps-data`. Jobs using `exec` or `raw_exec` can mount them.

**Custom host volumes:** `client_settings.custom_host_volumes` entries are created with their `mode` (octal; `1777` and `2775` keep the sticky and setgid bits), which is set again on every apply, and `owner` (Linux); without `mode` a new directory is 0755 and an existing one keeps its mode (a workload may have restricted it) and registered as host volumes. The agent refuses to start with a missing host volume directory, so the deployer creates them first.
