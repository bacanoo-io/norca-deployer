# libvirt on the hosts

<!-- description: The libvirt block prepares the VM hosts of a cluster: the libvirt library, the daemon with QEMU and KVM, RBD support, the headers, and live migration over TLS with a libvirt CA per region, certificates, firewall rules and a restart that waits for a running migration. Keys, the migration address, what validate and apply do, removal and limits. -->

The `libvirt` block of the plan prepares the nodes that run virtual machines. It installs the libvirt library, the libvirt daemon with QEMU and KVM, optionally the RBD drivers and the development headers, and with `migration` it sets up **live migration between the VM hosts over TLS**: a CA of its own for the region, a certificate per host, the TLS listener, the QEMU keys that encrypt the data stream, and the firewall rules between the VM hosts.

**What the block does not do:**

- It does not configure the VM driver in `norca.hcl`; that comes with the driver.
- It does not install, configure or link anything of Ceph beyond the client drivers of libvirt and QEMU that `rbd` names. There is no `ceph-common`, no `/etc/ceph` and no Ceph key: the driver creates the libvirt secret of a Ceph client itself.
- It does not define storage pools, networks or domains, and it does not change libvirt's `default` network.
- It never restarts the Norca agent: the driver notices libvirt on a running agent by its fingerprint.

## The block

A top-level block beside `host_packages`, `consul` and `tuning`. **Its presence turns it on**; there is no `enabled` key at the top. An empty key (`libvirt:` with nothing, or all of its keys commented out) is an error: write `libvirt: {}` for libvirt with its defaults.

