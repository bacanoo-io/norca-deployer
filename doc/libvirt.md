# libvirt on the hosts

<!-- description: The libvirt block prepares the VM hosts of a cluster: the libvirt daemon with QEMU and KVM, RBD support, the headers, and live migration over TLS with a libvirt CA for each region, certificates, firewall rules and a restart that waits for a running migration. The vm block turns the VM driver of Norca on there, with its pools for disks. The page describes the keys, the migration address, the pools, what validate and apply do, the removal and the limits. -->

The `libvirt` block of the plan prepares the nodes that run virtual machines (VMs). This page calls these nodes VM hosts. The block installs the libvirt daemon with QEMU and KVM. Norca speaks to the socket of this daemon and loads no library of libvirt. The RBD drivers and the development headers are optional.

With `migration`, the block sets up live migration between the VM hosts over TLS:

- A CA of its own for the region.
- A certificate for each VM host.
- The TLS listener.
- The keys of the QEMU configuration that turn on the encryption of the data stream.
- The firewall rules between the VM hosts.

On Alpine, the block also gives QEMU [a user](#the-user-of-qemu), because QEMU runs as root there without it.

The block does not do this:

- It does not configure the VM driver in `norca.hcl`. [The `vm` block](#the-vm-driver) does that.
- It does not install, configure or link anything of Ceph, except the client drivers of libvirt and QEMU that `rbd` names. There is no `ceph-common`, no `/etc/ceph` and no Ceph key, because the driver creates the libvirt secret of a Ceph client itself.
- It does not define storage pools, networks or VMs (libvirt calls a VM a domain), and it does not change the `default` network of libvirt.
- It never restarts the Norca agent. The driver notices libvirt on a running agent by its fingerprint.

## The block

The `libvirt` block is a top-level block beside `host_packages`, `consul` and `tuning`. Its presence turns it on, and there is no `enabled` key at the top. An empty key (`libvirt:` with nothing, or with all of its keys commented out) is an error. If you want libvirt with its defaults, write `libvirt: {}`.

```yaml
libvirt:
  roles: [client]                 # master | client; default [client]
  hosts: [vm-01, vm-02, vm-03]    # host or hostname; empty = all nodes of the roles
  node_pools: []                  # and the nodes of these node pools
  daemon: true                    # libvirt daemon, QEMU/KVM (default true)
  rbd: true                       # libvirt RBD storage backend + QEMU RBD block driver
  development: false              # libvirt headers (libvirt-dev / libvirt-devel)
  enable_crb: false               # RHEL family: enable the CRB repository for development
  disable_guests_service: true    # libvirt-guests off (default true)
  migration:
    enabled: true                 # TLS listener, certificates, firewall (needs daemon)
    interface: ""                 # interface of the migration traffic; default: the cluster address
    port_min: 49152               # QEMU's incoming migration ports
    port_max: 49215
    cidrs: []                     # sources of 16514 and the ports; default: the other VM hosts
    ca_cert_path: ""              # your own libvirt CA (both or neither)
    ca_key_path: ""
```

| Key | Default | Description |
| --- | --- | --- |
| `roles` | `[client]` | The roles of the nodes that the block selects: `master` or `client`. `client` also selects a server that runs a client too (it has `client_settings`) |
| `hosts` | all nodes of the roles | Entries of the inventory, by `host` or `hostname`. Every entry must exist |
| `node_pools` | | Node pools. The block selects the nodes of the roles that are in `hosts` or in one of these pools. See [Select nodes by their pool](node-labels-and-pools.md#select-nodes-by-their-pool) |
| `daemon` | `true` | The libvirt daemon, QEMU and the UEFI firmware (amd64). `false` with `development: true` makes a build machine |
| `rbd` | `false` | The RBD storage backend of libvirt and the RBD block driver of QEMU. Needs `daemon` |
| `development` | `false` | The libvirt headers |
| `enable_crb` | `false` | On the RHEL family, enable the CRB repository before the install, because `libvirt-devel` comes from there. Needs `development` |
| `disable_guests_service` | `true` | Disable the `libvirt-guests` service. This service suspends or shuts down the running VMs when the VM host shuts down, and resumes them at boot. Norca rescheduled the allocations elsewhere by then, so the same VM would run twice. The deployer does not stop a service that runs, because the stop itself suspends or shuts down the VMs. On Alpine, no package adds the service to a runlevel. If somebody did, the deployer takes it out |
| `migration.enabled` | `false` | Live migration: the TLS listener, the certificates, the keys of the QEMU configuration and the firewall rules. Needs `daemon` |
| `migration.interface` | the cluster address | The interface whose first IPv4 address carries the migration traffic |
| `migration.port_min`, `migration.port_max` | `49152`, `49215` | The ports that QEMU takes for incoming migrations (1024-65535) |
| `migration.cidrs` | the other VM hosts | The sources of port 16514 and of the migration ports, as CIDRs or addresses |
| `migration.ca_cert_path`, `migration.ca_key_path` | the deployer's CA of the region | Your own libvirt CA. Set both or neither, see [the libvirt CA](#the-libvirt-ca) |

- Norca needs no library of libvirt, so a node that the block does not select runs the same Norca binary without libvirt. On the selected nodes, the library is there because the packages of the daemon and of the headers need it.
- A plan has one block. If the migration traffic of a node goes elsewhere, set it on the node (see below).
- The block is only for nodes of the inventory. The machines of the [node scaling operator](node-scaling-machines.md) get nothing from it.
- An unknown key is an error of the plan, with its line.

This is a complete example with three VM hosts, migration on the storage network `ens5`, RBD disks, and default deny on:

```yaml
tuning:
  apply_firewall_rules: true
  firewall:
    default_deny: true
    cluster_cidrs: [10.20.0.0/16]

libvirt:
  hosts: [vm-01, vm-02, vm-03]
  rbd: true
  migration:
    enabled: true
    interface: ens5               # the 25G storage network
```

### The libvirt block on a node

Set the `libvirt` keys of a node only where the node differs from the block:

```yaml
inventory:
  clients:
    - host: 10.20.0.13
      hostname: vm-03
      libvirt:
        migration_interface: ens6       # this host's storage NIC has another name
    - host: 10.20.0.14
      hostname: vm-04
      libvirt:
        migration_address: 10.30.0.14   # a fixed address instead of an interface
```

| Key | Description |
| --- | --- |
| `migration_interface` | The interface whose first IPv4 address is the migration address of the node |
| `migration_address` | An IP address of the node |

Set at most one of the two. If the top-level `libvirt` block does not select a node, a `libvirt` block on this node is an error.

### Interaction with `host_packages`

The libvirt packages join the install transaction of `host_packages` for the package manager of the node. If `host_packages.<manager>.install` names a package of the table below, its entry wins (`version`, `hold`, `repository`, `file`). The block adds only the names that `host_packages` does not have.

If you want libvirt from another repository (for a newer QEMU), write the repository and the packages in `host_packages`, and keep the block for the rest.

## Systems and packages

The block supports these systems on amd64: Debian 12 and newer, Ubuntu 22.04 and newer, RHEL 9 and newer and its rebuilds (Rocky Linux, AlmaLinux), and Alpine 3.22 and newer.

The deployer refuses these nodes before anything changes:

- A system with an older version than the ones above, for example Debian 11 and Ubuntu 20.04 (`Debian 11 is not supported for libvirt: it needs Debian 12 or newer`, `Ubuntu 20.04 is not supported for libvirt: it needs Ubuntu 22.04 or newer`).
- A family or init system other than Debian or RHEL with systemd and Alpine with OpenRC (`libvirt: <family>/<init> is not supported`).
- An architecture other than amd64 and arm64.
- An arm64 node that the [`vm` block](#the-vm-driver) selects, because the VM driver of Norca takes VMs only on amd64 (`vm: the VM driver of Norca takes VMs only on amd64, and this node is arm64. Name only amd64 nodes in vm.hosts, or set arch: arm64 on this node, so that vm.node_pools leaves it out`).
- A node without a package manager.

It accepts these with a warning:

- arm64 without the `vm` block (`libvirt on arm64 is not tested`).
- Fedora and CentOS Stream (`libvirt: Fedora/CentOS Stream are not tested`). Fedora has no CRB, so `enable_crb` does nothing there.

Windows is not supported. If `libvirt.hosts` names a Windows node, that is an error of `validate` (`libvirt.hosts: <host> is a Windows node`). `roles` and `node_pools` never select a Windows node.

### The packages of the block

The deployer knows the packages from an internal table, so you do not list them in `host_packages`. It installs every package without recommended packages, so the table names what is needed.

| Option | Debian, Ubuntu (apt) | RHEL, Rocky, Alma (dnf) | Alpine (apk) |
| --- | --- | --- | --- |
| always (the library, which the daemon and the headers need) | `libvirt0` | `libvirt-libs` | `libvirt-libs` |
| `daemon` | `libvirt-daemon-system`, `qemu-system-x86`, `qemu-utils`, `ovmf`. On Debian 13 and Ubuntu 26.04 also `libvirt-daemon-lock` (virtlockd, which is otherwise only a Recommends). On a derivative of them and on Debian testing and sid, this package too if the repositories have it | `libvirt-daemon-driver-qemu`, `-driver-storage-core`, `-driver-secret`, `-driver-network`, `-driver-nodedev`, `libvirt-daemon-proxy`, `-log`, `-lock`, `-common`, `libvirt-client`, `qemu-kvm-core`, `qemu-img`, `edk2-ovmf` | `libvirt`, `libvirt-daemon`, `libvirt-daemon-openrc`, `libvirt-qemu`, `libvirt-client`, `qemu-system-x86_64`, `qemu-img`, `ovmf` |
| `rbd` | `libvirt-daemon-driver-storage-rbd`, `qemu-block-extra` | `libvirt-daemon-driver-storage-rbd`, `qemu-kvm-block-rbd` | `qemu-block-rbd` (the RBD backend of libvirt is in `libvirt`) |
| `development` | `libvirt-dev` | `libvirt-devel` (CRB) | `libvirt-dev` |

On arm64, the QEMU package is `qemu-system-arm` (Debian, Ubuntu) or `qemu-system-aarch64` (Alpine), and there is no UEFI firmware package. The deployer never installs a Ceph development package.

### The daemons and their sockets

This table shows what the packages bring and what the deployer starts:

| | Debian, Ubuntu | RHEL family | Alpine |
| --- | --- | --- | --- |
| Daemon | `libvirtd`, socket activated | `virtqemud` and the daemons of the drivers, socket activated | `libvirtd` and `virtlogd` under OpenRC |
| Enabled and started by the deployer | `libvirtd.socket`, `libvirtd-ro.socket`, `virtlogd.socket`, `virtlockd.socket`. `libvirtd.service` is enabled | The sockets of `virtqemud`, `virtstoraged`, `virtsecretd`, `virtnetworkd`, `virtnodedevd`, `virtproxyd`, `virtlogd`, `virtlockd`. `virtqemud.service` is enabled | `libvirtd` and `virtlogd` in the default runlevel and started |
| TLS listener | `libvirtd-tls.socket` | `virtproxyd-tls.socket` | the token `--listen` in `LIBVIRTD_OPTS` of `/etc/conf.d/libvirtd` |
| Configuration of the daemon | `/etc/libvirt/libvirtd.conf` | `/etc/libvirt/virtproxyd.conf` | `/etc/libvirt/libvirtd.conf` |

- The RHEL family keeps a monolithic `libvirtd`, because the deployer does not switch daemon modes. If `libvirtd.service` is enabled already, the deployer keeps it, uses `libvirtd-tls.socket` and `libvirtd.conf`, and says `libvirt: the monolithic libvirtd is enabled; kept`.
- A socket whose daemon already runs starts with the restart. systemd refuses to start a socket while its service runs, so the step only enables the socket, and the restart starts it (see [The restart waits for a migration](#the-restart-waits-for-a-migration) and the part after it). The deployer never stops `virtlogd` and `virtlockd`, and it only warns about their sockets.
- The deployer leaves the `default` network of libvirt (`virbr0`) alone. When the step sets the daemon up (the first apply), it reports this network from its definition in `/etc/libvirt/qemu/networks/default.xml`: `libvirt: the default network (virbr0) is defined and left alone`.
- The deployer never enables plain TCP (port 16509, `libvirtd-tcp.socket`).

### The user of QEMU

QEMU must not run as root, because a guest that breaks out of its VM has the rights of the QEMU process. On Debian, Ubuntu and the RHEL family, the packages of libvirt give QEMU a user of its own, and the deployer does not change it.

On Alpine, the packages make the user `qemu`, but QEMU runs as root until the configuration names that user. So the deployer sets two keys in `/etc/libvirt/qemu.conf` on every Alpine VM host with `daemon: true`, with and without `migration`:

| Key | Value |
| --- | --- |
| `user` | `"qemu"` |
| `group` | `"qemu"` |

> [!WARNING]
> On Alpine, libvirt has no security driver (sVirt or AppArmor) that separates the VMs. Only this user stands between a guest and its VM host, and all VMs of the host have the same user.

- libvirt reads the keys only when it starts. The deployer restarts `libvirtd` once for them, and [the restart waits for a migration](#the-restart-waits-for-a-migration) that runs.
- A VM that runs keeps its user until it is stopped and started again. A reboot from inside the guest is not enough, because the QEMU process goes on. While a VM runs as root, `apply` and `plan` warn: `libvirt: QEMU still runs as root for <VMs>: a VM keeps its user until it is stopped and started again`.
- When a VM starts, libvirt gives its disks to the user `qemu`. This user must also be able to pass every directory above a disk. A directory with the mode 0711 is enough.
- The package puts the user `qemu` into the group `kvm`, and QEMU gets `/dev/kvm` from this group. If the user is not in it, VMs that use KVM do not start, and `apply` and `plan` warn: `libvirt: the user qemu is not in the group kvm, ...`. Then run `addgroup qemu kvm` on the VM host and restart `libvirtd`. If the deployer warns about the mode or the group of `/dev/kvm` (see [below](#devkvm-and-nested-virtualization)), a VM with KVM does not start.
- If you gave QEMU another user or group, the deployer refuses the node before any change and does not overwrite the value (see [How the configuration files are edited](#how-the-configuration-files-are-edited)). This includes the value `"root"`, because the package has the two keys only as comments, so somebody wrote an active line on purpose. The error says what is wrong with the value: another account can lack the rights to `/dev/kvm` and to the keys of a live migration, and with `"root"` a guest that breaks out of its VM is root on this node. Take the active lines of `user` and `group` out of the file, and the deployer sets both to `"qemu"`.
- If the file already has the two values of the table, the deployer writes nothing, and the lines stay yours.
- libvirt does not start with a user or a group that the node does not have. So the deployer looks for both after the install of the packages. If one is missing, the node fails, and the configuration of libvirt stays as it is: `libvirt: the node does not have the user qemu, which the packages of QEMU make, ...`.

### Where a package comes from

On every package manager, the deployer installs the packages of the table only if they are missing, and it never upgrades them. So a VM host never gets an unplanned upgrade of libvirt or QEMU, and the versions of the migration peers do not drift. To pin or move a version, name the package in `host_packages`, because its entry wins.

A package of the table can be installed already, but only as a dependency of another package. The deployer then marks it as installed by hand: with `apt-mark manual`, with `dnf mark` (user-installed), or with an entry in `/etc/apk/world`. So a removal of that other package, or an autoremove, leaves it. The mark changes no version.

On Alpine, the deployer adds the entry only if `apk add -s` shows that nothing else would change (a dependency that comes from a tagged repository would be replaced). Otherwise, a warning names what would change, and the package stays as it is.

> [!NOTE]
> On apt, the install of a missing package can still upgrade an installed dependency of this package, because that is how apt resolves a dependency. This does not touch the packages of the table that are installed already.

The deployer checks that every package of the set of the node has a candidate. It does this before the install transaction, after it wrote the repositories and updated the index. If a package has no candidate, the node fails before anything is installed, and the error names the repository to enable:

| Repository | Where | How |
| --- | --- | --- |
| `universe` | Ubuntu (`libvirt-daemon-driver-storage-rbd`, `libvirt-dev`) | `package <name> has no candidate: enable the universe repository (add-apt-repository universe)` |
| `CRB` | RHEL family (`libvirt-devel`) | `package <name> has no candidate: enable the CRB repository (set libvirt.enable_crb or dnf config-manager --set-enabled crb)` |
| `community` | Alpine (every package) | `package <name> has no candidate: enable the community repository (uncomment the community line of /etc/apk/repositories)` |

The deployer enables CRB itself only with `enable_crb` (below), and it never enables `universe` or `community`. For a package that `host_packages` names (with its own repository or a file), the message is `package <name> has no candidate: check the repositories of the node and of host_packages`.

### CRB on the RHEL family

With `development` and `enable_crb: true`, the deployer enables CRB before the install:

- On Rocky Linux, AlmaLinux and CentOS Stream, it uses `dnf config-manager --set-enabled crb` (`dnf config-manager setopt crb.enabled=1` on dnf5). If `config-manager` is missing, it installs `dnf-plugins-core` first.
- On RHEL, it uses `subscription-manager repos --enable codeready-builder-for-rhel-<major>-<arch>-rpms`.

If CRB is enabled already, the deployer leaves it as it is. The deployer records that it enabled CRB, and it never disables a CRB that it did not enable. The removal leaves CRB enabled.

## `/dev/kvm` and nested virtualization

The deployer does not change `/dev/kvm`. After the libvirt step, it warns with one of these messages if something is wrong, and goes on:

- `libvirt: no /dev/kvm: VMs run with QEMU's emulation (TCG), much slower`. The node has neither `/dev/kvm` nor a CPU with `vmx` or `svm`. VMs that you start yourself run, with emulation.
- `libvirt: no /dev/kvm although the CPU has virtualization extensions: load the kvm module (kvm_intel or kvm_amd); until then VMs run with QEMU's emulation (TCG), much slower`.
- `libvirt: /dev/kvm is 0<mode> <group>, expected 0660 kvm`. The mode is not 0660 or 0666, or the group is not `kvm`. The deployer accepts both 0660 and 0666 with the group `kvm` (the RHEL family ships 0666).

**The VM driver of Norca takes no VMs on a node without `/dev/kvm`.** It does not use emulation. So on a node of the [`vm` block](#the-vm-driver), the first two messages end in another way:

- `libvirt: no /dev/kvm: the VM driver of Norca takes no VMs on this node. Turn on virtualization in the firmware of the host. If the host is a VM itself, turn on nested virtualization for it`.
- `libvirt: no /dev/kvm although the CPU has virtualization extensions: load the kvm module (kvm_intel or kvm_amd); until then the VM driver of Norca takes no VMs on this node`.

If a VM host is itself a virtual machine, the hypervisor must pass the virtualization extensions of the CPU through to it. Otherwise, the VM host has no `/dev/kvm`, and the warnings above say so. Enable the extensions on the outer hypervisor, for the VM that is the VM host. Nested VMs are slower than VMs on a physical machine.

## Live migration

**Norca does not move running VMs yet.** A drain ends the VMs of a node, and Norca starts new ones on other nodes. `libvirt.migration` prepares the VM hosts for live migration, for example with `virsh migrate`. If you have only VMs of Norca, you do not need it, and you can leave its ports closed.

### The two channels

A live migration uses two connections, both between the VM hosts:

| Channel | Between | Port | What it carries |
| --- | --- | --- | --- |
| Control | libvirtd of the source and libvirtd of the destination, peer to peer (`qemu+tls://<destination>/system`) | 16514 (TLS) | The protocol of libvirt: the negotiation, the definition of the VM and the control of the migration. With mutual TLS, each side checks the certificate of the other one against the libvirt CA |
| Data stream | the QEMU process of the source and the QEMU process of the destination | the range 49152-49215 (`migration.port_min` to `port_max`) | The memory and the device state of the VM. They are copied while the VM runs, and the pages that the VM changed are copied again |

The firewall rules open both, from the other VM hosts only. The shared disks (RBD) are not copied.

### The qemu.conf keys

For live migration, the deployer sets these keys of `/etc/libvirt/qemu.conf`. On Alpine, it also sets [the user of QEMU](#the-user-of-qemu) there.

| Key | Value | Meaning |
| --- | --- | --- |
| `migration_address` | the migration address of the node | The address on which the destination QEMU listens for an incoming migration (default `0.0.0.0`) |
| `migration_host` | the migration address of the node | The address that the source gets: the host name or address under which the source reaches this destination (default: the host name of the destination) |
| `migration_port_min`, `migration_port_max` | `port_min`, `port_max` | The port range that QEMU takes for incoming migrations |
| `migrate_tls_force` | `1` | QEMU refuses a migration without TLS |
| `migrate_tls_x509_verify` | `1` | QEMU checks the certificate of the peer |
| `migrate_tls_x509_cert_dir` | `"/etc/pki/qemu"` | The directory with the CA, the certificate and the key of QEMU. With these three keys, the data stream is encrypted too, and not only the control channel |

The deployer uses `/etc/pki/qemu` because the AppArmor profile of libvirt on Debian lets QEMU read it.

In the configuration of the server (`libvirtd.conf` or `virtproxyd.conf`), the deployer sets `tls_allowed_dn_list`. On Alpine, it also sets `listen_tls = 1` and `listen_tcp = 0`.

### The migration address

The migration address of a VM host is the address that its migration traffic uses. The destination QEMU listens on it, the peers connect to it, and it is in the certificate of the VM host. A separate migration network keeps the large memory copies off the management and cluster network.

The first of these that matches is the migration address:

1. `libvirt.migration_address` of the node.
2. `libvirt.migration_interface` of the node: the first IPv4 address of that interface.
3. `migration.interface` of the block: the first IPv4 address of that interface on the node.
4. The [address of the node in the cluster](networking-and-tuning.md#the-address-of-a-node).

The deployer writes the address to these places:

- `/etc/libvirt/qemu.conf`: `migration_address` and `migration_host`.
- The certificate of the VM host: an IP SAN, with the names and addresses of the VM host and `127.0.0.1`.
- The firewall of the peers: the other VM hosts allow the address, as a /32 (or /128), on port 16514 and on the migration ports. With `migration.cidrs`, the sources are those CIDRs instead.

The deployer resolves all addresses once, before it prepares any node. So the firewall of a node that is prepared early already allows the peers that are prepared later.

If the apply cannot reach a VM host, this VM host keeps its allowance on the peers. The allowance has its address from the plan or from the last `apply`, or the last address that the records of the peers name (`libvirt: <host> not reached; its plan address <address> is kept in the peers' migration rules`).

### Migration addresses that apply refuses

The address must be on the node. `apply` checks this for `migration_address` and for the interfaces, before it changes anything. It does not check `cluster_address` and `host`. So if the node itself does not have the address with which the others reach it, for example behind a NAT, set `migration_address` or an interface. The errors are:

- The address is not on the node: `node [<host>]: libvirt migration_address <address> is not an address of the node (nothing was changed)`.
- The interface of `migration_interface` or `migration.interface` has no IPv4 address on the node: `node [<host>]: libvirt migration interface <interface> has no IPv4 address (nothing was changed)`.
- The cluster address of the node is a name, and no other source gives an address. The error names the node: `libvirt migration needs an IP address, and the cluster address of the node is the name <name>: set its cluster_address, cluster_interface or cluster_network, libvirt.migration.interface, or migration_interface or migration_address in the node's libvirt block (nothing was changed)`.

### The libvirt CA

The VM hosts trust a CA of their own, one for each region, and not the cluster CA. The reason is that libvirt trusts every certificate that its CA signs, and a certificate of the cluster CA or of a [node CA](security.md#node-ca-for-nodes-that-come-up-by-themselves) must never open a connection to libvirt.

The first `apply` with migration on makes the files `certs/libvirt-ca-<region>.pem` and `certs/libvirt-ca-<region>-key.pem` next to the plan (`<region>` is `metadata.region`). If there is a master key, the key of the CA is stored encrypted with it. The key file has mode 0600. The CA is valid for 10 years, and `apply` warns when less than 180 days are left. The deployer has no libvirt CA rotation. See [Security](security.md#the-libvirt-ca-per-region).

You can use your own CA with `libvirt.migration.ca_cert_path` and `ca_key_path`, both or neither. The deployer reads them like `security.pki`, and it never rewrites them. If it cannot load a CA, that is an error, and never a reason to make a new one.

A VM host trusts only the VM hosts of its own region. There is no migration across regions or plans.

### When the local state is lost

A VM host keeps the CA at `/etc/pki/CA/cacert.pem`. If the apply finds that the VM hosts trust another CA than the one it has (the `certs/` directory was lost and the apply made a new CA), it refuses before any change. So the VM hosts are not split into those with the old and those with a new CA. The message names the VM hosts and gives three ways out:

- Restore `certs/` from a backup of the directory that set the VM hosts up. If the key of the CA is encrypted, the deployer also needs the same [master key](security.md#the-master-key), which is not in `certs/`.
- Set `ca_cert_path` and `ca_key_path` to the libvirt CA of the region.
- Turn `migration` off and apply, which deletes the TLS files that the deployer wrote. Then turn it on again, to set the VM hosts up with a new CA.

The deployer never deletes a CA copy that it adopted (one that was already on the node with the same content) or that an operator placed. If a VM host has such a copy, delete `/etc/pki/CA/cacert.pem` (and `/etc/pki/qemu/ca-cert.pem`) on it by hand before you turn `migration` on again. Otherwise, the next apply refuses the copy as a file that it did not write.

### Host certificates

Each VM host has one certificate, for server and client authentication. The daemon, the client side of the VM host and QEMU use it.

| Field | Value |
| --- | --- |
| Subject | `CN=<hostname, else host>, OU=libvirt-<region>, O=<metadata.name>` |
| DNS names | the `hostname` of the node, `localhost`, and also `host` and the address in the cluster if they are names |
| IP addresses | `host` and the address in the cluster if they are IP addresses, the migration address, `127.0.0.1` |
| Validity | 3 years, but never beyond the end of the CA |

The deployer issues the certificate again in these cases:

- A copy on the node is missing, or the copies differ.
- The key does not belong to the certificate.
- The group or the mode of a key file is wrong. The keys of the daemon are 0600, and those of QEMU are `root:<qemu group>` 0640.
- The names or the migration address changed.
- 30 days or less are left.

Otherwise, the deployer keeps the certificate, and a second apply writes nothing.

### Which clients a VM host accepts

`tls_allowed_dn_list` limits the clients to the VM hosts of the region. It has one entry: `["O=<metadata.name>,OU=libvirt-<region>,CN=*"]`. The RDNs are in the order of the encoding of the certificate, because libvirt compares them in that order. The log of libvirt shows the peer in that way, for example `Peer DN is O=norca-prod,OU=libvirt-eu-central,CN=vm-01` (Debian 12, libvirt 9.0.0, GnuTLS 3.7.9). libvirt refuses the same DN in the order of RFC 4514 (`CN=*,OU=...,O=...`), and Rocky 9 showed the same.

If a VM host was set up when the list had two entries, the next apply gives it the single entry, because the deployer recognizes its own earlier line.

With migration, `metadata.name` has rules, because it is the `O` of the DN. It can have up to 64 letters, digits, spaces, `.`, `_` and `-`. It must begin with a letter or a digit and must have no space at the end. So the DN pattern matches only itself. `validate` reports a name that breaks these rules.

### Files and settings on a VM host

The deployer has these files on a VM host with live migration. Without it, the deployer edits only `/etc/libvirt/qemu.conf` on Alpine, for [the user of QEMU](#the-user-of-qemu), and has the last two files.

| Path | Content | Owner, mode |
| --- | --- | --- |
| `/etc/pki/CA/cacert.pem` | the libvirt CA of the region | root, 0644 |
| `/etc/pki/libvirt/servercert.pem`, `clientcert.pem` | the certificate of the VM host | root, 0644 |
| `/etc/pki/libvirt/private/serverkey.pem`, `clientkey.pem` | its key (the directory is 0700) | root, 0600 |
| `/etc/pki/qemu/ca-cert.pem`, `server-cert.pem`, `client-cert.pem` | the CA and the certificate of the VM host | root, 0644 |
| `/etc/pki/qemu/server-key.pem`, `client-key.pem` | the key | `root:<qemu group>` 0640 (`libvirt-qemu` on Debian and Ubuntu, `qemu` elsewhere) |
| `libvirtd.conf` or `virtproxyd.conf`, `/etc/libvirt/qemu.conf` | the keys above | the existing file, which keeps its mode |
| `/etc/conf.d/libvirtd` (Alpine) | the token `--listen` in `LIBVIRTD_OPTS` | the existing file |
| `/var/lib/norca-deployer/libvirt` | the record of what the deployer wrote, set, added and enabled | root, 0600 |
| `/var/lib/norca-deployer/libvirt-restart-pending` | a restart that is due (below) | root, 0600 |

On the RHEL family with SELinux, the deployer restores the labels of the TLS files and of the configuration files that it edits.

### How the configuration files are edited

libvirt has no drop-in directory for its configuration. So the deployer manages only its own keys, in place:

- If a key is absent, only commented out, or holds the shipped default, the deployer sets it. It replaces the active line, or it appends a line under the comment `# managed by norca-deployer`.
- If a key already holds the value of the deployer, the deployer leaves it alone. If an earlier apply wrote the value and the plan changes it (a new migration address), the deployer replaces it.
- If a key has a third value, the deployer refuses the node before any change and names the file and the key: `<file>: <key> is set to <value>, neither the shipped default nor the deployer's; remove it or set it yourself to <wanted>`.
- If a key is set twice, that is a conflict, unless every line holds the value of the deployer or the shipped default: `<file>: <key> is set on lines <n>, <m> and one of them is <value>, neither the shipped default nor the deployer's; keep one line or set them all yourself to <wanted>`.
- In an option string, the deployer adds only the token `--listen`. The other options stay.

### Refusals before any change

`apply` checks every node first. If it refuses one node, nothing is changed on any node. It refuses a node in these cases:

- A TLS file is not the deployer's. A target path of the TLS files exists, the record does not name it, and it is not what the deployer would write: `node [<host>]: <path> exists and was not written by norca-deployer; move it away or remove it (nothing was changed)`. But the deployer adopts a CA copy that holds the CA of the region, and it never deletes it later. It also takes over a certificate and key that belong to the CA of the region and to this node. In the cases of [Host certificates](#host-certificates), it issues them again. The removal deletes them.
- Another program uses port 16514: `port 16514 is in use by another program (<program>)`. The TLS socket unit of the node's own libvirt is no conflict.
- A systemd `libvirtd` runs with `--listen`, which cannot be combined with socket activation: `node [<host>]: libvirtd runs with --listen (<file>); remove it so <tls unit> can take over, then apply again (nothing was changed)`. The token can be in the `ExecStart` of the unit, or in the `LIBVIRTD_ARGS` that ExecStart passes, set by `Environment=` or by an `EnvironmentFile=` of the unit and its drop-ins. A comment after the value does not count.
- A configuration key has a third value or is a duplicate (above). On Alpine, this includes the user and the group of QEMU, also without `migration`.
- The system is not supported: Debian 11, Ubuntu 20.04, and other families, versions and architectures (above).
- A migration address cannot be resolved (above).

### The restart waits for a migration

If the TLS files, the keys (also the user of QEMU on Alpine) or the listener changed, the daemons that read them restart once. These are `libvirtd`, or `virtproxyd` and `virtqemud` on the modular RHEL family. On Alpine, it is the `libvirtd` service. The restart does not stop running VMs, because the QEMU processes are separate, and the daemon takes them over again.

But the deployer never restarts a daemon during a migration. Before the restart, the step asks the local daemon with these commands:

- `virsh list` gives the active domains (running or paused). This includes the destination of an incoming migration.
- `virsh domjobinfo` for each of them. A domain is busy if it has a job other than `None`.
- `virsh domstate --reason` for each of them. A domain is busy if it is `paused (migrating)` or in post-copy. A domain that is `running (migrated)` is not busy, because it stays in this state on a destination after the migration ended.

The step does not ask a defined domain that does not run, such as a template or the copy that a migration leaves on its source. Such a domain never defers the restart. An active domain that cannot be asked counts as busy, unless it shut off meanwhile.

The step writes the marker `/var/lib/norca-deployer/libvirt-restart-pending` before the first change that needs the restart, and removes it after the restart. So if an `apply` is cut off between the two, the next one does the restart.

If a domain is busy, the step defers the restart. The marker stays. The step warns, and goes on with the files that are already in place: `libvirt: a migration runs (<domains>): the restart of <units> is deferred to the next apply`. For another job, for example a backup, the message is the same.

If the step cannot tell whether a migration runs, it also defers the restart: `libvirt: cannot determine whether a migration runs: the restart of <units> is deferred to the next apply`. This is so if virsh does not answer and a daemon is active, or if the check ran out of its 60 seconds.

The next apply completes the restart. It finds the marker, checks again, restarts if nothing migrates, and deletes the marker. A restart that failed leaves the marker too.

Until the restart, the daemon does not use a changed certificate. QEMU reads `/etc/pki/qemu` for each migration, so it is not affected. This step never restarts the Norca agent.

### The sockets start with the restart

systemd refuses to start a socket unit whose service runs, so the step only enables `libvirtd-tls.socket` (or `virtproxyd-tls.socket`). The restart then stops the service, starts the socket, and starts the service again, which takes over the socket. If a TLS socket is enabled but not active, that alone is a reason for the restart. So if a start waited for a migration, the next apply does it.

The daemon's own sockets start in the same way, with or without migration. An example is a `libvirtd.socket` that somebody stopped by hand while `libvirtd` runs. If a socket of the table above is not active while its service runs, it starts in the same restart: the service stops, the socket starts, and the service starts again. On the modular family, the service can be `virtqemud` or the daemon of a driver. An inactive socket alone is a reason for the restart, and the log of the restart names it: `restarted (start libvirtd.socket libvirtd-ro.socket)`.

The deployer never stops `virtlogd` and `virtlockd` for this, because they hold the logs and the locks of the running VMs. For their sockets, the step only warns: `libvirt: virtlogd.socket not active and not started: ...`.

### Firewall

With `tuning.apply_firewall_rules`, the firewall step opens these ports on the selected VM hosts, from the other VM hosts only (or from `migration.cidrs`):

| Port | Protocol | Sources |
| --- | --- | --- |
| 16514 | tcp | the migration addresses of the other VM hosts (/32), or `migration.cidrs` |
| `port_min`-`port_max` (49152-49215) | tcp | the same |

The deployer reconciles these rules together with the others. So if you add a VM host to the plan or remove one from it, the same apply changes the sources on its peers.

The rules only add allowances. Without `tuning.firewall.default_deny`, nothing denies other sources.

### Why TLS and not SSH

A migration over SSH needs all of this:

- A key pair for each VM host, whose public key is authorized on every other VM host.
- A user with access to the libvirt socket.
- The host keys of the peers, known on every VM host.
- A rotation of all of it.

The deployer would have to create private keys and distribute them between VM hosts, which it does nowhere else. The data stream would either stay unencrypted or run through the daemons, at the cost of CPU and throughput.

TLS needs a CA, a certificate for each VM host, and a rotation in which the deployer issues the certificates again. It encrypts both the control channel and the QEMU stream, and it limits trust to one CA.

## The VM driver

The `vm` block turns the VM driver of Norca on, on nodes that the `libvirt` block prepares:

```yaml
libvirt:
  hosts: [vm-01, vm-02]
vm:
  hosts: [vm-01, vm-02]           # default: all clients that the libvirt block selects
  # node_pools: [kvm]             # and the clients of these node pools
  pools:
    - name: local
      path: /var/lib/norca-vms    # the directory for the disks of the VMs
      reserved: 10%               # this part stays free
      overcommit: 1.0             # how often the rest can be promised to disks
  image_cache: {pool: local, max_size: 100GiB}
```

| Key | Default | Description |
| --- | --- | --- |
| `hosts` | all clients that the `libvirt` block selects | The nodes with the VM driver: `host` or `hostname` entries of the inventory. The `libvirt` block must select each of them |
| `node_pools` | | Node pools. The block selects the clients that are in `hosts` or in one of these pools. A node whose `arch` is not `amd64` is left out. The `libvirt` block must select all others. See [Select nodes by their pool](node-labels-and-pools.md#select-nodes-by-their-pool) |
| `pools[].name` | | The name of the pool, with up to 128 letters, digits, `.`, `_` and `-`. It begins and ends with a letter or a digit, because a job cannot name another one. In HCL, a pool is a `pools "local" { ... }` block |
| `pools[].path` | | The directory of the pool, an absolute path. See [The directory of a pool](#the-directory-of-a-pool) |
| `pools[].reserved` | `10%` | What stays free in the pool: a part, such as `10%`, or a size, such as `20GiB` |
| `pools[].overcommit` | `1.0` | How often Norca promises the rest to disks. With `1.0`, a VM can fill its disk at any time. With `2.0`, the pool can get full before the disks are |
| `image_cache.pool` | the only pool | The pool for the images. With several pools, the key is required |
| `image_cache.max_size` | `50GiB` | How much space the images take |

The defaults of `reserved`, `overcommit` and `max_size` are those of Norca. The deployer writes only the values that the plan has.

The block needs a Norca release with the VM driver. An older agent starts all the same: it logs a warning about the settings that it does not know, and the node gets no VMs.

On each selected node, `apply` makes the directories of the pools and writes the settings into `norca.hcl`:

- If the node has a list of drivers (`client_settings.drivers`), the list gets `vm`. Without a list, the agent takes all drivers.
- With `libvirt.migration`, the driver gets [the migration address](#the-migration-address) of the node. The driver only publishes it as an attribute of the node. Norca does not move running VMs yet.
- The kernel module `tun` is loaded, and the file `/etc/modules-load.d/norca-vm.conf` loads it at each boot. The driver takes no VMs without the device `/dev/net/tun`, and on Alpine nothing else makes it. This does not depend on `tuning.apply_sysctl`. On Alpine, the deployer also puts the service `modules` into the boot runlevel if it is in none. If the module cannot be loaded, `apply` warns. After an upgrade of the kernel, restart the machine then.
- A change of the block restarts the agents of these nodes, at most `upgrade.max_parallel_clients` at the same time. `plan` names them. VMs that run go on, because they do not belong to the process of the agent.

### The directory of a pool

The deployer makes the directory for root with the mode `0711`, so the user of QEMU can pass it and cannot list it. It does the same with a directory that is there and is empty. If other files are in it, `apply` stops before any change, because the directory belongs to something else.

These rules are for the path:

- It is not a directory of the system, such as `/usr` or `/var/lib`. A directory of your own below `/var/lib` is right.
- It is not in a directory of the agent (`data_dir` and the other [`paths`](configuration.md#paths)), in a host volume or in another pool, and none of them is in it. The deployer looks at this on the node too, because a link can lead from one to the other.
- The user of QEMU can pass every directory above it. A directory with the mode `0755` or `0711` is enough. If one is closed, `apply` and `plan` warn.

Inside the pool, the driver makes the directories `images`, `vms` and `tmp`. An image belongs to the user of the agent and to the group of QEMU, with the mode `0640`. So QEMU can read an image and cannot change it. The group is the one with which libvirt starts QEMU on this system. The disk of a VM belongs to the user of QEMU while the VM runs.

### A pool on a file system of its own

A pool can be on a file system of the [`storage` block](storage.md) or on one that you mounted yourself. The same `apply` mounts the first kind before it makes the directory.

Use the place of the mount itself as `path`, for example `/srv/vms` for a file system that is mounted at `/srv/vms`. Then the agent also sees when the mount is missing. If you mount the file system yourself, mount it, or at least write its line in `/etc/fstab`, before the first `apply`.

While such a file system is not mounted, the path is a directory on the disk of the system, and VMs can fill this disk. So the deployer does not make a pool there. It also does not take another file system for the pool, because that hides the disks of the VMs. `apply` stops before any change on any node, and `plan` says the same, in these cases:

- A line in `/etc/fstab` names the path or a directory above it, and nothing is mounted there.
- The pool was on another file system at the last `apply`. The deployer has a record of it on the node: `/var/lib/norca-deployer/vm-pools`.
- The directory has the mode `0000`, which the `storage` block gives to a directory below a mount.

If the file system is only not mounted, mount it, and run `apply` again. The pool comes back without a restart of the agent.

In the other cases, an empty file `norca-pool` in the directory says that the pool has to be there from now on. The VM driver and the deployer look at the same file. It deletes nothing: the disks in the directory `vms` beside it stay, and the pool has them.

The disks do not move with the pool. What was in the former place stays there.

#### Before you change the place

Stop the agent on the node first, for example with `systemctl stop norca`:

- An agent that runs writes into the empty file at its next look, and then the file is not empty any more.
- An agent that runs has a lock on this file, so `umount` says that the target is busy. A VM with a disk in the file system also keeps it busy. Stop such VMs before you unmount it.
- With `drain_on_shutdown`, the stop of the agent drains the node. Without it, the VMs go on.

#### The pool has to be in the directory itself

These steps are for a pool that has to be on the disk of the system from now on, or on the file system that is there now:

1. Stop the agent.
2. If the directory was below a mount of the `storage` block, unlock it: `chattr -i /srv/vms`.
3. Make the empty file, in place of one that is there: `mkdir -p /srv/vms && rm -f /srv/vms/norca-pool && : > /srv/vms/norca-pool`.
4. Run `apply`. It starts the agent.

#### A wrong file system is mounted over the pool

1. Stop the agent.
2. Unmount the wrong file system: `umount /srv/vms`.
3. Look what is there now: `findmnt /srv/vms`.
   - If the pool is a file system of its own, `findmnt` shows it. If it shows nothing, mount the right one.
   - If the pool was in the directory itself, make the empty file as in the steps above. If the agent ran in the meantime, it took the wrong file system for the one of the pool, and without the file it waits for that one. `apply` does not see this.
4. Run `apply`. It starts the agent.

#### The pool moves to another file system at the same path

1. Drain the node, and wait until its VMs are gone.
2. Stop the agent.
3. Unmount the old file system, mount the new one at `/srv/vms`, and correct `/etc/fstab` or the `storage` block. If the pool was in the directory itself, the `storage` block refuses the directory, because it has files. Then move the directory away first, for example to `/srv/vms-old`.
4. Run `apply`. If it asks for the empty file, make the file as in the steps above, and run `apply` again. This is also true if you copied all files of the old pool: the pool keeps the disks beside the file.

`apply` and `plan` warn if the driver used a pool at the last `apply` and nothing of it is left at its place, for example because an empty disk is mounted there now. The pool begins new then. If you did not change the disk on purpose, stop the agent, mount the right one, and run `apply` again. If the agent began the new pool before the `apply`, only the log of the agent says it.

### Change and remove a pool

The deployer never deletes a pool, an image or a disk of a VM. This is also true for a [decommission](adding-and-removing-nodes.md#removing-a-node) with `purge_data`, which names the directories that stay. If a pool is in a directory that `purge_data` deletes, the decommission refuses, and nothing is changed for the node.

- If a pool gets smaller settings (more `reserved`, less `overcommit`) while VMs have disks in it, `apply` and `plan` warn. The disks stay. New VMs get no disk there until the pool has space again.
- If a pool leaves the plan while VMs have disks in it, `apply` stops before any change. The driver would not find these disks any more. The same is true for another `path`, for a node that the block does not select any more (for example because its `node_pool` changed), and for a plan without the block.
- If a pool without disks leaves the plan, its directory stays with the images in it, and `apply` says so once. Delete it by hand if you do not need it.
- If VMs still run on a node after the drain of a decommission, the output names them. The deployer does not end them, and no agent looks after them any more.
- If the disk or the file server of a pool does not answer, `apply` waits about a minute and then stops at this node. Repair it, or unmount the file system with `umount -l`.

If the block does not select a node any more, `apply` also deletes `/etc/modules-load.d/norca-vm.conf`. The module `tun` stays loaded until the next boot, because other programs can use it. A decommission deletes the file too.

To remove a pool that has disks:

1. Drain the node, and wait until its VMs are gone.
2. Look into the directory `vms` of the pool. Delete what you do not need there.
3. Take the pool out of the plan, or let the block not select the node any more. Then run `apply`.

### The time to stop a VM

When Norca stops a VM, it asks the guest to shut down and waits for the `kill_timeout` of the task. After this time it turns the VM off, as if somebody pulled the plug, and the guest can lose data.

If a storage hangs, the requests of many VMs wait for each other. So a healthy guest can need up to a minute more until it gets its request. With a `kill_timeout` below one minute, Norca can turn it off before that. Set `kill_timeout` in the job to more than one minute.

The agent of a VM host allows a `kill_timeout` of up to 5 minutes, because the deployer writes `max_kill_timeout = "5m"` there. This limit is for all tasks of the node, and a longer `kill_timeout` is cut to it. If you want another limit, set [`client_settings.max_kill_timeout`](configuration.md#client_settings). If it is below one minute on a VM host, `validate` warns.

### Network programs of the host

The driver makes network cards for the VMs on the host. Their names begin with `nt` and `nv`. The network programs of the host must leave these cards alone. If such a program gives one of them an address or a route, the network of the VM or of the host can stop working.

The deployer does not change these programs. If a VM host runs a DHCP client such as `dhcpcd`, NetworkManager or systemd-networkd, look whether it takes care of every card that it finds. If it does, exclude the names `nt*` and `nv*` in its configuration.

## What `validate` checks

`validate` does not connect to the nodes. It reports every error of the block:

- Keys and values:
  - An unknown key.
  - A `roles` value other than `master` or `client` (`libvirt.roles: <role> must be master or client`).
  - A `hosts` entry that is no host or hostname of the inventory (`libvirt.hosts: <host> is not a host or hostname of the inventory`), or that is a Windows node.
  - A `node_pools` entry without a node of the inventory (`libvirt: node_pools[0]: no node of the inventory is in the pool "kvm"`), or with no node that the block can take.
- Dependencies between keys: `libvirt.rbd needs libvirt.daemon`, `libvirt.migration needs libvirt.daemon`, `libvirt.enable_crb needs libvirt.development`.
- Migration:
  - A `metadata.name` that breaks the rules above.
  - `libvirt.migration.interface: "<name>" is not an interface name`.
  - `libvirt.migration.cidrs: "<value>" is not a CIDR or address`.
  - `libvirt.migration: ca_cert_path and ca_key_path go together`.
  - The ports: `port_min` and `port_max` must be between 1024 and 65535, and `port_min` must not be above `port_max`. The range must not overlap the dynamic ports (`network.dynamic_ports`) or a Norca port (`http`, `rpc`, `serf`, `bus`, `bus_cluster`, `alloc_migrate`, and `bus_leafnode` if `bus.leafnodes` is on).
- The `libvirt` block of a node:
  - `node <host> has libvirt settings but libvirt does not select it`.
  - `node <host>: set migration_interface or migration_address, not both`.
  - A `migration_interface` that is no interface name.
  - A `migration_address` that is no IP address (`node <host>: libvirt.migration_address "<value>" is not an IP address`).
  - `nodes <a> and <b> have the same migration address <address>`.
- The `vm` block:
  - `vm needs the libvirt block`, or `vm needs libvirt.daemon`.
  - A block without a pool, a name or a path that two pools have, and a path that breaks [the rules](#the-directory-of-a-pool).
  - A value of `reserved`, `overcommit` or `max_size` that is no part, number or size, and an `image_cache.pool` that does not exist.
  - A `hosts` entry that is no node of the inventory, a Windows node, a server that runs no client, or a node that the `libvirt` block does not select. A machine of node scaling cannot be a VM host.
  - A `node_pools` entry without a node of the inventory, or with no node that the block can take, or with a node that the `libvirt` block does not select.

`validate` also prints warnings. The plan then stays valid, and with `-o json` they are in `warnings`:

- `libvirt selects no node`.
- `libvirt: migration needs two VM hosts, the block selects fewer`.
- `libvirt: tuning.apply_firewall_rules is false: open 16514/tcp and <min>-<max>/tcp between the VM hosts yourself`.
- `libvirt: the libvirt rules allow the other VM hosts, but nothing denies other sources: 16514 and <min>-<max> are open to anyone who reaches the hosts unless tuning.firewall.default_deny is on or another firewall denies them`.
- `libvirt: on the RHEL family libvirt-devel needs the CRB repository: set enable_crb or enable it yourself`. This warning comes with `development` without `enable_crb`, if `host_packages` has no `dnf` block.

- `vm selects no node`.
- `the VM driver is off on <nodes>, although their drivers have it`. `client_settings.drivers` of these nodes names `vm`, and the `vm` block does not select them.
- `vm: libvirt.disable_guests_service is false`. The service `libvirt-guests` starts VMs that Norca placed elsewhere, so the driver takes no VMs while it is on.

`validate` cannot know the systems of the nodes or what is on them. `apply` checks the system, the files and the addresses (above) before it changes anything.

## What `apply` does

Before it prepares the nodes, `apply` does this once for all of them:

- It reads the facts of every node.
- It runs the preflight of the block (above).
- It resolves the migration addresses of all VM hosts.
- It loads the libvirt CA, or makes and saves it.

The order on each node is this ([Host packages and scripts](host-packages-and-scripts.md) has the full list):

1. The `pre_install` scripts.
2. On the RHEL family with `enable_crb`, the CRB repository. Then the repositories and one install transaction, which includes the libvirt packages. The deployer checks each package for a candidate first.
3. On OpenRC, the init system is made ready.
4. The libvirt step. It enables and starts the units of the daemon, and disables `libvirt-guests` (`disable_guests_service`). On Alpine, it sets the user of QEMU. With migration, it writes the TLS files and the configuration keys and sets up the TLS listener. Then it does the one restart, or defers it. At the end come the note about the default network and the check of `/dev/kvm`.
5. The `post_packages` scripts. They can use a running libvirt, for example to define a storage pool or a secret.
6. Tuning, directories, the directories of [the pools](#the-directory-of-a-pool) and the module `tun`, the Norca binary, CNI, certificates, `norca.hcl`, the firewall with the libvirt rules, and the service.
7. The `post_install` scripts.

With migration, the deployer reads the versions of libvirt and QEMU in the libvirt step of each node. After all nodes are prepared, it compares them. If they differ, it warns: `libvirt/QEMU versions differ between the VM hosts (<host>: libvirt <x.y>, QEMU <x.y>; ...): live migration from a newer QEMU to an older one can fail`.

A second apply with the same plan changes nothing on the VM hosts. It installs no package (it does not touch an installed package of the table), writes no file, edits no key, changes no unit, keeps the certificates, restarts nothing, and leaves the firewall as it is. If somebody disabled a unit, deleted a certificate, or changed a key back to the old value of the deployer by hand, the next apply puts it back and reports it.

## Removal

The deployer removes the migration setup if you remove the `libvirt` block, if `migration.enabled` turns false, or if a node leaves the selection. The deployer cannot know from the plan which nodes an earlier plan prepared. So it looks on every Linux node of the inventory for the record `/var/lib/norca-deployer/libvirt` (one file test). A node with a record gets the removal, and a node without one gets nothing.

On Alpine, [the user of QEMU](#the-user-of-qemu) stays when you only turn `migration` off. It goes with the block, with `daemon: false`, or when the node leaves the selection. QEMU then runs as root again on this node, for each VM that starts after that. If you go on with VMs there, set `user` and `group` in `/etc/libvirt/qemu.conf` yourself.

The deployer removes only what the record names:

- The TLS listener. This is the TLS socket unit that the deployer enabled (it is disabled and stopped), or on Alpine the `--listen` token.
- The files that the deployer wrote (the certificates and keys). It keeps an adopted CA copy, that is, one that was on the node already with the content that the deployer would have written.
- Its lines in the configuration files. The deployer puts them back to the original line, or deletes them if it appended them. It restores a line only if the line still reads what the deployer wrote. If the operator changed a line since then, it stays as it is, and the apply says so: `<file>: <key> was changed since the deployer set it; left as it is` (for the token: `<file>: <key> was changed since the deployer added <token>; left as it is`). For a configuration file that is gone, it says `<file> is missing; the lines norca-deployer set in it were not restored`.
- The firewall rules. The reconciliation drops what the plan no longer asks for.

### The removal waits for a migration

The files and the listener go together with the restart of the daemons that run. If somebody removed a daemon unit by hand, this does not stop the removal. The rule is the same as for the other restart: while a migration runs, the removal waits, with the marker. The reason is that a post-copy recovery reads the certificates again, and that a daemon that its socket starts needs the CA.

While a removal waits, the deployer keeps the firewall rules, so that the migration can finish. The next apply finishes the removal. The peers drop the VM host one apply after its removal is completed (one more firewall change).

### What the removal keeps

The removal keeps the packages, the running daemon, `libvirt-guests` as it is (disabled), CRB if the deployer enabled it, and every VM, pool and secret.

The deployer does not uninstall libvirt, because this would kill the VMs that run on the node, and the deployer cannot know whether the driver has drained the node. If you want to uninstall it, do it yourself with a script.

### A node that is decommissioned

A node that is decommissioned gets the same removal before the deployer deletes `/var/lib/norca-deployer`, because the record is there.

The deployer always puts its lines in the configuration files back, by the same rules as above. If domains run on the node, it keeps the TLS files and only disables the TLS unit. It prints what to do and in which order: `libvirt: domains are running on <host> (or virsh did not answer); after they are stopped or migrated, stop <units>, restart <daemons>, then remove these files: <files>`.

If no domains run, it stops the listener, deletes the files and restarts the daemons that run.

## Limits

- The block is only for nodes of the inventory. It does not cover the machines of the node scaling operator.
- A plan has one block, which is one group of VM hosts. Migration works only within the region and the block.
- There is no Ceph library and no Ceph test. The deployer only installs the packages (`rbd`). The tests check only that the packages are there and that the RBD pool type is supported (`virsh pool-capabilities`). A real RBD pool needs a Ceph cluster, which the test lab does not have yet.
- The deployer does not uninstall libvirt. The packages and the daemon stay when you remove the block.
- The libvirt CA has no rotation. The [rotation of the cluster CA](ca-rotation.md) does not change it.
- Windows is not supported. arm64 is not supported with the `vm` block, and not tested without it. Fedora and CentOS Stream are not tested.
- We recommend that the VM hosts have the same versions of libvirt and QEMU. If they differ, the deployer only warns.

See also: [Host packages and scripts](host-packages-and-scripts.md), [Supported systems](supported-platforms.md), [Security](security.md), and [Networking and tuning](networking-and-tuning.md) for the firewall.
