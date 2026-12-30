# Norca Deployer

The Norca deployer installs and maintains [Norca](https://github.com/bacanoo-io/norca) clusters. It is a single binary that reads a declarative plan (YAML or HCL). It connects to the nodes over SSH, or runs locally, and it installs, configures and upgrades the Norca agents. The deployer is idempotent, so it is safe to run it again. You do not have to install anything on the nodes first.

## Features

- Servers and clients run on Linux nodes (Debian, Ubuntu, RHEL and its rebuilds, Alpine) and on Windows nodes. The deployer finds out the family, the package manager and the init system (systemd, OpenRC) of each node before it changes anything. Each node can have its own datacenter. There can be several regions, and each region is a cluster of its own.
- Rolling restarts touch only the nodes that changed. Clients restart in batches, and servers one at a time. A server restarts only while all other servers are healthy, and the deployer then waits until it is healthy, has a leader and sees all Raft peers. A new cluster starts all servers at once.
- The deployer secures the cluster with:
  - An internal CA with mTLS certificates (`server.<region>.norca`, `client.<region>.norca`), optional SPIFFE IDs in all certificates, and intermediate CAs for systems with a PKI of their own.
  - A rotation of the cluster CA while the cluster runs, one step with each `apply`.
  - Gossip encryption (`AUTO_GENERATE`).
  - ACL bootstrap. The management token is stored locally, encrypted with AES-256-GCM if a master key exists.
  - Secrets in the plan as inline `!enc:v1:...` values.
- The deployer downloads the Norca binary (the musl build on Alpine) and the CNI plugins to the machine of the operator, checks their SHA-256 and caches them, or it takes them from local files. Then it copies them to the nodes, so the nodes need no internet access.
- Host packages have one block per package manager, and each block can pin versions:
  - APT repositories (deb822 with a `Signed-By` keyring, pin priority, repository auth) and local `.deb` files, with `apt-mark hold`.
  - dnf repositories (`gpgcheck`, priority, package filters, auth) and local `.rpm` files, with versionlock.
  - apk repositories (their RSA keys, tagged repositories) and local `.apk` files, with the version in `/etc/apk/world` as the hold.
- Programs that are one file come from an `https` URL or from the machine of the operator. The deployer downloads each once, compares it with its SHA-256 and places it in a directory of the nodes that only root can write.
- Scripts run in the phases `pre_install`, `post_packages` and `post_install`, with bash or sh on Linux nodes and Windows PowerShell on Windows nodes. Each script has a timeout and an environment that can hold secrets. It runs again only when the script, its environment or a program that it names changed.
- By default, the agent listens only on the cluster address of its node, and on loopback for the local CLI. On Linux nodes, firewall rules (ufw, firewalld, nftables or iptables) limit the API, the cluster ports and the allocation ports to the CIDRs that you give. `default_deny` denies the rest without locking out SSH.
- The plan can give the cluster address of a node by the name of its network card or by the range of the network. The deployer then reads the address on the machine.
- Tuning covers sysctl, kernel modules and log rotation.
- The plan sets the labels and the resources of the nodes: meta labels and the node class (with cluster-wide `client_defaults`), node pools, host networks, reserved resources, drain on shutdown, and the dynamic port range, which is kept in step with the firewall. `extra` takes other keys of the agent configuration.
- `plan` reads the nodes and the cluster and shows each change before an `apply` makes it. `status` shows the nodes, servers, clients, certificates and the last backup at a glance, with an exit code for a monitoring system.
- To install a new node, you add it to the plan. `inventory.decommission` drains nodes or removes them from Raft, and uninstalls them. The deployer keeps a list of installed nodes, so an apply stops if a node was only deleted from the plan.
- After the cluster is up, the deployer creates:
  - The namespaces of the plan, and always `norca-system`, where the operator modules run and keep their tokens.
  - ACL policies that are bound to jobs.
  - Secrets of the built-in secret store and Variables. Their values can be plain, encrypted, from files or generated once (passwords, NATS NKeys).
- The plan can have a stack of modules of [Rigger](doc/rigger.md), the package manager of Norca. The deployer packs it with the Rigger library of Norca and sends the package through the first server to the servers, which evaluate and apply it.
- GitOps applies Rigger stacks straight from Forgejo, Gitea, GitHub and GitLab repositories, which the deployer reads into memory:
  - It runs once with `gitops run`, on every `apply`, and on every push with the webhook listener `gitops daemon`, which checks the HMAC of each webhook and debounces them.
  - The servers plan the stack and apply it as an operation that the deployer follows.
  - A binding ties a stack in a repository to a namespace and a region. A binding that applies, or that a push or the poll runs, needs a signed commit or tag, unless the servers evaluate stacks in a process of their own (the run asks them). A binding that only plans, and that you run by hand, needs no signature.
  - The daemon can also compare the nodes with the plan at an interval and report the differences.
- The check of SSH host keys has three modes: trust on first use (`tofu`), `strict` or `off`.

## Build

The build needs Go 1.27.5 or newer.

```sh
go build -o bin/norca-deployer ./cmd/norca-deployer
```

The deployer runs on Linux, macOS and Windows (amd64 and arm64) and needs no cgo. To build it for another system, turn cgo off:

```sh
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o bin/norca-deployer-linux-amd64 ./cmd/norca-deployer
```

With `connection.mode: local`, the deployer installs on the machine on which it runs. This needs a Linux machine with systemd or OpenRC.

## Quick start

```sh
# 1. Create a sample plan (or start from one of the examples)
norca-deployer init -c cluster-deploy.yaml

# 2. Optional: create a master key to encrypt secrets and the ACL token
norca-deployer secret create-key
norca-deployer secret encrypt 'my-ssh-password'   # prints "!enc:v1:aes-gcm:...": paste it with the quotes

# 3. Check the plan and see what will happen
norca-deployer validate -c cluster-deploy.yaml
norca-deployer plan -c cluster-deploy.yaml     # connects to the nodes and changes nothing

# 4. Install or update the cluster (safe to run again)
norca-deployer apply -c cluster-deploy.yaml

# 5. See how the cluster is
norca-deployer status -c cluster-deploy.yaml
```

## Commands

| Command | Description |
| --- | --- |
| `init [--force]` | Write a sample plan. `--force` overwrites an existing file |
| `validate [-o json]` | Check the syntax and the logical constraints of the plan |
| `plan [--offline] [--limit <nodes>] [-o json]` | Compare the nodes and the cluster with the plan and show what `apply` will change, without changing anything ([See the changes first](doc/how-apply-works.md#see-the-changes-first-with-plan)). With `--offline` it connects to nothing and shows the content of the plan and the list of installed nodes |
| `status [--limit <nodes>] [-o json]` | Show the state of the nodes, the cluster, the certificates and the last backup ([Status of a cluster](doc/status.md)) |
| `apply [--limit <nodes>] [--force-restart]` | Set up the nodes and roll the changes out. `--limit` changes only some nodes and nothing in the cluster ([Change only some nodes](doc/how-apply-works.md#change-only-some-nodes)). `--force-restart` restarts every agent (rolling), even if nothing changed. `--start-stopped-cluster` starts a cluster [whose servers all stopped](doc/how-apply-works.md#a-cluster-whose-servers-all-stopped). `--ca-rotation-confirm` and `--replace-machines` are for a [rotation of the cluster CA](doc/ca-rotation.md#the-flags) |
| `secret create-key` | Create a 256-bit master key (`.norca-deployer.key`). The command never overwrites an existing key |
| `secret encrypt {<text> \| --file <path>}` | Encrypt a value for the plan (`!enc:v1:aes-gcm:...`), or the whole content of a file. The output for a file goes into a file that the plan names |
| `secret show-token` | Print the ACL management token of the cluster. If the file of the token is encrypted, the command needs the master key |
| `pki issue-intermediate --name <name>` | Issue an intermediate CA that the cluster CA signs, for a system with a PKI of its own |
| `pki issue-node-ca [--region <region>]` | Issue the name-constrained intermediate CA of a region, with which an operator signs the certificates of nodes that join by themselves |
| `pki rotate-ca [--show] [--cancel]` | Prepare a rotation of the cluster CA, show it or give it up. Each `apply` then does one step ([Rotation of the cluster CA](doc/ca-rotation.md)) |
| `pki rotate-link-root [--immediately]` | Prepare the next link root of region links now. With `--immediately`, replace a compromised one at once |
| `node-scaling install-script [--arch <arch>]` | Print the POSIX sh script that installs the norca binary, the CNI plugins, `norca-join` and the agent unit on a machine of the node scaling operator. Use it for the image of the machine, or run it at the first boot |
| `gitops run\|daemon\|status\|...` | Apply Rigger stacks from Git repositories ([GitOps](doc/gitops.md)) |
| `workbook init\|validate\|plan\|apply\|import\|watch\|...` | Apply the objects of a running platform from a workbook (a directory of files) as Rigger stacks ([Platform workbook](doc/workbook.md)) |
| `version` | Print the version |

With `-o json`, a command prints a JSON document on stdout for scripts. Errors go to stderr as `[ERROR] ...`. With `-o json`, the document on stdout has the error too. The exit codes are:

- `0`: success.
- `1`: a failure while the command ran.
- `2`: a wrong command line (an unknown command or flag, a missing argument), changes that a command with `--detailed-exitcode` found, files that `workbook fmt --check` wants to format, or a warning or an error that `status` found.
- `3`: nothing was applied, or an `apply` will stop:
  - `plan --detailed-exitcode` found that an `apply` will stop.
  - A check blocked a run of a workbook.
  - `gitops run` did not run a binding, for example because it is paused, outside its change window or at a rejected version ([gitops run](doc/gitops.md#gitops-run)).
- `4`: a run of a workbook failed, and the rollback after it failed too. Look at the cluster before you go on.
- `130`: the command was interrupted (Ctrl-C) and stopped between two steps.

The global flags are `-c, --config`, `--secret-key` and `--secret-key-file`. `-c, --config` names the file of the plan (`.yaml`/`.yml` or `.hcl`), and its default is `cluster-deploy.yaml`. You can also give the master key in `NORCA_DEPLOYER_SECRET_KEY`.

## Examples

Complete plans with a comment on every key are in [examples/](examples):

| File | Content |
| --- | --- |
| [single-node.yaml](examples/nodes/single-node.yaml) / [single-node.hcl](examples/nodes/single-node.hcl) | One machine that runs server and client: TLS, gossip encryption, ACLs, host packages, a script |
| [multi-datacenter.yaml](examples/nodes/multi-datacenter.yaml) / [multi-datacenter.hcl](examples/nodes/multi-datacenter.hcl) | One region over three datacenters: a server per datacenter, the event stream on the system bus with 3 replicas, NATS for the applications with one server per datacenter |
| [add-node.yaml](examples/nodes/add-node.yaml) | A client that is added to a running cluster. Only the new node is installed |
| [decommission-node.yaml](examples/nodes/decommission-node.yaml) | How clients and servers are removed: drain, Raft removal, uninstall |
| [local-dev.yaml](examples/nodes/local-dev.yaml) | A development node on the machine that runs the deployer (`connection.mode: local`, run with `sudo`): loopback only, no TLS or ACLs, docker/exec/raw_exec, optionally a local Norca build |
| [cluster.yaml](examples/nodes/cluster.yaml) / [cluster.hcl](examples/nodes/cluster.hcl) | 3 servers, 2 Linux clients with Docker from the Docker APT repository, and 1 Windows client. The plan has custom paths, firewall and sysctl tuning, PKI and SPIFFE, backups, scripts, host volumes and a namespace. Redis and NATS for the applications are a Rigger stack of modules of the global registry, with generated secrets and an ACL policy for event readers. A comment shows Norca from a .deb |

You can write a plan in YAML or HCL. Both formats use the same keys, and the YAML and HCL versions of an example load to the same plan. Paths in a plan (key files, `.deb` files, scripts) are relative to the file of the plan.

## Local state

`apply` keeps its state next to the plan. Keep these files private and do not commit them:

| Path | Content |
| --- | --- |
| `certs/` | The cluster CA, the client pool and operator certificates, and the files of a rotation of the CA |
| `.norca-deployer/gossip.key` | The gossip encryption key |
| `.norca-deployer/management-token-<region>` | The ACL management token of the region, encrypted if a master key exists |
| `.norca-deployer/nodes-<region>.json` | The installed nodes (role, node definition, release, state), and the removed nodes |
| `.norca-deployer/generated/`, `nkeys/` | Generated passwords and NATS NKeys |
| `.norca-deployer/known_hosts` | Trusted SSH host keys |
| `.norca-deployer/cache/` | Downloaded Norca and CNI artifacts |
| `.norca-deployer.key` | The master encryption key, which `secret create-key` creates in the current directory |

On the nodes, the deployer keeps its markers under `/var/lib/norca-deployer/`, and on Windows nodes under `C:\ProgramData\norca-deployer\`.

## The plan as a library

The model of a plan is the public package [`pkg/plan`](pkg/plan). It has the types of the plan, the defaults and the validation, and it loads a plan from a file or from memory (YAML, HCL, JSON). Other programs, such as an operator, a user interface or another tool, embed the package to read, check and write plans without the deployer. The package makes no connection and has no state.

```go
import "github.com/bacanoo-io/norca-deployer/pkg/plan"

p, err := plan.Parse(data, plan.FormatYAML, "")
```

The rest of the deployer stays internal: the installation over SSH, the state and the commands.

## Testing

```sh
go test ./...
```

The end-to-end test runs against a real Debian node over SSH. The node needs `openssh-server`, `sudo` and, for the APT part, internet access:

```sh
NORCA_E2E_SSH=127.0.0.1:2222 NORCA_E2E_USER=deploy NORCA_E2E_PASSWORD=... \
  go test -tags e2e ./internal/e2e/
```

## Documentation

The changes of each release are in [CHANGELOG.md](CHANGELOG.md). The user documentation is in [doc/](doc/README.md):

- [Getting started](doc/getting-started.md)
- [Supported systems](doc/supported-platforms.md)
- [How apply works](doc/how-apply-works.md)
- [Status of a cluster](doc/status.md)
- [Configuration reference](doc/configuration.md)
- [Security](doc/security.md)
- [Rotation of the cluster CA](doc/ca-rotation.md)
- [Host packages and scripts](doc/host-packages-and-scripts.md)
- [libvirt on the hosts](doc/libvirt.md)
- [Networking and tuning](doc/networking-and-tuning.md)
- [Inventory directory](doc/inventory.md)
- [Node labels, pools and resources](doc/node-labels-and-pools.md)
- [Server roles](doc/server-roles.md)
- [Adding and removing nodes](doc/adding-and-removing-nodes.md)
- [Machines of the node scaling operator](doc/node-scaling-machines.md)
- [Bootstrap secrets and ACL policies](doc/secrets-and-policies.md)
- [Rigger stacks](doc/rigger.md)
- [GitOps](doc/gitops.md) and [the GitOps operator](doc/gitops-operator.md)
- [Platform workbook](doc/workbook.md), [the watcher](doc/workbook-watch.md) and [the runbook](doc/workbook-runbook.md)
- [Several datacenters with NATS](doc/multi-datacenter.md)
- [Multi-region](doc/multi-region.md)
- [Windows nodes](doc/windows.md)

## License

norca-deployer is licensed under the [Apache License 2.0](LICENSE). See also [NOTICE](NOTICE). Its binaries contain third-party Go modules under their own licenses, which are listed in [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md). `make notices` generates this file.