```yaml
libvirt:
  roles: [client]                 # master | client; default [client]
  hosts: [vm-01, vm-02, vm-03]    # host or hostname; empty = all nodes of the roles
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
| `roles` | `[client]` | `master` or `client`: the roles of the nodes the block selects. A server that runs a client too (it has `client_settings`) is selected by `client` |
| `hosts` | all nodes of the roles | `host` or `hostname` entries of the inventory; every entry must exist |
| `daemon` | `true` | The libvirt daemon, QEMU and the UEFI firmware (amd64). `false` with `development: true` makes a build host |
| `rbd` | `false` | libvirt's RBD storage backend and QEMU's RBD block driver. Needs `daemon` |
| `development` | `false` | The libvirt headers |
| `enable_crb` | `false` | On the RHEL family, enable the CRB repository before the install; `libvirt-devel` comes from there. Needs `development` |
| `disable_guests_service` | `true` | Disable the `libvirt-guests` service: it would suspend or shut down running domains at host shutdown and resume them at boot, while Norca has rescheduled the allocations elsewhere, and the same VM would run twice |
| `migration.enabled` | `false` | Live migration: the TLS listener, the certificates, the QEMU keys, the firewall rules. Needs `daemon` |
| `migration.interface` | the cluster address | The interface whose first IPv4 address carries the migration traffic |
| `migration.port_min`, `migration.port_max` | `49152`, `49215` | The ports QEMU takes for incoming migrations (1024-65535) |
| `migration.cidrs` | the other VM hosts | The sources of port 16514 and of the migration ports, CIDRs or addresses |
| `migration.ca_cert_path`, `migration.ca_key_path` | the deployer's CA of the region | Your own libvirt CA, both or neither; see [the libvirt CA](#the-libvirt-ca) |

- **The library is always installed** on the selected nodes. The driver loads it when it runs, so a node that the block does not select runs the same Norca binary without libvirt.
- **One block per plan.** Hosts whose migration traffic goes elsewhere set it on the node (below).
- **Inventory nodes only.** The machines of the [node scaling operator](node-scaling-machines.md) get nothing from the block.
- **Unknown keys** are an error of the plan, with their line.

A complete example: three VM hosts, migration on the storage network `ens5`, RBD disks, default deny on:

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

Set a node's `libvirt` keys only where the node differs from the block:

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
| `migration_interface` | The interface whose first IPv4 address is the node's migration address |
| `migration_address` | An IP address of the node |

At most one of the two. The block on a node that the top-level `libvirt` block does not select is an error.

### Interaction with `host_packages`

The libvirt packages join the **install transaction of `host_packages`** of the node's package manager. When `host_packages.<manager>.install` names a package of the table below, **its entry wins** (`version`, `hold`, `repository`, `file`): the block adds only the names `host_packages` does not have. An operator who wants libvirt from another repository (a newer QEMU) writes the repository and the packages in `host_packages` and keeps the block for the rest.

## Systems and packages

**Supported:** Debian 12 and newer, Ubuntu 22.04 and newer, RHEL 9 and newer and its rebuilds (Rocky Linux, AlmaLinux), Alpine 3.22 and newer; amd64.

- **Refused before anything changes:** Debian 11 and Ubuntu 20.04 (`Debian 11 is not supported for libvirt: it needs Debian 12 or newer`, `Ubuntu 20.04 is not supported for libvirt: it needs Ubuntu 22.04 or newer`), a family or init system other than Debian or RHEL with systemd and Alpine with OpenRC (`libvirt: <family>/<init> is not supported`), an architecture other than amd64 and arm64, and a node without a package manager.
- **Warned about, accepted:** arm64 (`libvirt on arm64 is not tested`), Fedora and CentOS Stream (`libvirt: Fedora/CentOS Stream are not tested`; Fedora has no CRB, so `enable_crb` does nothing there).
- **Not supported:** Windows. A Windows node named in `libvirt.hosts` is an error of `validate` (`libvirt.hosts: <host> is a Windows node`), and a Windows node is never selected by `roles`.

The deployer knows the packages from an internal table. You do not list them in `host_packages`. Every package is installed **without recommended packages**, so the table names what is needed.

| Option | Debian, Ubuntu (apt) | RHEL, Rocky, Alma (dnf) | Alpine (apk) |
| --- | --- | --- | --- |
| library (always) | `libvirt0` | `libvirt-libs` | `libvirt-libs` |
| `daemon` | `libvirt-daemon-system`, `qemu-system-x86`, `qemu-utils`, `ovmf`; on Debian 13 and Ubuntu 26.04 also `libvirt-daemon-lock` (virtlockd, otherwise only a Recommends), on a derivative of them and on Debian testing and sid when its repositories have it | `libvirt-daemon-driver-qemu`, `-driver-storage-core`, `-driver-secret`, `-driver-network`, `-driver-nodedev`, `libvirt-daemon-proxy`, `-log`, `-lock`, `-common`, `libvirt-client`, `qemu-kvm-core`, `qemu-img`, `edk2-ovmf` | `libvirt`, `libvirt-daemon`, `libvirt-daemon-openrc`, `libvirt-qemu`, `libvirt-client`, `qemu-system-x86_64`, `qemu-img`, `ovmf` |
| `rbd` | `libvirt-daemon-driver-storage-rbd`, `qemu-block-extra` | `libvirt-daemon-driver-storage-rbd`, `qemu-kvm-block-rbd` | `qemu-block-rbd` (libvirt's RBD backend is in `libvirt`) |
| `development` | `libvirt-dev` | `libvirt-devel` (CRB) | `libvirt-dev` |

On arm64 the QEMU package is `qemu-system-arm` (Debian, Ubuntu) or `qemu-system-aarch64` (Alpine), and there is no UEFI firmware package. No Ceph development package is ever installed.

**What the packages bring and the deployer starts:**

| | Debian, Ubuntu | RHEL family | Alpine |
| --- | --- | --- | --- |
| Daemon | `libvirtd`, socket activated | `virtqemud` and the daemons of the drivers, socket activated | `libvirtd` and `virtlogd` under OpenRC |
| Enabled and started by the deployer | `libvirtd.socket`, `libvirtd-ro.socket`, `virtlogd.socket`, `virtlockd.socket`; `libvirtd.service` enabled | the sockets of `virtqemud`, `virtstoraged`, `virtsecretd`, `virtnetworkd`, `virtnodedevd`, `virtproxyd`, `virtlogd`, `virtlockd`; `virtqemud.service` enabled | `libvirtd` and `virtlogd` in the default runlevel and started |
| TLS listener | `libvirtd-tls.socket` | `virtproxyd-tls.socket` | the token `--listen` in `LIBVIRTD_OPTS` of `/etc/conf.d/libvirtd` |
| Configuration of the daemon | `/etc/libvirt/libvirtd.conf` | `/etc/libvirt/virtproxyd.conf` | `/etc/libvirt/libvirtd.conf` |

- **The RHEL family keeps a monolithic `libvirtd`.** The deployer does not switch daemon modes: when `libvirtd.service` is enabled already, it keeps it, uses `libvirtd-tls.socket` and `libvirtd.conf`, and says `libvirt: the monolithic libvirtd is enabled; kept`.
- **A socket whose daemon already runs starts with the restart.** systemd refuses to start a socket while its service runs, so the step only enables it, and the restart starts it (see [The restart waits for a migration](#the-restart-waits-for-a-migration)). `virtlogd` and `virtlockd` are never stopped: their sockets are only warned about.
- **The `default` network** of libvirt (`virbr0`) is left alone. It is reported when the step sets the daemon up (the first apply), from its definition in `/etc/libvirt/qemu/networks/default.xml`: `libvirt: the default network (virbr0) is defined and left alone`.
- **Plain TCP** (port 16509, `libvirtd-tcp.socket`) is never enabled.

### Where a package comes from

The packages of the table are **installed only when they are missing, and never upgraded by the deployer**, on every package manager. A VM host never gets an unplanned upgrade of libvirt or QEMU, and the versions of the migration peers do not drift. To pin or move a version, name the package in `host_packages` (its entry wins).

A package of the table that is already installed **only as a dependency** of another package is marked as installed by hand: `apt-mark manual`, `dnf mark` (user-installed), or an entry in `/etc/apk/world`. Removing that other package, or an autoremove, then leaves it. The mark changes no version. On Alpine the entry is added only when `apk add -s` shows that nothing else would change (a dependency taken from a tagged repository would be replaced); otherwise a warning names what would change and the package stays as it is.

> [!NOTE]
> **On apt**, installing a package that is missing can still upgrade an installed dependency of it: that is how apt resolves a dependency. The packages of the table that are installed already are not touched.

Before the install transaction, after the repositories are written and the index is updated, **every package of the node's set is checked for a candidate**. A package without one fails that node before anything is installed, and names the repository to enable:

| Repository | Where | How |
| --- | --- | --- |
| `universe` | Ubuntu (`libvirt-daemon-driver-storage-rbd`, `libvirt-dev`) | `package <name> has no candidate: enable the universe repository (add-apt-repository universe)` |
| `CRB` | RHEL family (`libvirt-devel`) | `package <name> has no candidate: enable the CRB repository (set libvirt.enable_crb or dnf config-manager --set-enabled crb)` |
| `community` | Alpine (every package) | `package <name> has no candidate: enable the community repository (uncomment the community line of /etc/apk/repositories)` |

The deployer enables CRB itself only with `enable_crb` (below); it never enables `universe` or `community`. A package that `host_packages` names (with its own repository or a file) gets the message `package <name> has no candidate: check the repositories of the node and of host_packages`.

### CRB on the RHEL family

With `development` and `enable_crb: true` the deployer enables CRB before the install: on Rocky Linux, AlmaLinux and CentOS Stream with `dnf config-manager --set-enabled crb` (`dnf config-manager setopt crb.enabled=1` on dnf5; `dnf-plugins-core` is installed first when `config-manager` is missing), on RHEL with `subscription-manager repos --enable codeready-builder-for-rhel-<major>-<arch>-rpms`. A CRB that is enabled already is left as it is. It **records that it enabled CRB and never disables one it did not enable**; removal leaves CRB enabled.

## `/dev/kvm` and nested virtualization

The deployer does not change `/dev/kvm`. It warns after the libvirt step, and goes on:

- `libvirt: no /dev/kvm: VMs run with QEMU's emulation (TCG), much slower`: the node has neither `/dev/kvm` nor a CPU with `vmx` or `svm`. The VMs run, with emulation.
- `libvirt: no /dev/kvm although the CPU has virtualization extensions: load the kvm module (kvm_intel or kvm_amd); until then VMs run with QEMU's emulation (TCG), much slower`.
- `libvirt: /dev/kvm is 0<mode> <group>, expected 0660 kvm`: a mode other than 0660 or 0666, or a group other than `kvm`. **0660 and 0666 with the group `kvm` are accepted** (the RHEL family ships 0666).

