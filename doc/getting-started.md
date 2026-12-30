# Getting Started

This page shows what you need for a first Norca cluster, which operating systems the deployer supports, and how you deploy and update the cluster.

## Requirements

The machine of the operator needs the `norca-deployer` binary and SSH access to every node. To build the binary, you need Go 1.27.5 or newer.

Each Linux node needs:

- One of the supported operating systems below, with systemd, or with OpenRC on Alpine.
- `sha256sum` and `tar`.
- SSH access as `root`, or as a user with `sudo` or `doas` (`connection.become: true`).

The commands of the deployer run in `sh`. A node needs `bash` only for the scripts of the plan with `interpreter: bash`, which is the default on Linux.

Each Windows node needs OpenSSH Server and an administrator account.

The network between the nodes must allow:

- TCP 4646-4647 and TCP/UDP 4648 to the servers.
- TCP/UDP 20000-32000 to the clients, for the allocation ports.

The deployer can open these ports (see [Networking and tuning](networking-and-tuning.md)).

## Supported operating systems

Before it changes anything, `apply` finds out what every node is. It reads `/etc/os-release`, the package manager and the init system, and prints what it found, for example `Host: debian 12 (debian family), amd64, systemd, apt`. If the deployer cannot work with a node, that node fails before anything is changed on it.

