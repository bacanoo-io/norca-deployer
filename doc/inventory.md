# Inventory Directory

<!-- description: Keep the machines of all regions in one directory that the plans of the regions share. -->

A plan can have its machines in two places:

- In the plan, under `inventory.masters` and `inventory.clients`. This is the simplest way for a small installation.
- In a directory, which `inventory.dir` names. The machines are then in files of their own, and you write the values that they share only once. The plans of all regions use the same directory, and each plan reads its own region.

This page describes the directory. A complete example with two regions is in [examples/inventory](../examples/inventory).

## The layout

```text
norca/
  inventory/
    defaults.hcl          # what the nodes of every region have
    us-east/
      defaults.hcl        # what the nodes of us-east have
      servers.hcl         # masters { ... }
      clients-web.hcl     # clients { ... }
      clients-db.hcl
    eu-west/
      nodes.yaml          # servers and clients in one file are fine too
  us-east/
    cluster.hcl           # the plan, with metadata.region = "us-east"
  eu-west/
    cluster.hcl
```

```hcl
# us-east/cluster.hcl
metadata {
  name   = "shop-us-east"
  region = "us-east"
}

inventory {
  dir = "../inventory"
}
```

`dir` is relative to the plan. The plan reads `<dir>/defaults.*` and the directory `<dir>/<region>/`. The region is `metadata.region`, or `global` if the plan does not set it.

Use a relative `dir`. The deployer stores relative key paths of the nodes relative to the plan. With an absolute `dir` outside the checkout, it finds the keys only from a checkout at the same place. The deployer does not expand a `~` at the beginning of `dir`, but it does expand one in the paths of keys.

- The machines are in the plan or in the directory, but not in both. If the plan has `dir` together with `masters`, `clients`, `decommission` or `bastions`, this is an error.
- The files of a region are all its files with the extension `.hcl`, `.yaml`, `.yml` or `.json`, in the order of their names. You can mix the formats. Only the name `defaults` has a meaning.
- The deployer ignores files with another extension and names that begin with a dot.
- It does not read the files of other regions, so a fault in one region does not stop another one.

The deployer never leaves a machine out without a message. These are errors:

- A region has no directory. The name must match exactly, also on Windows. The error lists the directories that are there.
- A file for machines is directly in `<dir>`, or in a directory below the one of a region.
- The target of a link in the directory of a region, or below it, cannot be reached, or a subdirectory there cannot be read. This holds for every name that does not begin with a dot.
- A directory has two files of defaults, such as `defaults.hcl` and `defaults.yaml`.

## A file of a region

A file has the keys of the `inventory` block of a plan: `masters`, `clients`, `decommission` and `bastions`. So you can move a list from a plan into a file as it is. The deployer joins the lists of all files.

```hcl
# inventory/us-east/clients-web.hcl
clients {
  hostname = "us-east-web-1"
  host     = "10.1.0.21"
}

clients {
  hostname   = "us-east-web-2"
  host       = "10.1.0.22"
  datacenter = "us-east-b"
}
```

