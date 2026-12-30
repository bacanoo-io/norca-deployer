# Norca Deployer Documentation

The Norca deployer installs and maintains [Norca](https://github.com/bacanoo-io/norca) clusters from a declarative plan. It is a single binary that runs on the machine of the operator (Linux, macOS or Windows) and connects to the nodes over SSH. The nodes need no agent of the deployer, no Python and no internet access.

## Contents

| Document | Topic |
| --- | --- |
| [Getting started](getting-started.md) | Install the deployer, write a first plan, deploy, update |
| [Taking over a running cluster](import.md) | `norca-deployer import` writes the plan and the local state of a cluster that has none, for example after both were lost, and shows what an `apply` would change |
| [How apply works](how-apply-works.md) | The stages, how changes are found, rolling restarts, why a second run changes nothing, the local state, and what `plan` shows before an `apply` |
| [Status of a cluster](status.md) | `norca-deployer status` shows nodes, servers, clients, certificates and backups at a glance. A monitoring system can use it as a check |
| [Configuration reference](configuration.md) | Every key of the plan with its default, in YAML and HCL |
| [Command reference](commands.md) | Every command with its parameters and flags, the global flags and the exit codes |
| [Security](security.md) | CA and certificates, gossip encryption, ACLs, secrets, SSH host keys |
| [Restore a cluster from a backup](restore.md) | How to build a region again after the loss of all its servers: what you need, the steps, what waits for you after it, and a drill |
| [Rotation of the cluster CA](ca-rotation.md) | How to replace the CA of a running cluster, also after its key was stolen or lost: the steps, the machines outside the plan, and the way back |
| [Supported systems](supported-platforms.md) | The operating systems, init systems, architectures and package managers that the deployer supports, in one place |
| [Host packages and scripts](host-packages-and-scripts.md) | One block per package manager (`apt`), APT repositories, local `.deb` files, pins, holds, programs that are one file, and scripts in `bash` or `sh` |
| [libvirt on the hosts](libvirt.md) | The `libvirt` block: libvirt, QEMU and KVM on the VM hosts, RBD drivers, live migration over TLS with a libvirt CA per region, the migration address, deferred restarts, and removal. The `vm` block: the VM driver of Norca and its pools |
| [File systems on disks](storage.md) | The `storage` block: a file system on an empty disk of a node, its mount, how to take over a file system, and why a disk with data is never formatted |
| [Networking and tuning](networking-and-tuning.md) | Advertise addresses, ports, the firewall, names in `/etc/hosts`, sysctl, CNI and volumes |
| [Node labels, pools and resources](node-labels-and-pools.md) | Meta labels and the node class, client defaults, node pools, host networks, reserved resources, drain on shutdown and dynamic ports |
| [Inventory directory](inventory.md) | The machines of all regions in one directory that the plans share: the files per region, the defaults, and which value counts |
| [Adding and removing nodes](adding-and-removing-nodes.md) | New nodes, the decommission of nodes, and the list of installed nodes |
| [Server roles](server-roles.md) | Voters, standbys and observers, and the `autopilot` section that lets a standby take the vote of a failed voter |
| [Machines of the node scaling operator](node-scaling-machines.md) | What a scaled machine needs, the install script for an image or the first boot, and where the keys are |
| [Bootstrap secrets and ACL policies](secrets-and-policies.md) | Namespaces (`norca-system` for the operator modules), secrets and Variables after the cluster is up, generated values, ACL policies that are bound to jobs, and an example with NATS |
| [Rigger stacks](rigger.md) | A stack of Rigger modules that `apply` applies: the base services of a new cluster |
| [GitOps](gitops.md) | How Rigger stacks are applied from Git repositories: `gitops run`, `apply` and the webhook daemon, which can also compare the nodes with the plan |
| [The GitOps operator](gitops-operator.md) | `norca-gitops`, the GitOps controller as a job of the cluster: the `Binding` objects, their secrets and `allowed_urls`, the webhook, high availability, and `--object` |
| [Platform workbook](workbook.md) | How the objects of a running platform come from a workbook (a directory of files) and are applied as Rigger stacks (`workbook plan`, `workbook apply`, `workbook import`) |
| [The watcher of a workbook](workbook-watch.md) | `workbook watch` keeps the platform equal to a workbook in Git, continuously. The page also describes its API, the change windows and the freeze file |
| [Platform workbook runbook](workbook-runbook.md) | The steps from an empty or existing cluster to a GitOps daemon that applies the workbook |
| [Several datacenters with NATS](multi-datacenter.md) | One region over several datacenters, the event stream on the system bus, and a NATS cluster for the applications |
| [Multi-region](multi-region.md) | Every region is a cluster of its own, with its own plan, CA and gossip key. The page also describes the CLI and the UI per region, and one GitOps repository for every region |
| [Windows nodes](windows.md) | What is different on Windows clients and servers |

Complete plans with comments are in [../examples](../examples):

- A single node, and a cluster as in production (YAML and HCL).
- A local development node.
- One region over three datacenters with NATS.
- How nodes are added and decommissioned.
- Two regions with one inventory directory.

## Writing these documents

These files are the source of the [Deployer section](https://bacanoo-io.github.io/norca-doc/docs/deployer/) of the Norca documentation. norca-doc copies `README.md`, `doc/*.md`, `examples/nodes/` and `examples/inventory/` with `scripts/sync-deployer-docs.py`, and checks every day that its pages are equal to them. The exceptions are `gitops.md`, `gitops-operator.md` and `workbook*.md`, which the GitOps section of norca-doc covers by hand. Change the text here, never in norca-doc.

How the text is written:

- Write short, active sentences that name who does something: the deployer, `apply`, the server.
- Put the condition before the instruction: "If the node has no `bash`, write the script for `sh`."
- Use no bold, except in the titles of steps. If a sentence is the main point of a part, put it first in its paragraph.
- Use no semicolons. Write two sentences.
- Use one word for one thing. The plan is the file that describes a cluster. A key is one name in the plan, and a section is a block of names. A node is a machine that the plan names.

How the Markdown is written:

- Write GitHub-flavored Markdown that reads well on GitHub: lists, tables, fenced code blocks, Mermaid, GitHub alerts (`> [!NOTE]`, `> [!WARNING]`, ...).
- Link other pages and the examples with relative paths, and pages of the Norca documentation with their full `https://bacanoo-io.github.io/norca-doc/...` address. The sync turns both into links of the site.
- `<!-- description: text -->` right after the H1 sets the description of the page on the site. Without it, the first sentence is used.
- `<!-- steps -->` and `<!-- /steps -->` around an ordered list whose items start with a bold title (`1. **Write a plan.** text`) make a steps block on the site. GitHub shows the plain list.
- `commands.md` comes from the help texts of the program. Change the text in `cmd/norca-deployer`, then run `make commands`. A test fails when the page and the program differ.
- A new page, a renamed page or a new example file also needs an entry in the sync script of norca-doc.

## Architecture in one picture

```mermaid
flowchart LR
    subgraph Operator machine
        Plan["Plan (YAML / HCL)"] --> Engine["Deployer engine"]
        Key["Master key (optional)"] --> Engine
        Engine --> State["Local state<br/>certs/, .norca-deployer/"]
        Engine --> Cache["Artifact cache<br/>Norca, CNI"]
    end
    Engine -- "SSH / SFTP" --> S1["Server nodes"]
    Engine -- "SSH / SFTP" --> C1["Client nodes"]
    Engine -- "norca CLI on the first server" --> API["Norca HTTP API<br/>ACL bootstrap, secrets, Rigger stack"]
```

- The plan is one file per region. Its machines can be in an [inventory directory](inventory.md). YAML and HCL use the same keys.
- The engine checks the plan, prepares every node in parallel and restarts what changed in a safe order. At the end it does the post-cluster tasks: ACL bootstrap, secrets, the Rigger stack and GitOps.
- The transport is native Go SSH and SFTP. On Linux, `become` runs commands through `sudo` or `doas`. On Windows, commands run as PowerShell.
- The local state is next to the file of the plan: the CA, the gossip key, the ACL management token, the trusted host keys and the downloaded artifacts.
