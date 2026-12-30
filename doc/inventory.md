# Inventory Directory

<!-- description: Keep the machines of all regions in one directory that the plans of the regions share. -->

A plan can have its machines in two places:

- **In the plan**, under `inventory.masters` and `inventory.clients`. This is the simplest way for a small installation.
- **In a directory**, which `inventory.dir` names. The machines are then in files of their own, and the settings that they share are written once. The plans of all regions use the same directory, and each plan reads its own region.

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

`dir` is relative to the plan. The plan reads `<dir>/defaults.*` and the directory `<dir>/<region>/`, where the region is `metadata.region` (`global` when the plan does not set it).

Use a relative `dir`: the deployer stores relative key paths of the nodes relative to the plan, and with an absolute `dir` outside the checkout it finds the keys only from a checkout at the same place. A `~` at the beginning of `dir` is not expanded, unlike in the paths of keys.

- The machines are in the plan or in the directory, not in both: `dir` together with `masters`, `clients`, `decommission` or `bastions` in the plan is an error.
- The files of a region are all its files with the extension `.hcl`, `.yaml`, `.yml` or `.json`, in the order of their names. You can mix the formats. Only the name `defaults` has a meaning.
- Files with another extension and names that begin with a dot are ignored.
- The files of other regions are not read, so a fault in one region does not stop another one.

No machine is left out without a word. These are errors:

- a region without a directory. The name must match exactly, also on Windows. The error lists the directories that are there;
- a file for machines directly in `<dir>`, or in a directory below the one of a region;
- a link in the directory of a region, or below it, whose target cannot be reached, and a subdirectory there that cannot be read. This holds for every name that does not begin with a dot;
- two files of defaults in one directory, such as `defaults.hcl` and `defaults.yaml`.

## A file of a region

A file has the keys of the `inventory` block of a plan: `masters`, `clients`, `decommission` and `bastions`. So you can move a list from a plan into a file as it is. The lists of all files are joined.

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

A file with the name `defaults` has what several nodes share. It has three blocks, each with the keys of a node, and it can have [`bastions`](#bastions):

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

`cluster_interface` is the network card with the address that the other nodes use. So the entry of a machine needs only its `host`, and the deployer reads the other address on the machine (see [The address of a node](networking-and-tuning.md#the-address-of-a-node)). A machine whose card has another name sets its own `cluster_interface`, and one with a special address sets `cluster_address`, which counts more.

If the provider gives the cards their names, take `cluster_network = "10.8.0.0/16"` in place of `cluster_interface`: the address is then the one of the machine in this range. One file of defaults can have only one of the two keys. A more specific place replaces the other key of a more general one: a node with its own `cluster_interface` takes its card, also if the defaults have `cluster_network`, and the other way round. If the range is the same for all regions, `network.cluster_network` in the plan is one line for all of them.

### Which value counts

A later place in this list wins over an earlier one:

1. `client_defaults` of the plan
2. `node` in `<dir>/defaults`
3. `masters` or `clients` in `<dir>/defaults`
4. `node` in the `defaults` of the region
5. `masters` or `clients` in the `defaults` of the region
6. the node itself

The deployer then fills what is still empty with its built-in defaults.

- **Blocks are joined** key by key at every depth, and so are maps such as `meta`.
- **A list or a single value replaces** the earlier one.
- **A written value counts**, also `false`, `0`, `""` and `[]`. So `become = false` on a node wins over `become = true` in the defaults. Only a `null` in YAML or JSON counts as not written.

> [!NOTE]
> Two rules of `client_defaults` differ from those of a plan with its machines in it. There, a boolean is true when `client_defaults` or the node sets it, and the node takes the block of a driver in `driver_options` whole. With a directory, a written `false` wins, and the blocks of `driver_options` are joined key by key as all other blocks are. To refuse on one node what the defaults allow, write the key with `false` or an empty list.

`client_defaults` reaches a server only when the server has `client_settings`, on the node or in the defaults. It never gives a server `drain_on_shutdown`.

### What defaults cannot have

- `client_settings` and `server_settings` in `node`. A server with `client_settings` runs jobs, and `node` is for every server too. Write them in `masters` or `clients`.
- What belongs to one machine: `host`, `hostname`, `cluster_address`, `connection.forward_port` and `libvirt.migration_address`.

Defaults do not reach the entries of `decommission`. Such an entry takes what it leaves out from the [list of installed nodes](adding-and-removing-nodes.md#the-list-of-installed-nodes).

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

- A name can be given only once for a region, and the bastions in `<dir>/defaults` count for every region. Two bastions with the same name are an error, not an override.
- `bastion = ""` on a node takes the bastion of the defaults away: the deployer connects to that node directly. A node with `mode = "local"` needs it too.
- **One login key can serve all machines.** A bastion without a login of its own takes `ssh_key_path`, `ssh_private_key`, `ssh_key_passphrase`, `ssh_agent` and `ssh_certificate_path` from `connection` in the `node` defaults, as in the example. It takes all of them or none: with a key, `ssh_agent`, a certificate or a password of its own it takes nothing. It never takes the password or the user of the nodes.
- `forward_port` belongs to one node, so it cannot be in the defaults.

## Paths and secrets

A relative path of a node or of a bastion is relative **to the file it is written in**, since plans in different directories read that file. This holds for `connection.ssh_key_path`, `connection.ssh_certificate_path`, `connection.known_hosts_file`, `client_settings.driver_options.docker.auth.config_file`, and `ssh_key_path`, `ssh_certificate_path` and `known_hosts_file` of a bastion. A path that begins with `~/` and an absolute path stay as they are.

When the defaults set `ssh_private_key`, a node that sets `ssh_key_path` must also set `ssh_private_key = ""`, because the private key wins over the path.

When the defaults set `ssh_certificate_path`, a node with another key must also set its own certificate, or `ssh_certificate_path = ""` for none. A node that does not use the SSH agent of the defaults sets `ssh_agent = false`.

An `!enc:` value works in every file. The deployer decrypts it with the master key of the plan, so the plans that share a file need the same master key.

## See where a node is written

`norca-deployer plan --offline` shows the file and the entry of each node without a connection to the nodes, and `plan` without the flag shows them too. The entries count from 0:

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

The deployer knows an installed node by its name, not by its file. The move alone changes nothing on the machines. If `client_defaults` and a node set the same boolean or the same driver in `driver_options`, compare them with [the rules above](#which-value-counts) first.