**Nested virtualization.** A VM host that is itself a virtual machine needs the virtualization extensions of the CPU passed through by the hypervisor, or it has no `/dev/kvm` and runs the guests with emulation. Enable them on the outer hypervisor, for the VM that is the VM host. Nested guests are slower than guests on a real host; without the extensions they run with emulation and the warnings above say so.

## Live migration

### The two channels

A live migration uses **two connections**, both between the VM hosts:

| Channel | Between | Port | What it carries |
| --- | --- | --- | --- |
| **Control** | libvirtd of the source and libvirtd of the destination, peer to peer (`qemu+tls://<destination>/system`) | 16514 (TLS) | libvirt's own protocol: the negotiation, the domain definition and the control of the migration. Mutual TLS: each side checks the other's certificate against the libvirt CA |
| **Data stream** | the QEMU process of the source and the QEMU process of the destination | the range 49152-49215 (`migration.port_min` to `port_max`) | The guest's memory and device state, copied while the guest runs, and again for the pages it changed |

The firewall rules open both, from the other VM hosts only. The shared disks (RBD) are not copied.

### The qemu.conf keys

The deployer sets these keys of `/etc/libvirt/qemu.conf`:

| Key | Value | Meaning |
| --- | --- | --- |
| `migration_address` | the node's migration address | **Where the destination QEMU listens** for an incoming migration (default `0.0.0.0`) |
| `migration_host` | the node's migration address | **The address given to the source**: the host name or address under which the source reaches this destination (default: the name of the host) |
| `migration_port_min`, `migration_port_max` | `port_min`, `port_max` | The port range QEMU takes for incoming migrations |
| `migrate_tls_force` | `1` | QEMU refuses a migration without TLS |
| `migrate_tls_x509_verify` | `1` | QEMU verifies the peer's certificate |
| `migrate_tls_x509_cert_dir` | `"/etc/pki/qemu"` | The directory with QEMU's CA, certificate and key. With these three keys **the data stream is encrypted too**, not only the control channel |

