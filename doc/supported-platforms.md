# Supported Systems and Package Managers

This page lists the operating systems, init systems, architectures and package managers on which the deployer installs Norca. Details are in [Getting started](getting-started.md#supported-operating-systems), [Host packages and scripts](host-packages-and-scripts.md) and [Windows nodes](windows.md).

## Operating systems

| Family | Systems | Init system | Package manager | Norca binary |
| --- | --- | --- | --- | --- |
| Debian | Debian 11+, Ubuntu 20.04+, systems with `ID_LIKE=debian` | systemd | `apt` | glibc release |
| RHEL | RHEL 9+, Rocky Linux 9+, AlmaLinux 9+ (RHEL 10 included) | systemd | `dnf` | glibc release |
| Alpine | Alpine 3.22+ | OpenRC | `apk` | musl release (`_musl` archive) |
| Windows | Windows Server with OpenSSH and Windows PowerShell 5.1 | Windows service | none | Windows release |

Before it changes anything, `apply` reads `/etc/os-release`, the package manager and the init system of every node. It prints what it found, for example `Host: debian 12 (debian family), amd64, systemd, apt`. If the detection is wrong, set [`host_facts`](configuration.md#host_facts) of the node.

Fedora and CentOS Stream count as the RHEL family. The deployer detects them, but they are not tested.

### Systems that the deployer refuses

The deployer refuses these systems before it changes anything:

- A system of a family that is not in the table.
- A system without a package manager that the deployer knows. If the system has no package manager, set `host_facts.package_manager: none`.
- A system whose init system is neither systemd nor OpenRC.
- A version that is older than the minimum in the table:
  - Debian 10 and Ubuntu 18.04, because their glibc is too old and they have no deb822 `Signed-By`.
  - RHEL 8 and its rebuilds, because they have glibc 2.28 and Norca needs 2.31.
  - Alpine before 3.22, because Alpine does not support these versions anymore.

The [install script of scaled machines](node-scaling-machines.md#what-the-script-does) refuses the same families and versions. It does not check the init system, because it can also run while an image is built.

### Architectures

The Norca releases for Linux are for `amd64` and `arm64`, each with glibc and with musl. The release for Windows is for `amd64`. The deployer also detects `arm` and `386`, but they need a binary of your own (`release.source: local-path`).

### libvirt on the VM hosts

The [`libvirt` block](libvirt.md) supports Debian 12+, Ubuntu 22.04+, RHEL 9+ and its rebuilds, and Alpine 3.22+ on amd64. The deployer refuses Debian 11 and Ubuntu 20.04 for this block before it changes anything. It accepts arm64, Fedora and CentOS Stream with a warning. If the [`vm` block](libvirt.md#the-vm-driver) selects an arm64 node, the deployer refuses it, because the VM driver of Norca takes VMs only on amd64. Windows is not supported.

### Root rights and the shell

On a Linux node, the deployer needs SSH as `root`, or as a user with `sudo` or `doas` (`connection.become: true`). On a Windows node it needs an administrator account, and it refuses `become` there.

The commands of the deployer run in `sh`, and busybox `sh` on Alpine is enough. A node needs `bash` only for the scripts of the plan with `interpreter: bash`, which is the default on Linux.

## Package managers

`host_packages` has one block per package manager. A node takes the block of its own package manager and ignores the others.

| Block | Systems | Versions | Repositories | Local files | Pin a version | Hold |
| --- | --- | --- | --- | --- | --- | --- |
| `host_packages.apt` | Debian, Ubuntu | apt of Debian 11+ / Ubuntu 20.04+ | deb822 sources with `Signed-By` (the key is inline or a file) | `.deb` | yes | `apt-mark hold` |
| `host_packages.dnf` | RHEL, Rocky Linux, AlmaLinux | dnf 4 and dnf5 | `.repo` files, `gpgcheck=1` (ASCII-armored key) | `.rpm` | yes | versionlock (the plugin on dnf 4, built into dnf5) |
| `host_packages.apk` | Alpine | apk 2.14 and apk 3 | Lines in `/etc/apk/repositories.d/norca.list`, and `/etc/apk/repositories` stays yours. A key of Alpine or a key of the plan signs the repository | `.apk` | yes | `name=version` in `/etc/apk/world` |
| none | Windows | | | | | |

Unsigned repositories are not supported. The node never downloads a key itself. The key comes from the plan or, on Alpine, is one of the keys that Alpine has.

On dnf and apk, a package without a version stays at the version that was installed first. The deployer names it to `dnf install` only when it is missing, and `apk add` does not upgrade an installed package. To change the version with the plan, pin a `version`.

If the packages for the roles of a node are only in the block of another package manager, `validate` warns about this and `apply` refuses it. An example is a plan with only an `apt` block and an Alpine node.

Windows nodes have no `host_packages`. Use [scripts](windows.md#scripts) in PowerShell.

## What follows from the system

| | Debian / RHEL | Alpine | Windows |
| --- | --- | --- | --- |
| Agent service | systemd unit | OpenRC script under `supervise-daemon` | Windows service `norca` |
| Firewall (`apply_firewall_rules`) | an active ufw, a running firewalld, else nftables, else iptables | the same order | not configured, so open the ports yourself |
| `consul.dns_forwarding` | systemd-resolved or dnsmasq | dnsmasq only ([setup](networking-and-tuning.md#alpine-dnsmasq)) | skipped with a warning |
| SELinux | the deployer restores the labels on RHEL. Enforcing is not verified | | |
