# Norca Deployer Documentation

Norca Deployer installs and maintains [Norca](https://github.com/bacanoo-io/norca) clusters from a declarative plan. It is a single binary that runs on an operator machine (Linux, macOS or Windows) and reaches the nodes over SSH. The nodes need no agent, no Python and no internet access.

## Contents

| Document | Topic |
| --- | --- |
| [Getting started](getting-started.md) | Install the tool, write a first plan, deploy, update |
| [How apply works](how-apply-works.md) | Stages, change detection, rolling restarts, idempotency, local state, and what `plan` shows before an `apply` |
| [Status of a cluster](status.md) | `norca-deployer status`: nodes, servers, clients, certificates and backups at a glance, also as a check for a monitoring system |
| [Configuration reference](configuration.md) | Every key of the plan with defaults, YAML and HCL |
| [Security](security.md) | CA and certificates, gossip encryption, ACLs, secrets, SSH host keys |
| [Supported systems](supported-platforms.md) | The operating systems, init systems, architectures and package managers the deployer installs on, in one place |
| [Host packages and scripts](host-packages-and-scripts.md) | One block per package manager (`apt`), APT repositories, local `.deb` files, pins, holds, programs that are one file, scripts in `bash` or `sh` |
| [libvirt on the hosts](libvirt.md) | The `libvirt` block: libvirt, QEMU and KVM on the VM hosts, RBD drivers, live migration over TLS with a libvirt CA per region, the migration address, deferred restarts, removal |
| [Networking and tuning](networking-and-tuning.md) | Advertise addresses, ports, firewall, names in `/etc/hosts`, sysctl, CNI, volumes |
| [Node labels, pools and resources](node-labels-and-pools.md) | Meta and node class, client defaults, node pools, host networks, reserved resources, drain on shutdown, dynamic ports |
| [Inventory directory](inventory.md) | The machines of all regions in one directory that the plans share: files per region, defaults, which value counts |
| [Adding and removing nodes](adding-and-removing-nodes.md) | New nodes, decommissioning, the list of installed nodes |
| [Server roles](server-roles.md) | Voters, standbys and observers; the `autopilot` section that lets a standby take the vote of a failed voter |
| [Machines of the node scaling operator](node-scaling-machines.md) | What a scaled machine needs, the install script for an image or the first boot, where the keys are |
| [Bootstrap secrets and ACL policies](secrets-and-policies.md) | Namespaces (`norca-system` for the operator modules), secrets and Variables after the cluster is up, generated values, job-bound ACL policies, NATS example |
| [Rigger stacks](rigger.md) | A stack of Rigger modules applied by `apply`: the base services of a new cluster |
| [GitOps](gitops.md) | Rigger stacks applied from Git repositories: `gitops run`, `apply` and the webhook daemon, which can also compare the nodes with the plan |
| [The GitOps operator](gitops-operator.md) | `norca-gitops`, the GitOps controller as a job of the cluster: the `Binding` objects, their secrets and `allowed_urls`, the webhook, high availability, `--object` |
| [Platform workbook](workbook.md) | The objects of a running platform from a workbook (a directory of files), applied as Rigger stacks (`workbook plan`, `workbook apply`, `workbook import`) |
| [The watcher of a workbook](workbook-watch.md) | `workbook watch`: a workbook in Git kept on the platform continuously, its API, change windows, the freeze file |
| [Platform workbook runbook](workbook-runbook.md) | From an empty or existing cluster to a GitOps daemon that applies the workbook, step by step |
| [Several datacenters with NATS](multi-datacenter.md) | One region over several datacenters, the event stream on the system bus, a NATS cluster for the applications |
| [Multi-region](multi-region.md) | Every region its own cluster with its own plan, CA and gossip key; the CLI and the UI per region; one GitOps repository for every region |
| [Windows nodes](windows.md) | What differs on Windows clients and servers |

Complete, commented plans are in [../examples](../examples): a single node and a production-style cluster (YAML and HCL), a local development node, one region over three datacenters with NATS, adding and decommissioning nodes, and two regions with one inventory directory.

## Writing these documents

These files are the source of the [Deployer section](https://bacanoo-io.github.io/norca-doc/docs/deployer/) of the Norca documentation: norca-doc copies `README.md`, `doc/*.md` (except `gitops.md`, `gitops-operator.md` and `workbook*.md`, which its GitOps section covers by hand) and `examples/nodes/` with `scripts/sync-deployer-docs.py`, and checks every day that its pages equal them. Change the text here, never in norca-doc.

- Write GitHub-flavoured Markdown that reads well on GitHub: bold, lists, tables, fenced code blocks, Mermaid, GitHub alerts (`> [!NOTE]`, `> [!WARNING]`, ...). Link other pages and the examples with relative paths, and pages of the Norca documentation with their full `https://bacanoo-io.github.io/norca-doc/...` address; the sync turns both into links of the site.
- `<!-- description: text -->` right after the H1 sets the description of the page on the site; without it the first sentence is used.
- `<!-- steps -->` and `<!-- /steps -->` around an ordered list whose items start with a bold title (`1. **Write a plan.** text`) make a steps block on the site. GitHub shows the plain list.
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

- **Plan:** one file per region, whose machines may be in an [inventory directory](inventory.md). YAML and HCL use the same keys.
- **Engine:** validates the plan, prepares every node in parallel, restarts what changed in a safe order and finishes with the post-cluster tasks: ACL bootstrap, secrets, the Rigger stack and GitOps.
- **Transport:** native Go SSH and SFTP. On Linux, `become` runs commands through `sudo`; on Windows, commands run as PowerShell.
- **Local state:** the CA, the gossip key, the ACL management token, trusted host keys and downloaded artifacts live next to the plan file.