The [configuration reference](configuration.md#inventory) describes the keys of a node.

## Defaults

A file with the name `defaults` has what several nodes share. It can have three blocks, each with the keys of a node, and it can have [`bastions`](#bastions):

| Block | For |
| --- | --- |
| `node` | Servers and clients |
| `masters` | Servers |
| `clients` | Clients |

```hcl
# inventory/us-east/defaults.hcl
node {
  datacenter        = "us-east-a"
  cluster_interface = "wg0"
  connection {
    ssh_user     = "deploy"
    ssh_key_path = "~/.ssh/norca-deploy"
    become       = true
  }
}

clients {
  client_settings {
    node_pool = "general"
  }
}
```

`cluster_interface` is the network card with the address that the other nodes use. So the entry of a machine needs only its `host`, and the deployer reads the other address on the machine (see [The address of a node](networking-and-tuning.md#the-address-of-a-node)). If the card of a machine has another name, set `cluster_interface` on this machine. If a machine has a special address, set `cluster_address` on it, which counts more.

If the cards have other names on each machine, for example because the provider names them, set `cluster_network = "10.8.0.0/16"` in place of `cluster_interface`. The deployer then takes the address that the machine has in this range.

A file of defaults can have only one of the two keys, also if they are in different blocks of the file. A more specific place replaces the key of a more general one. For example, a node with its own `cluster_interface` takes its card, also if the defaults have `cluster_network`. If the range is the same for all regions, set it once in the plan as `network.cluster_network`.

### Which value counts

A later place in this list wins over an earlier one:

1. `client_defaults` of the plan
2. `node` in `<dir>/defaults`
3. `masters` or `clients` in `<dir>/defaults`
4. `node` in the `defaults` of the region
5. `masters` or `clients` in the `defaults` of the region
6. The node itself

The deployer then fills what is still empty with its built-in defaults.

- Blocks are joined key by key at every depth, and so are maps such as `meta`.
- A list or a single value replaces the earlier one.
- A written value counts, also `false`, `0`, `""` and `[]`. So `become = false` on a node wins over `become = true` in the defaults. Only a `null` in YAML or JSON counts as not written.

> [!NOTE]
> Two rules of `client_defaults` differ from those of a plan with its machines in it. In such a plan, a boolean is true if `client_defaults` or the node sets it, and the node takes the block of a driver in `driver_options` whole. With a directory, a written `false` wins, and the blocks of `driver_options` are joined key by key as all other blocks are. To refuse on one node what the defaults allow, write the key with `false` or an empty list.

`client_defaults` reaches a server only if the server has `client_settings`, on the node or in the defaults. It never gives a server `drain_on_shutdown`.

### What defaults cannot have

- `client_settings` and `server_settings` in `node`. A server with `client_settings` runs jobs, and `node` is for every server too. Write them in `masters` or `clients`.
- What belongs to one machine: `host`, `hostname`, `cluster_address`, `connection.forward_port` and `libvirt.migration_address`.

Defaults do not reach the entries of `decommission`. Such an entry takes what it leaves out from the [list of installed nodes](adding-and-removing-nodes.md#the-list-of-installed-nodes).

## One block for many machines

The blocks `libvirt`, `vm` and `storage` of a plan can select their nodes by the node pool. So a region with 1000 machines needs no list of names in the plan. In this example, most machines of the region are VM hosts, and their pool is in the defaults:

```text
inventory/
  eu-west/
    defaults.hcl        # node_pool = "kvm" for the clients
    servers.hcl
    kvm-rack-01.yaml    # 40 machines
    kvm-rack-02.yaml    # 40 machines
    web.yaml            # the clients that are in another pool
```

```hcl
# inventory/eu-west/defaults.hcl
clients {
  client_settings {
    node_pool = "kvm"
  }
}
```

```yaml
# inventory/eu-west/kvm-rack-01.yaml
clients:
  - {host: 10.2.1.1, hostname: kvm-01-01, storage_devices: {vms: /dev/disk/by-id/nvme-Example_SSD_2TB_A101}}
  - {host: 10.2.1.2, hostname: kvm-01-02, storage_devices: {vms: /dev/disk/by-id/nvme-Example_SSD_2TB_A102}}
```

```yaml
# inventory/eu-west/web.yaml
clients:
  - {host: 10.2.9.1, hostname: web-01, client_settings: {node_pool: web}}
```

```hcl
# eu-west/cluster.hcl
libvirt {
  node_pools = ["kvm"]
}

vm {
  node_pools = ["kvm"]
  pools "local" {
    path = "/srv/vms"
  }
}

storage "vms" {
  node_pools = ["kvm"]
  mount      = "/srv/vms"
}

inventory {
  dir = "../inventory"
}
```

To add a rack, add its file. The plan does not change. The rules are in [Select nodes by their pool](node-labels-and-pools.md#select-nodes-by-their-pool).

## Variables

The files of the directory can use the [variables](configuration.md#variables) of the plan. So a file that all regions share can have a value that is different in each region:

```hcl
# inventory/defaults.hcl
node {
  connection {
    ssh_user = "${var.login}"
  }
}

clients {
  client_settings {
    meta {
      domain = "${var.domain}"
    }
  }
}
```

```hcl
# us-east/cluster.hcl
variables {
  login  = "deploy"
  domain = "us-east.example.com"
}
```

```hcl
# eu-west/cluster.hcl
variables {
  login  = "admin"
  domain = "eu-west.example.com"
}
```

- Only the plan has the block `variables`. In a file of the directory it is an error.
- Each plan that reads a file must have the variables of the file. A missing one is an error that names the file and the key.
- `norca-deployer validate` warns about a variable that is used neither in the plan nor in the files of its region.
- A relative path in a variable is relative to the file with the reference, as [every path](#paths-and-secrets) there.

## Bastions

A [bastion](configuration.md#bastions) is a machine through which the deployer reaches the nodes. Its block can be in any file of the region, or in the `defaults` of the region or of the directory. The nodes of a region mostly share one, so write its name into the defaults of the nodes:

```hcl
# inventory/us-east/defaults.hcl
bastions "us-east" {
  host     = "bastion.us-east.example.com"
  ssh_user = "jump"
}

node {
  connection {
    ssh_user     = "deploy"
    ssh_key_path = "~/.ssh/norca-deploy"
    become       = true
    bastion      = "us-east"
  }
}
```

- You can give a name only once for a region, and the bastions in `<dir>/defaults` count for every region. Two bastions with the same name are an error, and one does not override the other.
- `bastion = ""` on a node takes the bastion of the defaults away, so the deployer connects to that node directly. A node with `mode = "local"` needs it too.
- `forward_port` belongs to one node, so it cannot be in the defaults.

### One login key for all machines

One login key can serve all machines. If a bastion has no login of its own, it takes the login from `connection` in the `node` defaults, as in the example. This login is `ssh_key_path`, `ssh_private_key`, `ssh_key_passphrase`, `ssh_agent` and `ssh_certificate_path`.

The bastion takes all of these or none. If it has a key, `ssh_agent`, a certificate or a password of its own, it takes nothing. It never takes the password or the user of the nodes.

## Paths and secrets

A relative path of a node or of a bastion is relative to the file in which it is written, because plans in different directories read that file. This holds for these keys:

- `connection.ssh_key_path`, `connection.ssh_certificate_path`, `connection.known_hosts_file` and `client_settings.driver_options.docker.auth.config_file` of a node.
- `ssh_key_path`, `ssh_certificate_path` and `known_hosts_file` of a bastion.

A path that begins with `~/` and an absolute path stay as they are.

If the defaults set `ssh_private_key`, a node that sets `ssh_key_path` must also set `ssh_private_key = ""`, because the private key wins over the path.

If the defaults set `ssh_certificate_path`, a node with another key must also set its own certificate, or `ssh_certificate_path = ""` for none. If a node does not use the SSH agent of the defaults, set `ssh_agent = false` on it.

An `!enc:` value works in every file. The deployer decrypts it with the master key of the plan, so the plans that share a file need the same master key.

## See where a node is written

`norca-deployer plan --offline` shows the file and the entry of each node without a connection to the nodes. `plan` without the flag shows them too. The entries count from 0:

```text
Node Status (3):
  - us-east-server-1     10.1.0.11       master installed v0.2.0 (../inventory/us-east/servers.hcl: masters[0])
  - us-east-web-1        10.1.0.21       client installed v0.2.0 (../inventory/us-east/clients-web.hcl: clients[0])
  - us-east-web-2        10.1.0.22       client new (../inventory/us-east/clients-web.hcl: clients[1])
```

With `-o json` the key is `source`. The errors of `validate` name a node in the same way:

```text
../inventory/us-east/clients-web.hcl: clients[1] (10.1.0.22): "10.1.0.22" is also used by ../inventory/us-east/clients-db.hcl: clients[0] (10.1.0.22)
```

## Move from the plan into a directory

1. Make the directory `<dir>/<region>/`.
2. Move the blocks `masters`, `clients`, `decommission` and `bastions` from the plan into a file there.
3. Make the relative paths of the nodes and bastions relative to that file.
4. Set `inventory.dir` in the plan.
5. Run `norca-deployer plan`. Under `Node Status`, every node must still be `installed`, and none `new` or `MISSING`. The last line must be `Plan: nothing to change.`, unless the nodes already differed from the plan before the move.

The deployer knows an installed node by its name, and not by its file. The move alone changes nothing on the machines. If `client_defaults` and a node set the same boolean or the same driver in `driver_options`, compare them with [the rules above](#which-value-counts) first.