`/etc/pki/qemu` is used because the AppArmor profile of libvirt on Debian lets QEMU read it. In the server configuration (`libvirtd.conf` or `virtproxyd.conf`) it sets `tls_allowed_dn_list`; on Alpine also `listen_tls = 1` and `listen_tcp = 0`.

### The migration address

The **migration address** of a VM host is the address its migration traffic uses: the destination QEMU listens on it, the peers connect to it, and it is in the host's certificate. A separate migration network keeps the large memory copies off the management and cluster network.

**The precedence, first match wins:**

1. the node's `libvirt.migration_address`;
2. the node's `libvirt.migration_interface`: the first IPv4 address of that interface;
3. the block's `migration.interface`: the first IPv4 address of that interface on the node;
4. the [address of the node in the cluster](networking-and-tuning.md#the-address-of-a-node).

**Where the deployer writes the address:**

- **qemu.conf:** `migration_address` and `migration_host`;
- **the host certificate:** an IP SAN (with the host's names and addresses and `127.0.0.1`);
- **the peers' firewall:** the other VM hosts allow the address, as a /32 (or /128), on port 16514 and on the migration ports. With `migration.cidrs` the sources are those CIDRs instead.

**The on-node check.** The address must be on the node, and `apply` checks it before it changes anything: `node [<host>]: libvirt migration_address <address> is not an address of the node (nothing was changed)`. A `migration_interface` or `migration.interface` that has no IPv4 address on the node is refused too: `node [<host>]: libvirt migration interface <interface> has no IPv4 address (nothing was changed)`.

**A host given by name.** When the cluster address of a node is a name and no other source gives an address, the apply refuses it, naming the node: `libvirt migration needs an IP address, and the cluster address of the node is the name <name>: set its cluster_address, cluster_interface or cluster_network, libvirt.migration.interface, or migration_interface or migration_address in the node's libvirt block (nothing was changed)`.

**All addresses are resolved once, before any node is prepared**, so a node prepared early has the certificate names and firewall sources of the peers prepared later. A VM host the apply cannot reach keeps its allowance on the peers: its address from the plan or from the last `apply`, or the last address the peers' records name (`libvirt: <host> not reached; its plan address <address> is kept in the peers' migration rules`).

### The libvirt CA

The VM hosts trust **a CA of their own, one per region**, not the cluster CA: libvirt trusts every certificate its CA signs, and a certificate of the cluster CA or of a [node CA](security.md#node-ca-for-nodes-that-come-up-by-themselves) must never open a connection to libvirt.

- **Files:** `certs/libvirt-ca-<region>.pem` and `certs/libvirt-ca-<region>-key.pem` next to the plan, made by the first `apply` with migration on (`<region>` is `metadata.region`). The key is stored **encrypted with the master key** when there is one, with mode 0600. The CA is valid for 10 years, and `apply` warns when less than 180 days are left. See [Security](security.md#the-libvirt-ca-per-region).
- **Your own CA:** `libvirt.migration.ca_cert_path` and `ca_key_path`, both or neither, are read like `security.pki`, and the deployer never rewrites them. A CA that cannot be loaded is an error, never a reason to make a new one.
- **No migration across regions or plans.** A VM host trusts only the VM hosts of its own region.
- **Lost local state.** A VM host keeps the CA at `/etc/pki/CA/cacert.pem`. When the apply finds that the hosts trust another CA than the one it has (the `certs/` directory was lost and it made a new one), it **refuses before any change**, so the hosts are not split into those with the old and those with a new CA. The message names the hosts and gives three ways out: restore `certs/` (and `.norca-deployer/`, for the master key) from a backup of the directory that set the hosts up; set `ca_cert_path` and `ca_key_path` to the libvirt CA of the region; or turn `migration` off and apply (which removes the TLS files the deployer wrote), then turn it on again to set them up with a new CA. A CA copy the deployer adopted (one that was already on the host with the same content) or an operator placed is never removed: before turning `migration` on again, remove `/etc/pki/CA/cacert.pem` (and `/etc/pki/qemu/ca-cert.pem`) on the host by hand, or the next apply refuses it as a file it did not write. The deployer has no libvirt CA rotation.

### Host certificates

One certificate per VM host, for server and client authentication, used by the daemon, by the host's client side and by QEMU.

| Field | Value |
| --- | --- |
| Subject | `CN=<hostname, else host>, OU=libvirt-<region>, O=<metadata.name>` |
| DNS names | the node's `hostname`, `localhost` |
| IP addresses | `host`, the address in the cluster, the migration address, `127.0.0.1` |
| Validity | 3 years, never beyond the CA |

- **It is reissued** when any copy on the node is missing or the copies differ, when the key does not belong to the certificate, when the group or mode of a key file is wrong (the daemon's keys are 0600, QEMU's are `root:<qemu group>` 0640), when the names or the migration address changed, or when 30 days or less are left. Otherwise it is kept, and a second apply writes nothing.
- **`tls_allowed_dn_list`** limits the clients to the region's VM hosts: `["O=<metadata.name>,OU=libvirt-<region>,CN=*"]`, one entry. The RDNs are in the order of the certificate's encoding, because that is the order libvirt compares. Its log shows the peer that way, for example `Peer DN is O=lab-libvirt,OU=libvirt-r1,CN=nt-r1-dc2` (Debian 12, libvirt 9.0.0, GnuTLS 3.7.9). The same DN in the order of RFC 4514 (`CN=*,OU=...,O=...`) is refused, and Rocky 9 showed the same. A host set up when the list had two entries gets the single entry with the next apply: the deployer recognizes its own earlier line.
- **`metadata.name` rules apply with migration**: it is the `O` of the DN. It may have up to 64 letters, digits, spaces, `.`, `_` and `-`, beginning with a letter or a digit, with no trailing space, so that the DN pattern matches only itself. `validate` reports it.

### Files and settings on a VM host

| Path | Content | Owner, mode |
| --- | --- | --- |
| `/etc/pki/CA/cacert.pem` | the libvirt CA of the region | root, 0644 |
| `/etc/pki/libvirt/servercert.pem`, `clientcert.pem` | the host certificate | root, 0644 |
| `/etc/pki/libvirt/private/serverkey.pem`, `clientkey.pem` | its key (the directory is 0700) | root, 0600 |
| `/etc/pki/qemu/ca-cert.pem`, `server-cert.pem`, `client-cert.pem` | the CA and the host certificate | root, 0644 |
| `/etc/pki/qemu/server-key.pem`, `client-key.pem` | the key | `root:<qemu group>` 0640 (`libvirt-qemu` on Debian and Ubuntu, `qemu` elsewhere) |
| `libvirtd.conf` or `virtproxyd.conf`, `/etc/libvirt/qemu.conf` | the keys above | the existing file, its mode kept |
| `/etc/conf.d/libvirtd` (Alpine) | the token `--listen` in `LIBVIRTD_OPTS` | the existing file |
| `/var/lib/norca-deployer/libvirt` | the record of what the deployer wrote, set, added and enabled | root, 0600 |
| `/var/lib/norca-deployer/libvirt-restart-pending` | a deferred restart (below) | root, 0600 |

On the RHEL family with SELinux the deployer restores the labels of the TLS files and of the configuration files it edits.

### How the configuration files are edited

libvirt has no drop-in directory for its configuration. The deployer manages **only its own keys**, in place:

- A key that is **absent**, only commented out, or holds **the shipped default** is set: the active line is replaced, or a line is appended under the comment `# managed by norca-deployer`.
- A key that already holds the deployer's value is left alone. A value written by an earlier apply that the plan changes (a new migration address) is replaced.
- A key with **a third value** refuses the node before any change, naming the file and the key: `<file>: <key> is set to <value>, neither the shipped default nor the deployer's; remove it or set it yourself to <wanted>`.
- A key that is set **twice** is a conflict unless every line holds the deployer's value or the shipped default: `<file>: <key> is set on lines <n>, <m> and one of them is <value>, neither the shipped default nor the deployer's; keep one line or set them all yourself to <wanted>`.
- In an option string only the token `--listen` is added; the other options stay.

### Refusals before any change

`apply` checks every node first, and nothing is changed on any node when one is refused:

- **a TLS file that is not the deployer's:** a target path of the TLS files exists, the record does not name it, and it is not what the deployer would write: `node [<host>]: <path> exists and was not written by norca-deployer; move it away or remove it (nothing was changed)`. A CA copy that holds the region's CA, and a certificate and key that belong to the region's CA and this node, are **adopted**: kept as they are, and, for the CA copies, never removed again;
- **port 16514 in use by another program:** `port 16514 is in use by another program (<program>)`. The TLS socket unit of the node's own libvirt is no conflict;
- **a systemd `libvirtd` that runs with `--listen`** (in the `ExecStart` of its unit, or in the `LIBVIRTD_ARGS` that ExecStart passes, set by `Environment=` or by an `EnvironmentFile=` of the unit and its drop-ins; a comment after the value does not count), which cannot be combined with socket activation: `node [<host>]: libvirtd runs with --listen (<file>); remove it so <tls unit> can take over, then apply again (nothing was changed)`;
- **a configuration key with a third value** or a duplicate key (above);
- **an unsupported system:** Debian 11, Ubuntu 20.04, other families, versions and architectures (above);
- **a migration address that cannot be resolved** (above).

### The restart waits for a migration

When the TLS files, the keys or the listener changed, the daemons that read them restart once: `libvirtd` (or `virtproxyd` and `virtqemud` on the modular RHEL family; on Alpine the `libvirtd` service). **Restarting does not stop running domains**: the QEMU processes are separate and are taken over again.

**The TLS socket starts with that restart.** systemd refuses to start a socket unit whose service runs, so the step only enables `libvirtd-tls.socket` (or `virtproxyd-tls.socket`). The restart then stops the service, starts the socket, and starts the service again, which takes over the socket. A TLS socket that is enabled but not active is a reason for the restart by itself, so a start that waited for a migration is done by the next apply.

**So do the daemon's own sockets**, with or without migration. A socket of the table above that is not active while its service runs (for example `libvirtd.socket` stopped by hand while `libvirtd` runs) starts the same way, in the same restart: the service stops, the socket starts, the service starts again. On the modular family that can be `virtqemud` or the daemon of a driver. An inactive socket is a reason for the restart by itself, and the restart log names it: `restarted (start libvirtd.socket libvirtd-ro.socket)`. `virtlogd` and `virtlockd` are never stopped for this, because they hold the logs and the locks of the running domains. For their sockets the step only warns: `libvirt: virtlogd.socket not active and not started: ...`.

**But it never restarts during a migration.** Before it restarts, the step asks the local daemon: `virsh list` for the active domains (running or paused, which includes the destination of an incoming migration), then for each of them `virsh domjobinfo` (a job other than `None`) and `virsh domstate --reason` (a domain `paused (migrating)` or in post-copy; `running (migrated)` is not busy, it stays on a destination after the migration ended). A defined domain that does not run, such as a template or the copy a migration leaves on its source, is not asked and never defers the restart. An active domain that cannot be asked counts as busy, unless it shut off meanwhile. When a migration runs:

- the restart is **deferred**: the step writes the marker `/var/lib/norca-deployer/libvirt-restart-pending` first, warns, and goes on with the files already in place: `libvirt: a migration runs (<domains>): the restart of <units> is deferred to the next apply`;
- when it cannot tell whether one runs (virsh does not answer and a daemon is active, or the check ran out of its 60 seconds): `libvirt: cannot determine whether a migration runs: the restart of <units> is deferred to the next apply`;
- **the next apply completes it:** it finds the marker, checks again, restarts when nothing migrates, and removes the marker. A restart that failed leaves the marker too.

Until the restart a changed certificate is not in use by the daemon; QEMU reads `/etc/pki/qemu` for each migration and is not affected. **The Norca agent is never restarted by this step.**

### Firewall

With `tuning.apply_firewall_rules`, the firewall step opens, on the selected VM hosts, from the other VM hosts only (or from `migration.cidrs`):

| Port | Protocol | Sources |
| --- | --- | --- |
| 16514 | tcp | the migration addresses of the other VM hosts (/32), or `migration.cidrs` |
| `port_min`-`port_max` (49152-49215) | tcp | the same |

They are rules of the same reconciliation as the others, so a VM host added to the plan or removed from it changes the sources of its peers in the same apply. They only **add allowances**: without `tuning.firewall.default_deny` nothing denies other sources.

### Why TLS and not SSH

A migration over SSH would need a key pair for each VM host whose public key is authorized on every other VM host, a user with access to the libvirt socket, the host keys of the peers known on every host, and a rotation of all of it. The deployer would create and distribute private keys between hosts, which it does nowhere else, and the data stream would either stay unencrypted or run through the daemons, at the cost of CPU and throughput. TLS needs a CA, a certificate per host and rotation by reissue, encrypts both the control channel and the QEMU stream, and limits trust to one CA.

## What `validate` checks

`validate` does not connect to the nodes. It reports every error of the block:

- **Keys and values:** an unknown key; a `roles` value other than `master` or `client` (`libvirt.roles: <role> must be master or client`); a `hosts` entry that is no host or hostname of the inventory (`libvirt.hosts: <host> is not a host or hostname of the inventory`) or is a Windows node.
- **Dependencies of options:** `libvirt.rbd needs libvirt.daemon`, `libvirt.migration needs libvirt.daemon`, `libvirt.enable_crb needs libvirt.development`.
- **Migration:** `metadata.name` as above; `libvirt.migration.interface: "<name>" is not an interface name`; `libvirt.migration.cidrs: "<value>" is not a CIDR or address`; `libvirt.migration: ca_cert_path and ca_key_path go together`; `port_min` and `port_max` between 1024 and 65535, `port_min` not above `port_max`, and the range overlapping neither the dynamic ports (`network.dynamic_ports`) nor a Norca port (`http`, `rpc`, `serf`, `bus`, `bus_cluster`, and `bus_leafnode` when `bus.leafnodes` is on).
- **The libvirt block of a node:** `node <host> has libvirt settings but libvirt does not select it`; `node <host>: set migration_interface or migration_address, not both`; a `migration_interface` that is no interface name; a `migration_address` that is no IP address (`node <host>: libvirt.migration_address "<value>" is not an IP address`); `nodes <a> and <b> have the same migration address <address>`.

**Warnings** (the plan stays valid; with `-o json` they are in `warnings`):

- `libvirt selects no node`;
- `libvirt: migration needs two VM hosts, the block selects fewer`;
- `libvirt: tuning.apply_firewall_rules is false: open 16514/tcp and <min>-<max>/tcp between the VM hosts yourself`;
- `libvirt: the libvirt rules allow the other VM hosts, but nothing denies other sources: 16514 and <min>-<max> are open to anyone who reaches the hosts unless tuning.firewall.default_deny is on or another firewall denies them`;
- `libvirt: on the RHEL family libvirt-devel needs the CRB repository: set enable_crb or enable it yourself`: `development` without `enable_crb`, when `host_packages` has no `dnf` block.

`validate` cannot know the systems of the nodes or what is on them; `apply` checks the system, the files and the addresses (above) before it changes anything.

## What `apply` does

**The order on each node** (the full list is in [Host packages and scripts](host-packages-and-scripts.md)):

1. `pre_install` scripts;
2. on the RHEL family with `enable_crb`, the CRB repository; then the repositories and **one install transaction with the libvirt packages merged in**, each checked for a candidate first;
3. on OpenRC, the init system made ready;
4. **the libvirt step:** the units of the daemon enabled and started, `libvirt-guests` disabled (`disable_guests_service`), with migration the TLS files, the configuration keys and the TLS listener, then the one restart (or its deferral), the default network note and the `/dev/kvm` check;
5. `post_packages` scripts: they can use a running libvirt (define a storage pool, a secret);
6. tuning, directories, the Norca binary, CNI, certificates, `norca.hcl`, **the firewall with the libvirt rules**, the service;
7. `post_install` scripts.

**Before this, once for the whole apply:** the facts of every node, the preflight of the block (above), the migration addresses of all VM hosts, the libvirt CA (loaded, or made and saved). **After every node is prepared** the deployer reads the versions of libvirt and QEMU of the selected nodes and warns when they differ: `libvirt/QEMU versions differ between the VM hosts (<host>: libvirt <x.y>, QEMU <x.y>; ...): live migration from a newer QEMU to an older one can fail`.

**A second apply** with the same plan changes nothing on the VM hosts: no package is installed (an installed package of the table is not touched), no file is written, no key is edited, no unit changes, the certificates are kept, nothing restarts, and the firewall stays as it is. A unit disabled by hand, a removed certificate or a key changed by hand back to the deployer's old value is put back by the next apply and reported.

## Removal

The migration setup is removed when the `libvirt` block is removed, `migration.enabled` turns false, or a node leaves the selection. The deployer cannot know from the plan which nodes an earlier plan prepared, so it **probes every Linux node** of the inventory for the record `/var/lib/norca-deployer/libvirt` (one file test); a node with a record gets the removal, a node without one nothing.

**Removed, by the record and only what it names:**

- the TLS listener: the TLS socket unit it enabled (disabled and stopped), or on Alpine the `--listen` token;
- the files it wrote (the certificates and keys). **An adopted CA copy is kept**: a copy that was on the node already with the content the deployer would have written is never deleted;
- its lines in the configuration files, put back to the original line or deleted if it appended them. **A line is restored only if it still reads what the deployer wrote**; a line the operator changed since stays as it is, and the apply says so: `<file>: <key> was changed since the deployer set it; left as it is` (for the token: `<file>: <key> was changed since the deployer added <token>; left as it is`). A configuration file that is gone: `<file> is missing; the lines norca-deployer set in it were not restored`;
- the firewall rules (the reconciliation drops what the plan no longer asks for).

**The files and the listener go together with the restart** of the daemons that run (a daemon unit removed by hand
does not stop the removal), and with the same rule: while a migration runs, the removal waits, with the marker. A post-copy recovery reads the certificates again, and a daemon that its socket starts needs the CA. **While a removal waits, the firewall rules are kept**, so the migration can finish; the next apply finishes the removal. The peers drop the host one apply after it is completed (one more firewall change).

**Kept:** the packages, the running daemon, `libvirt-guests` as it is (disabled), CRB if the deployer enabled it, and every domain, pool and secret. Uninstalling libvirt from a host with running VMs would kill them, and the deployer cannot know whether the driver has drained the host: that is yours (a script).

**A node that is decommissioned** gets the same removal before the deployer removes `/var/lib/norca-deployer` (the record is there). With **running domains** on it, the deployer keeps the files, only disables the TLS unit, and prints an order to follow: `libvirt: domains are running on <host> (or virsh did not answer); after they are stopped or migrated, stop <units>, restart <daemons>, then remove these files: <files>`. Without running domains it stops the listener, removes the files and restarts the daemons that run.

## Limits

- **Inventory nodes only.** The machines of the node scaling operator are not covered.
- **One block per plan,** one group of VM hosts: migration only within the region and the block.
- **No Ceph library and no Ceph test.** Only the packages (`rbd`) are installed and tested for their presence and for the RBD pool type being supported (`virsh pool-capabilities`); a real RBD pool needs a Ceph cluster, which the test lab does not have yet.
- **No libvirt uninstall.** The packages and the daemon stay when the block is removed.
- **No CA rotation** for the libvirt CA, as for the cluster CA.
- **No Windows** and no tested arm64, Fedora or CentOS Stream.
- **libvirt and QEMU versions** of the hosts should be the same: the deployer only warns.

See also: [Host packages and scripts](host-packages-and-scripts.md), [Supported systems](supported-platforms.md), [Security](security.md), [Networking and tuning](networking-and-tuning.md) for the firewall.