| Family | Systems | Package manager | Status |
| --- | --- | --- | --- |
| Debian | Debian 11+, Ubuntu 20.04+ (and systems with `ID_LIKE=debian`) | `apt` (`host_packages.apt`) | supported |
| RHEL | RHEL 9+, Rocky Linux 9+, AlmaLinux 9+, including RHEL 10. Fedora is detected as this family, but it is not tested | `dnf` (`host_packages.dnf`) | supported. For SELinux in enforcing mode, see below |
| Alpine | Alpine 3.22+ (the branches that Alpine supports) with OpenRC | `apk` (`host_packages.apk`) | supported, see below |
| Windows | Windows Server with OpenSSH and Windows PowerShell 5.1 | none | supported, but without `host_packages`. Scripts run in PowerShell, see [Windows nodes](windows.md#scripts) |

If the detection is wrong, set the right values in [`host_facts`](configuration.md#host_facts) of the node. [Supported systems](supported-platforms.md) is a summary of the systems and package managers on one page.

`apply_firewall_rules` uses the first of these firewalls that it finds on a node: an active ufw, a running firewalld (the default on RHEL), nftables (with a table of the deployer), iptables. See [Networking and tuning](networking-and-tuning.md#firewall).

### Systems that are too old

The deployer refuses older systems before it changes anything, and it gives the reason:

- RHEL 8 and its rebuilds: the Linux release needs glibc 2.31, but RHEL 8 has glibc 2.28.
- Debian 10 and Ubuntu 18.04: the Linux release needs glibc 2.31, but Debian 10 has glibc 2.28 and Ubuntu 18.04 has glibc 2.27. The deployer also writes deb822 sources with `Signed-By`.
- Alpine before 3.22: Alpine does not support these versions anymore.

The [install script of scaled machines](node-scaling-machines.md#what-the-script-does) refuses them with the same reasons.

### Alpine

The Linux release of Norca is built against glibc and does not run on Alpine. So an Alpine node gets the musl build of the release, which is the archive `norca_<version>_linux_<arch>_musl.tar.gz`. With `release.source: local-path`, use `{musl}` in `local_binary_path`. The deployer checks every Linux binary against the C library of its node, and it refuses a binary that is built for the other one.

The agent runs as an OpenRC service (`/etc/init.d/norca`), and `supervise-daemon` supervises it. The deployer applies the tuning with `sysctl -p`. If the `modules` and `sysctl` services of OpenRC are in no runlevel, the deployer puts them into the boot runlevel.

A script of the plan can start a service of the packages, such as Docker. To make this possible, the deployer prepares OpenRC right after the host packages and before the `post_packages` scripts. It reads the dependencies of the OpenRC services again. Then it mounts the cgroups: the `cgroups` service goes into the `sysinit` runlevel and is started. See [Host packages and scripts](host-packages-and-scripts.md).

An Alpine node often has:

- `doas` instead of `sudo`.
- busybox instead of the GNU tools.
- No `bash`. Write the scripts of the plan for `sh`, or install `bash` with `host_packages.apk`.

On Alpine, `consul.dns_forwarding` uses dnsmasq, which the plan installs and sets up (see [Alpine: dnsmasq](networking-and-tuning.md#alpine-dnsmasq)). Its `method: systemd-resolved` and `docker: true` are errors for an Alpine node.

The task drivers of the agent work with cgroup v1 and v2. OpenRC mounts cgroup v2 by default.

### SELinux on RHEL

If SELinux is enforcing or permissive, the deployer restores the SELinux labels of what it writes (`restorecon`).

Norca under SELinux enforcing is not verified yet. `apply` prints one warning for each node under enforcing and goes on. If SELinux denies something to the agent or its drivers, set SELinux to permissive.

## Build

```sh
git clone https://github.com/bacanoo-io/norca-deployer
cd norca-deployer
go build -o bin/norca-deployer ./cmd/norca-deployer
```

## First deployment

<!-- steps -->

1. **Write a plan.** Start from [examples/single-node.yaml](../examples/nodes/single-node.yaml) or [examples/cluster.yaml](../examples/nodes/cluster.yaml), or let the deployer write a sample:

   ```sh
   norca-deployer init -c cluster-deploy.yaml
   ```

2. **Protect secrets (optional but recommended).** A master key encrypts the passwords in the plan and the ACL token on disk:

   ```sh
   norca-deployer secret create-key                 # writes .norca-deployer.key (keep it safe)
   norca-deployer secret encrypt 'ssh-password'     # paste the "!enc:v1:..." output into the plan, quotes included
   ```

3. **Check the plan.**

   ```sh
   norca-deployer validate -c cluster-deploy.yaml
   norca-deployer plan -c cluster-deploy.yaml       # connects to the nodes and shows what apply will change
   ```

   `validate` does not connect to the nodes. Some checks depend on the nodes, for example which block of `host_packages` each node takes. For these, `validate` prints a `[WARN]` line, and `apply` checks them against each node before it changes anything (see [Host packages and scripts](host-packages-and-scripts.md#which-block-a-node-takes)).

   `plan` connects to the nodes as `apply` does, but it changes nothing. For a new cluster it lists everything as new. If the nodes do not exist yet, `plan --offline` shows the content of the plan alone. [See the changes first with plan](how-apply-works.md#see-the-changes-first-with-plan) explains the output.

4. **Deploy.**

   ```sh
   norca-deployer apply -c cluster-deploy.yaml
   ```

   The output shows five stages: preparation, servers, server restarts, clients, and post-cluster tasks. See [How apply works](how-apply-works.md).

5. **Use the cluster.** With ACLs enabled, the management token is in `.norca-deployer/management-token-<region>`. The file name has the region of the plan, or `global` if the plan names none. If a master key exists, the token is encrypted. `secret show-token` prints it in both cases. The CA is `certs/norca-ca.pem`.

   ```sh
   export NORCA_ADDR=https://<server>:4646
   export NORCA_CACERT=certs/norca-ca.pem
   export NORCA_TOKEN=$(norca-deployer secret show-token -c cluster-deploy.yaml)
   norca node status
   ```

   On the machine of the operator, `norca-deployer status -c cluster-deploy.yaml` shows the nodes, the servers, the clients and the certificates at a glance (see [Status of a cluster](status.md)).

<!-- /steps -->

## A local development node

[examples/local-dev.yaml](../examples/nodes/local-dev.yaml) installs Norca as server and client on the machine on which you run the deployer, without SSH (`connection.mode: local`). Norca listens on 127.0.0.1 only, without TLS and ACLs. Run the deployer as root on a Linux machine with systemd or OpenRC:

```sh
sudo norca-deployer apply -c examples/nodes/local-dev.yaml
export NORCA_ADDR=http://127.0.0.1:4646
norca node status
```

To test your own Norca build, set `release.source` to `local-path` and point `local_binary_path` at the binary. Each `apply` then restarts the agent only when the binary changed.

## Updating

To update a cluster, change the plan, look at the changes with `plan`, and run `apply` again. To upgrade Norca, change `release.version`.

`apply` restarts only the nodes on which something changed that the agent reads at its start: the binary, a certificate, `norca.hcl` or the service unit, and on servers also the files of the admission webhooks, the key that signs the backups and the logins of the backup stores. It also does a restart that an earlier `apply` left open, and it starts an agent that does not run. Servers restart one at a time with health checks, and clients restart in batches.

```sh
norca-deployer plan  -c cluster-deploy.yaml                   # show the changes
norca-deployer apply -c cluster-deploy.yaml                   # roll out changes
norca-deployer apply -c cluster-deploy.yaml --force-restart   # restart every agent (rolling)
norca-deployer apply -c cluster-deploy.yaml --limit norca-worker-02   # change only this node, and nothing in the cluster
norca-deployer apply -c cluster-deploy.yaml --adopt           # the Rigger stack and the workbook take over, once
```

## Keep the local state

Keep the directory of the plan with `certs/`, `.norca-deployer/` and the master key. If you lose the CA, you must issue every certificate again. If only the key of the CA is lost, you can still replace the CA while the cluster runs (see [A lost key](ca-rotation.md#a-lost-key)). If you lose the management token, `apply` cannot bootstrap the ACLs a second time, and it skips the steps that need the token, for example the ACL policies and the Rigger stack. Do not commit these files (see the `.gitignore` of the repository).

If the directory is lost and you have no backup, `norca-deployer import` writes a new one from the running cluster, without what is on no node. It does the same for a cluster that somebody set up without the deployer (see [Taking over a running cluster](import.md)).
