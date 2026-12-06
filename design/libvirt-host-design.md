# Norca Deployer – libvirt on the Hosts (the `libvirt` block)

> **Status:** Design, decided 2026-12-05 (section 12); nothing of it implemented  
> **Component:** `norca-deployer` (plan model `pkg/plan`, a new driver `internal/platform/libvirt`, engine `prepareNode`, PKI `internal/engine/pki.go`, firewall `internal/platform/firewall`)  
> **Language:** English  
> **Written:** 2026-12-05, on branch `feat/libvirt-host` from main `277f448`  
> **Decided on 2026-12-05 (maintainer):** a dedicated `libvirt` block in the plan (approach A); the deployer knows the packages and the services per OS family from an internal table; no Ceph library in Norca or in the deployer (RBD through libvirt and qemu); live migration over TLS with certificates of the deployer's PKI is part of the first version. The open questions and four points of an independent builder read were decided the same day (section 12).  
> **Related:** [host-platform-abstraction-plan.md](host-platform-abstraction-plan.md) (families, drivers, steps), [norca-deployer-design.md](norca-deployer-design.md) 13b (host packages), `doc/host-packages-and-scripts.md`, `doc/security.md`, `doc/supported-platforms.md`

This document is a work order for an engineer or an agent who has not seen the discussion behind it. It says why the deployer prepares libvirt on the hosts, what the block looks like, what each OS family needs (checked in containers on 2026-12-05, section 4), what `validate` and `apply` do and in which order, and how live migration is secured. **Verify each code reference before building on it**; statements marked *(verify)* were not checked on a real host.

Paths: `D:` is the deployer (`E:\orchestrate\norca-deployer`), `N:` is Norca (`E:\orchestrate\norca`), `L:` is the lab (`E:\orchestrate\norca-lab`).

---

## 1. Intent and why

Norca will get a **built-in VM task driver** ("norca vm driver"): part of Norca itself, not an external task driver plugin, and switchable off, so that a cluster that runs VMs through an external plugin keeps its setup unchanged. The driver talks to libvirt through `libvirt.org/go/libvirt`, the cgo binding of the libvirt C library.

A host that runs such VMs needs, before the agent can use the driver:

- the libvirt client library (`libvirt.so.0`), because the Norca binary links it (or loads it, section 1.1);
- a libvirt daemon with the QEMU driver, and QEMU with KVM;
- for disks in Ceph: libvirt's RBD storage backend (pools of RBD images: create, clone from a base image, resize, delete; a libvirt secret of usage type `ceph`) and QEMU's RBD block driver, which opens the images. Persistent volumes may also come from a Ceph CSI plugin through Norca's CSI support. **Neither Norca nor the deployer links a Ceph library**; the hosts never need `librbd-dev`;
- for live migration between VM hosts: the daemons reachable over TLS with certificates the hosts trust, QEMU's migration stream encrypted, and the ports open between the VM hosts.

The deployer prepares this now. **Configuring the driver in `norca.hcl` is out of scope**: it comes with the driver.

### 1.1 Dependency on the Norca driver design

The binding can be built with the `libvirt_dlopen` build tag: `libvirt.so.0` is then loaded at run time, and a Norca binary runs on hosts without libvirt (the driver reports itself unavailable there). Without the tag the binary links `libvirt.so.0` dynamically and **every** Linux node that runs that binary needs the library, VM host or not. **Decided (Q1): the driver uses `libvirt_dlopen`.** Only the VM hosts need the library, and the block installs it on the nodes it selects; nodes outside the selection run the same Norca binary without libvirt.

---

## 2. Goals and non-goals

**Goals.**

- One block, `libvirt`, that names the VM hosts (by `roles` and `hosts`, as the rest of the plan does) and the features they need: the daemon, RBD, development headers, live migration.
- The deployer chooses the packages, the services and the files per OS family from an internal table (section 4). The operator does not list libvirt packages in `host_packages`.
- An unsupported host (family, version, init system, architecture) is refused **before anything changes**: `validate` warns where it cannot know (it does not connect), `apply` refuses, as for `host_packages`. A package that has no candidate fails **that node** inside its install step, before the install transaction: **nothing of libvirt is installed when a package is missing** (section 6.2).
- Live migration over `qemu+tls://` with certificates of a CA the deployer manages, the QEMU migration stream encrypted with TLS, firewall rules between the VM hosts only.
- Idempotent: a second `apply` changes nothing and restarts nothing.

**Non-goals.**

- The VM driver, its configuration in `norca.hcl`, the domain XML, storage pools, the Ceph secret, networks of VMs: the driver's.
- A Ceph cluster, Ceph client keys, `/etc/ceph`: not installed or written by the deployer (section 9.4).
- SSH transport between the libvirt daemons (section 7.6 says why).
- Uninstalling libvirt (section 8).
- Windows hosts; Fedora and CentOS Stream as tested targets (section 4.5).
- Scaled machines of the node scaling operator (decided, Q9: inventory nodes only).
- Migration across regions or plans: Norca allocations do not cross regions, so each region has its own libvirt CA and its VM hosts trust only each other (section 7.2).
- Compatibility with earlier plans: there are no released versions.

---

## 3. The plan

### 3.1 Syntax

A top-level block beside `host_packages`, `consul` and `tuning`:

```yaml
libvirt:
  roles: [client]                 # master | client; default [client]
  hosts: [vm-01, vm-02, vm-03]    # host or hostname; empty = all nodes of the roles
  daemon: true                    # libvirt daemon, QEMU/KVM (default true)
  rbd: true                       # libvirt RBD storage backend + QEMU RBD block driver
  development: false              # libvirt headers (libvirt-dev / libvirt-devel)
  enable_crb: false               # RHEL family: enable the CRB repository for development
  disable_guests_service: true    # libvirt-guests off (default true; section 6.4)
  migration:
    enabled: true                 # TLS listener, certificates, firewall (needs daemon)
    interface: ""                 # interface of the migration traffic; default: the cluster address
    port_min: 49152               # QEMU's incoming migration ports
    port_max: 49215
    cidrs: []                     # sources of 16514 and the ports; default: the other VM hosts
```

Conventions it follows (`pkg/plan`):

- **Presence turns it on.** No block: the deployer does nothing for libvirt (and removes its own TLS listener, certificates and rules from nodes it gave them earlier, section 8). There is no `enabled` key at the top, as `host_packages` has none; `migration.enabled` exists because `migration: {}` would otherwise be ambiguous, like `consul.dns_forwarding.enabled`.
- **`roles` and `hosts`** select nodes as in `host_packages` (`AppliesTo` in `pkg/plan/hostpackages.go`). The default role is `client`, as for `tuning.firewall.extra_ports`: VMs run on clients. A master that runs a client too is selected by `client`, as the firewall does it for `extra_ports` (`internal/engine/firewall.go`).
- **The library is always installed** on the selected nodes; there is no key for it (the driver loads it with `libvirt_dlopen`, section 1.1).
- `rbd`, `development` and `migration` default to off; `daemon` defaults to on (a VM host without a daemon is not a VM host). `daemon: false` with `development: true` is a build host.
- Every key is checked as `host_packages` checks its keys: an unknown key is an error of the plan with its line.

**One `libvirt` block per plan** (decided, Q7). A host whose migration traffic goes elsewhere than the block says overrides it on the node (3.2). A list of blocks (groups with other options) stays a later addition that keeps this form valid: a host would belong to one group only, and migration would stay within a group.

### 3.2 Per-node override of the migration address

The inventory carries per-node settings as fields and small blocks of the node (`cluster_address`, `host_facts`, `client_settings`, `path_overrides` in `NodeConfig`, `pkg/plan/types.go`). The override follows `host_facts`: an optional block `libvirt` on the node, every key optional, set only where the node differs:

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

- `migration_interface` and `migration_address` override `libvirt.migration.interface` (and the cluster address default) for that node; at most one of the two (both: error of `validate`).
- `migration_address` is an IP address; it must be on the node (checked by `apply`, 6.1).
- The block on a node that the top-level `libvirt` block does not select is an error of `validate` ("node vm-05 has libvirt settings but libvirt does not select it"), so a forgotten `hosts` entry does not pass silently.
- Precedence: node `migration_address` > node `migration_interface` > block `migration.interface` > the cluster address.

### 3.4 Example: three VM hosts on Debian and Rocky, migration on a storage network

```yaml
tuning:
  apply_firewall_rules: true
  firewall:
    cluster_cidrs: [10.20.0.0/16]

libvirt:
  hosts: [vm-01, vm-02, vm-03]
  rbd: true
  migration:
    enabled: true
    interface: ens5               # the 25G storage network
```

### 3.5 Interaction with `host_packages`

The libvirt packages join the **install transaction of `host_packages`** of the node's package manager (one transaction, as `doc/host-packages-and-scripts.md` says). When `host_packages.<manager>.install` names a package of the table, the entry of `host_packages` wins (its `version`, `hold`, `repository`, `file`); the block adds only the names `host_packages` does not have. So an operator who wants libvirt from another repository (a newer QEMU) writes the repository and the packages in `host_packages` and keeps the block for the rest.

---

## 4. What each family needs (verified 2026-12-05)

Checked in containers on 2026-12-05: `apt-cache policy`/`show` and `apt-get download` + `dpkg-deb -c`/`-e` (Debian 11, 12, 13; Ubuntu 22.04, 24.04), `dnf repoquery` with and without `crb`, `dnf download` + `rpm -qlp`/`--scripts` (Rocky Linux 9.9, AlmaLinux 9.9, Rocky Linux 10.3, AlmaLinux 10.3), `apk search`/`info -R`/`fetch`/`--who-owns` (Alpine 3.22, 3.23). All amd64. Scripts and outputs were kept in the scratchpad of the session, not in the repository.

### 4.1 Packages per option

| Option | Debian 12, 13 / Ubuntu 22.04, 24.04 (apt; Debian 11 refused, Q6) | RHEL 9, 10 / Rocky / Alma (dnf) | Alpine 3.22+ (apk) |
| --- | --- | --- | --- |
| library (always) | `libvirt0` (main) | `libvirt-libs` (AppStream) | `libvirt-libs` (community) |
| `daemon` | `libvirt-daemon-system`, `qemu-system-x86`, `qemu-utils`; Debian 13 also `libvirt-daemon-lock` *(verify whether it is pulled anyway)* (main) | `libvirt-daemon-driver-qemu`, `libvirt-daemon-driver-storage-core`, `libvirt-daemon-driver-secret`, `libvirt-daemon-driver-network`, `libvirt-daemon-driver-nodedev`, `libvirt-daemon-proxy`, `libvirt-daemon-log`, `libvirt-daemon-lock`, `libvirt-daemon-common`, `libvirt-client`, `qemu-kvm-core`, `qemu-img` (AppStream) | `libvirt`, `libvirt-daemon`, `libvirt-daemon-openrc`, `libvirt-qemu`, `libvirt-client`, `qemu-system-x86_64`, `qemu-img` (community) |
| `rbd` | `libvirt-daemon-driver-storage-rbd`, `qemu-block-extra` (Debian: main; **Ubuntu: the libvirt one is in universe**, `qemu-block-extra` in main) | `libvirt-daemon-driver-storage-rbd`, `qemu-kvm-block-rbd` (AppStream) | `qemu-block-rbd` (community); the libvirt RBD backend is in `libvirt` (daemon set) |
| `development` | `libvirt-dev` (Debian: main; **Ubuntu: universe**) | `libvirt-devel` (**CRB**) | `libvirt-dev` (community) |

Verified versions (candidates on 2026-12-05):

| System | libvirt | QEMU | Ceph libs pulled by `rbd` |
| --- | --- | --- | --- |
| Debian 11 | 7.0.0-3+deb11u4 | 5.2 | librbd1 14.2.21 |
| Debian 12 | 9.0.0-4+deb12u2 | 7.2 | librbd1 16.2.15 |
| Debian 13 | 11.3.0-3+deb13u3 | 10.0.13 | librbd1 18.2.7 |
| Ubuntu 22.04 | 8.0.0-1ubuntu7.21 | 6.2 | librbd1 17.2.9 |
| Ubuntu 24.04 | 10.0.0-2ubuntu8.20 | 8.2.2 | librbd1 19.2.3 |
| Rocky / Alma 9.9 | 11.10.0-19.el9_9 | 10.1.0 | librbd1 16.2.4 |
| Rocky / Alma 10.3 | 12.5.0-4.1.el10_3 | 10.1.0 | librbd1 18.2.1 |
| Alpine 3.22 / 3.23 | 11.3.0 / 11.10.0 | 10.0.0 / 10.1.5 | librbd19 19.2.3 (pulled by `libvirt` always) |

Why these sets:

- **Debian/Ubuntu:** the deployer installs with `--no-install-recommends`. `libvirt-daemon` only *recommends* `qemu-kvm | qemu-system`, and `qemu-system-x86` only recommends `qemu-utils` and `qemu-block-extra`, so all are named. `qemu-system-x86` provides `qemu-kvm` (there is no real `qemu-kvm` package). `libvirt-daemon-system` depends on `libvirt-daemon-config-network`, which defines libvirt's `default` NAT network (`virbr0`, section 6.4).
- **RHEL family:** the meta package `libvirt-daemon-kvm` pulls `qemu-kvm`, which pulls display, audio, USB and documentation subpackages; the individual drivers and `qemu-kvm-core` (`/usr/libexec/qemu-kvm`) are enough. `libvirt-daemon-config-network` is **not** installed (no `default` network).
- **Alpine:** the libvirt RBD backend (`/usr/lib/libvirt/storage-backend/libvirt_storage_backend_rbd.so`) is owned by the package `libvirt`, which depends on `librbd19` and `librados19`, so every Alpine VM host gets the Ceph client libraries; `rbd` adds only QEMU's block driver. `libvirt-qemu` does not pull QEMU: `qemu-system-x86_64` is named.
- **Not used:** `librbd-dev`/`librbd-devel`/`ceph-dev` (never), `ceph-common` (the CLI; not needed by libvirt or QEMU).
- **UEFI firmware** is part of `daemon` on amd64 (decided, Q5): `ovmf` on Debian, Ubuntu and Alpine, `edk2-ovmf` on the RHEL family (AppStream), all verified present on 2026-12-05. Most current cloud images boot with UEFI.

Files that prove the drivers (from the package lists):

| | Debian / Ubuntu | RHEL family | Alpine |
| --- | --- | --- | --- |
| libvirt RBD backend | `/usr/lib/x86_64-linux-gnu/libvirt/storage-backend/libvirt_storage_backend_rbd.so` | `/usr/lib64/libvirt/storage-backend/libvirt_storage_backend_rbd.so` | `/usr/lib/libvirt/storage-backend/libvirt_storage_backend_rbd.so` |
| QEMU RBD block driver | `/usr/lib/x86_64-linux-gnu/qemu/block-rbd.so` | `/usr/lib64/qemu-kvm/block-rbd.so` | `/usr/lib/qemu/block-rbd.so` |
| QEMU binary | `/usr/bin/qemu-system-x86_64` | `/usr/libexec/qemu-kvm` | `/usr/bin/qemu-system-x86_64` |
| User of QEMU processes | `libvirt-qemu` (made by the postinst) | `qemu`, uid 107, in group `kvm` (gid 36) (scriptlet of `qemu-kvm-common`) | `qemu` (uid 36), in group `kvm` (gid 34) |

### 4.2 Daemons and units

Debian and Ubuntu ship the **monolithic** `libvirtd` (also Debian 13: no `virtqemud` binary is packaged, checked with `apt-file`). The RHEL family ships the **modular** daemons and enables them by preset. Alpine ships both as OpenRC scripts.

| | Debian 11, 12 / Ubuntu 22.04, 24.04 | Debian 13 | RHEL 9, 10 family | Alpine |
| --- | --- | --- | --- | --- |
| Daemon | `libvirtd` (socket activated, `--timeout 120`) | same | `virtqemud` + `virtstoraged`, `virtsecretd`, `virtnetworkd`, `virtnodedevd`, `virtproxyd` (socket activated) | `libvirtd` (OpenRC, `need virtlogd`, `use virtlockd`) |
| Units in package | `libvirt-daemon-system` | `libvirt-daemon` (`libvirtd*`), `libvirt-daemon-log` (`virtlogd*`), `libvirt-daemon-lock` (`virtlockd*`), `libvirt-daemon-common` (`libvirt-guests`) | one package per daemon (`libvirt-daemon-driver-qemu`: `virtqemud*`, …, `libvirt-daemon-proxy`: `virtproxyd*`) | `libvirt-daemon-openrc`: `/etc/init.d/libvirtd`, `virtlogd`, `virtlockd`, `virtqemud`, `virtproxyd`, … |
| Enabled by the package | postinst (`deb-systemd-helper enable`): `libvirtd.service`, `libvirtd.socket`, `-ro`, `-admin`, `virtlogd.*`, `virtlockd.*`, `libvirt-guests.service`, and started | `%post`: `systemctl preset` per unit; the distribution preset enables `virtqemud.service`, `virtqemud{,-ro,-admin}.socket`, `virtproxyd{,-ro,-admin}.socket`, the sockets of `virtstoraged`, `virtsecretd`, `virtnetworkd`, `virtnodedevd`, `virtinterfaced`, `virtnwfilterd`, `virtlogd`, `virtlockd`. **Enabled, not started.** | nothing (OpenRC) |
| What the deployer ensures (`daemon`) | enabled and active: `libvirtd.socket`, `libvirtd-ro.socket`, `virtlogd.socket`, `virtlockd.socket`; `libvirtd.service` enabled (it starts at boot for autostarted domains, then exits when idle) | | enabled and active: the sockets above; `virtqemud.service` enabled | `libvirtd`, `virtlogd` in runlevel `default`, started |
| TLS listener (`migration`) | `libvirtd-tls.socket` (`ListenStream=16514`, `BindsTo=libvirtd.socket`) | same | `virtproxyd-tls.socket` (`ListenStream=16514`, `Conflicts=libvirtd-tls.socket`) | the token `--listen` added to `LIBVIRTD_OPTS` in `/etc/conf.d/libvirtd` (other options kept, 7.3); `listen_tls` on (libvirt's default with `--listen`) *(verify on a host)* |
| Server config with TLS keys | `/etc/libvirt/libvirtd.conf` | same | `/etc/libvirt/virtproxyd.conf` | `/etc/libvirt/libvirtd.conf` |
| `libvirt-guests` | `libvirt-guests.service`, enabled by the package | same | `libvirt-guests.service`, not in the preset | `/etc/init.d/libvirt-guests`, not added |

Notes:

- With systemd socket activation, `--listen` is not used: the TLS socket unit is the listener and `listen_tls` is ignored. Only on Alpine (no socket activation) `--listen` turns the listeners on.
- On the RHEL family the deployer **does not switch daemon modes**: when `libvirtd.service` is enabled already (an operator chose the monolithic daemon), it keeps it and uses `libvirtd-tls.socket` and `libvirtd.conf`, and says so.
- Alpine's choice of the monolithic `libvirtd` follows its OpenRC script set and conf.d; modular daemons under OpenRC are possible but not proposed *(verify that `libvirtd` with `--listen` serves `qemu+tls://` on Alpine)*.

### 4.3 Repositories

- **Debian:** every package is in `main`.
- **Ubuntu:** `libvirt-daemon-driver-storage-rbd` and `libvirt-dev` are in **universe** (verified on 22.04 and 24.04). Universe is enabled on standard Ubuntu installs and images; when `apt-cache policy` shows no candidate after the index update, the node's install step fails before its transaction: "enable the universe component (`add-apt-repository universe`)". The deployer does not enable it.
- **RHEL family:** everything in AppStream, except `libvirt-devel` in **CRB**. CRB is disabled in the Rocky Linux 9 and 10 and AlmaLinux 9 images, and **enabled in the AlmaLinux 10 image** (verified with `dnf repolist --enabled`). Enabling it (section 6.3): Rocky and Alma `dnf config-manager --set-enabled crb` (needs `dnf-plugins-core`; verified on Rocky 9 and 10, both dnf 4.14 / 4.20); RHEL `subscription-manager repos --enable codeready-builder-for-rhel-<9|10>-<arch>-rpms` *(not verifiable without a subscription)*; CentOS Stream `crb` like Rocky *(verify)*.
- **Alpine:** everything in **community** (verified on 3.22 and 3.23). The Alpine images have it enabled; on a node without it the install step fails before its transaction, naming the line to add.

### 4.4 TLS file locations (from the shipped configuration files and `libvirt.so.0`)

| Purpose | Path | Verified by |
| --- | --- | --- |
| CA of the daemon and the client | `/etc/pki/CA/cacert.pem` | `ca_file` comment in `libvirtd.conf` / `virtproxyd.conf` (all families); string in `libvirt.so.0` |
| Server certificate / key | `/etc/pki/libvirt/servercert.pem`, `/etc/pki/libvirt/private/serverkey.pem` | `cert_file`, `key_file` comments (all families) |
| Client certificate / key (root) | `/etc/pki/libvirt/clientcert.pem`, `/etc/pki/libvirt/private/clientkey.pem` | strings `clientcert.pem`, `clientkey.pem`, `/etc/pki/libvirt/private` in `libvirt.so.0` (Rocky 9) |
| QEMU's TLS (migration stream) | directory `/etc/pki/qemu`: `ca-cert.pem`, `server-cert.pem`, `server-key.pem`, `client-cert.pem`, `client-key.pem` | `default_tls_x509_cert_dir` and its comment in `qemu.conf` (all families) |
| Migration settings | `/etc/libvirt/qemu.conf`: `migrate_tls_x509_cert_dir` (default `/etc/pki/libvirt-migrate`, falling back to the default dir), `migrate_tls_x509_verify`, `migrate_tls_force`, `migration_address`, `migration_host`, `migration_port_min` / `_max` (default 49152–49215) | `qemu.conf` of all families |
| TLS port | 16514 (`tls_port`, the `-tls.socket` units) | all families |

The QEMU certificates go to **`/etc/pki/qemu`**, not `/etc/pki/libvirt-migrate`: the AppArmor abstraction `libvirt-qemu` of Debian 12 allows QEMU to read `/etc/pki/qemu/**`, `/etc/pki/CA/*` and `/etc/pki/libvirt/**`, and not `/etc/pki/libvirt-migrate` (verified in the package). `migrate_tls_x509_cert_dir` is set to `/etc/pki/qemu` explicitly. SELinux on the RHEL family: section 9.3.

### 4.5 Other systems

- **Fedora, CentOS Stream:** detected as the RHEL family (`doc/supported-platforms.md`). The RHEL table is used; `apply` prints "libvirt: Fedora/CentOS Stream are not tested". Expected differences *(not tested)*: Fedora has no CRB (`libvirt-devel` is in the main repositories; `enable_crb` does nothing there), CentOS Stream has `crb` as Rocky has.
- **Windows:** not supported (there is no libvirt host for Windows in scope). A Windows node named in `libvirt.hosts` is an error of `validate`; a Windows node selected only by `roles` is skipped with one line in `apply`.
- **arm64:** the table above is amd64. The arm64 names *(not verified)*: Debian/Ubuntu `qemu-system-arm` (provides `qemu-system-aarch64`), RHEL `qemu-kvm-core` (same name), Alpine `qemu-system-aarch64`. `apply` accepts arm64 with a warning "not tested" until a container check confirms them (section 11).
- **Minimum versions for the block** (decided, Q6): Debian 12+, Ubuntu 22.04+, RHEL 9+, Alpine 3.22+. Debian 11 and Ubuntu 20.04 stay supported by the deployer but are refused for `libvirt`, before anything changes, with the reason: Debian 11's libvirt 7.0 / QEMU 5.2 files could not be read (`apt-get download` from `bullseye-security` returned 404 on 2026-12-05), and Ubuntu 20.04 was not checked.

---

## 5. What `validate` does

`validate` does not connect to the nodes. It checks:

1. The keys and their types (unknown key: error with its line). `roles` values are `master` or `client`; every `hosts` entry is a host or hostname of the inventory.
2. **Selection:** at least one Linux node is selected; none is a warning ("libvirt selects no node"). A Windows node named in `hosts`: error.
3. **Dependencies of options:** `rbd` or `migration.enabled` with `daemon: false`: error. `enable_crb` without `development`: error.
4. **Per-node overrides (3.2):** `libvirt` on a node the block does not select: error. `migration_interface` and `migration_address` both set: error. `migration_address` not an IP address: error. Two VM hosts with the same migration address: error.
5. **Migration:** fewer than two selected nodes: warning. `port_min`/`port_max` in 1024–65535, `port_min <= port_max`, not overlapping the Norca ports, the bus ports and `network.dynamic_ports` (default 20000–32000): error. `cidrs` are CIDRs or addresses. `interface` is a valid interface name. `tuning.apply_firewall_rules: false`: warning "open 16514/tcp and <min>-<max>/tcp between the VM hosts yourself". `tuning.firewall.default_deny` off: warning "the libvirt rules allow the other VM hosts, but nothing denies other sources: 16514 and <min>-<max> are open to anyone who reaches the hosts unless default_deny is on or another firewall denies them".
6. **Families it cannot know:** none of the checks of section 4 can be made without the facts; `validate` says nothing more about them (the deployer has no static family per node). With `development: true` on a plan whose `host_packages` has a `dnf` block or no block at all it warns once: "on the RHEL family libvirt-devel needs the CRB repository: set enable_crb or enable it yourself".
7. **The library:** nothing to check: the driver loads it with `libvirt_dlopen` (Q1), so only the selected nodes need it.

With `-o json` the warnings are in `warnings`, as today.

---

## 6. What `apply` does

### 6.1 Preflight (before any node changes)

The preflight checks **static facts only**: what the facts of the node (`internal/host`) and a few reads tell without touching the package manager's index. After the facts of every node are read, for every selected node:

| Check | Result |
| --- | --- |
| Family is debian, rhel or alpine; init is systemd (debian, rhel) or OpenRC (alpine); package manager is not `none` | otherwise refuse: "libvirt: <family>/<init> is not supported" |
| Version is supported for the block: Debian 12+, Ubuntu 22.04+, RHEL 9+, Alpine 3.22+ (4.5) | refuse with the reason |
| Architecture amd64 | arm64: warning "not tested"; other: refuse |
| `/dev/kvm` is a character device, or the CPU flags `vmx`/`svm` exist | **warning only**: "no /dev/kvm: VMs run with QEMU's emulation (TCG), much slower" |
| `migration`: the files of section 4.4 exist and were not written by the deployer (no record, content differs) | refuse: "<path> exists and is not the deployer's; remove it or set migration.enabled: false" |
| `migration`: the TLS port 16514 is used by another listener than the libvirt units (`ss -ltn`) | refuse |
| `migration`: the migration address resolves (3.2: the node's `migration_address` is on the node, or its interface exists and has an IPv4 address) | refuse otherwise |
| the configuration keys of 7.3 hold the deployer's value, the shipped default or are absent (only where the file exists already) | refuse naming the file and the key (7.3) |

Nothing is changed when any node is refused here, as for `host_packages`.

**Not in the preflight: whether every package has a candidate.** That needs the node's repositories written, CRB enabled and the index updated, which are changes. It runs inside the node's install step (6.2).

### 6.1a Migration addresses before the parallel prepare

After the preflight and **before the nodes are prepared in parallel**, the deployer resolves the migration address of every selected VM host (3.2 precedence; an interface is read on the node) and keeps the list. Each node's certificate SANs (7.2) and firewall sources (7.4) come from this list, so a node prepared early does not miss a peer prepared later, and every apply sees the same set.

### 6.2 Order on each node

The order of `prepareNode` (`D: internal/engine/runner.go`, documented in `doc/host-packages-and-scripts.md`) gains one step and grows two:

1. `pre_install` scripts
2. Repositories and package installation, **one transaction, with the libvirt packages of the node's family merged in** (section 3.5). Within the step: the repositories are written, on RHEL with `enable_crb` CRB is enabled (6.3), the index is updated; then **every package of the node's set is checked for a candidate** (`apt-cache policy`, `dnf repoquery`, `apk search -x`; a package `host_packages` gives as a file needs none); a missing one **fails this node before the transaction**, naming the package and its repository (Ubuntu universe, RHEL/Rocky/Alma CRB, Alpine community). So nothing of libvirt is installed when a package is missing; the repositories written so far stay, as for any failure of the step today
3. On OpenRC: the init system made ready (existing step)
4. **libvirt** (new, section 6.4): files, configuration, services, the `/dev/kvm` group check
5. `post_packages` scripts — they can now use a running libvirt (define a storage pool, a secret)
6. Tuning, directories, Norca binary, CNI, certificates, `norca.hcl`, **firewall** (with the libvirt rules, section 7.4), service
7. `post_install` scripts

The libvirt step never restarts the Norca agent. A new or changed libvirt does not need an agent restart for the deployer's sake; the driver fingerprints libvirt periodically and notices it appearing on a running agent (decided, Q2).

After all nodes are done, the deployer compares the versions of libvirt and QEMU of the selected nodes (`libvirtd --version` or `virtqemud --version`; `/usr/libexec/qemu-kvm --version` or `qemu-system-x86_64 --version`) and **warns when they differ** in major.minor with `migration.enabled`: migration from a newer QEMU to an older one can fail, and so can one between machine types the older one lacks.

### 6.3 CRB on the RHEL family (`enable_crb: true`)

Before the install transaction, when CRB is not enabled already: on Rocky, Alma and CentOS Stream `dnf config-manager --set-enabled crb` (installing `dnf-plugins-core` first on dnf 4 when `config-manager` is missing; on dnf5 `dnf config-manager setopt crb.enabled=1` *(verify the dnf5 syntax)*); on RHEL `subscription-manager repos --enable codeready-builder-for-rhel-<major>-<arch>-rpms`. The deployer records that it enabled CRB; it never disables a CRB it did not enable.

This is an option of the block, not of `host_packages.dnf`: `host_packages.dnf.repositories` writes new `.repo` files with a key from the plan and cannot switch on a repository the system already has. An operator who prefers to do it himself sets `enable_crb: false` and uses a `pre_install` script.

### 6.4 The libvirt step

With `daemon`:

1. Units/services of section 4.2 enabled and started when they are not (`systemctl enable <sockets>`, each inactive socket started when its service does not run, `systemctl enable libvirtd.service` or `virtqemud.service`; OpenRC `rc-update add libvirtd default`, `rc-service libvirtd start`). On the RHEL family this is what starts the daemons the first time: the packages only enable them by preset. A socket whose service runs is refused by systemd ("Socket service libvirtd.service already active, refusing", found by hand on nt-r1-dc2, 2026-12-06), so it starts inside the guarded restart like the TLS socket (R14): the service stopped, the socket started, the service started; an inactive socket is a restart reason by itself, and it joins the restart of the migration part or the removal when there is one. `virtlogd` and `virtlockd` are never stopped (they hold the logs and locks of the running domains): an inactive socket of theirs is only warned about.
2. **`libvirt-guests` disabled** (`disable_guests_service: true`, the default): it suspends or shuts down running domains at host shutdown and resumes them at boot, while Norca will have rescheduled the allocations elsewhere: the same VM would run twice. Disabled with `systemctl disable libvirt-guests.service` (Debian/Ubuntu enable it), left disabled on RHEL and Alpine (decided, Q4).
3. The `default` network of Debian/Ubuntu (`virbr0`, 192.168.122.0/24, autostarted) is **left alone** and reported once: it does not collide with Norca's networks by default, and the driver decides which networks VMs use (decided, Q3).
4. `/dev/kvm` when present: group `kvm`, mode 0660 *(verify the udev rules per family)*; a wrong mode is a warning, not changed.

With `migration.enabled` (section 7): certificates and keys written, the configuration keys of section 7.3 set, the TLS listener enabled, the daemon restarted when its configuration changed. On systemd the TLS socket starts inside that restart (the service stopped, the socket started, the service started; systemd refuses to start a socket whose service is active), and an enabled but inactive TLS socket is a reason to restart by itself (ruling R14, lab run 20261206-015937). **Restarting libvirtd or virtqemud does not stop running domains** (QEMU processes are separate and are reattached); this is why the step may restart them on a host with VMs. *(verify on each family in the lab, with a running domain)*.

**No restart during a migration** (decided). Before it restarts a libvirt daemon (a configuration or certificate change), the step asks whether a migration runs on the host, through the local socket:

- `virsh -c qemu:///system list --name`, which lists only the active (running and paused) domains, then for each of them `virsh domjobinfo <domain>`: a job type other than `None` (`Unbounded`, an outgoing migration or another job of the domain) counts as running. A shut-off domain takes part in no migration and is not asked. A domain whose `domjobinfo` fails counts as running, unless `virsh domstate` then answers `shut off` (it stopped between the list and the query);
- `virsh domstate --reason <domain>`: a domain paused or running with the reason `migrating` is the destination of an incoming migration *(verify the exact reason strings on each family)*.

When one runs, the step **defers the restart**: it writes the marker `/var/lib/norca-deployer/libvirt-restart-pending` (like the agent's `restart-pending`, `D: internal/engine/runner.go`), prints a warning naming the domains, and goes on; the files are already in place. The next apply finds the marker, checks again and restarts when nothing migrates, then removes the marker. It never aborts a migration. Until the restart, a changed certificate or key is not in use by the daemon; QEMU's own TLS reads `/etc/pki/qemu` per migration and is not affected.

Each action checks the state first and does nothing when it is as wanted (section 10).

---

## 7. Live migration

### 7.1 Model

- The driver migrates **peer to peer, managed by libvirt** (`VIR_MIGRATE_PEER2PEER | VIR_MIGRATE_LIVE | VIR_MIGRATE_TLS`): the source daemon opens `qemu+tls://<destination>/system` itself, as root, with the client certificate of the host. This is the driver's choice; the deployer prepares both ends so that it works.
- The **control channel** is libvirt RPC over TLS on 16514, mutual: the daemon checks the client's certificate against its CA and `tls_allowed_dn_list`; the client checks the server's certificate and that its name matches the host of the URI.
- The **data stream** is QEMU's own migration connection from the source QEMU to the destination QEMU on a port of `migration_port_min`–`max`, encrypted by QEMU's TLS with the certificates of `/etc/pki/qemu` (`VIR_MIGRATE_TLS`); `migrate_tls_force = 1` refuses a migration without TLS.
- Disks are shared (RBD), so nothing copies storage. Migration with non-shared storage (NBD) is out of scope.

### 7.2 PKI

The deployer already has a CA (`internal/engine/pki.go`: `security.pki.ca_cert_path`/`ca_key_path`, or `certs/norca-ca.pem` made by the first apply; the key stored encrypted with the master key; node certificates 3 years, never beyond the CA, re-issued below 30 days; see `doc/security.md`).

**Decided (Q8 and the builder read): a separate libvirt CA per region**, named like the node CA of a region (`certs/node-ca-<region>.pem`, `internal/engine/pki.go`): `certs/libvirt-ca-<region>.pem` and `certs/libvirt-ca-<region>-key.pem`, `<region>` being `metadata.region`. The key is stored encrypted with the master key when there is one (as the cluster CA key), mode 0600; a configured pair in `libvirt.migration.ca_cert_path`/`ca_key_path` is read like `security.pki` and never rewritten. Self-signed, valid 10 years; `apply` warns below 180 days, as for the cluster CA. **No migration across regions or plans**: Norca allocations do not cross regions, so a VM host trusts only the VM hosts of its own region. Why not the cluster CA:

- every certificate the cluster CA signs (servers, clients, `client-pool.pem`, `cli.pem`) and every certificate a **node CA** of the node scaling operator signs would then be accepted by the libvirt daemons up to `tls_allowed_dn_list`, which is a DN glob; a stolen node CA key would open the VM hosts;
- libvirt's trust is the whole of `/etc/pki/CA/cacert.pem`: with a separate CA a Norca certificate can never open a libvirt connection, and the DN list is a second fence, not the only one.

An intermediate under the cluster CA was considered: it gives no isolation for the libvirt side (the trust anchor would have to be the intermediate, and GnuTLS's handling of a non-root anchor would need checking) and couples the libvirt certificates to the cluster CA's lifetime.

**One certificate per VM host**, with both extended key usages (server and client auth), used by the daemon and by the host's client side and by QEMU:

| Field | Value |
| --- | --- |
| Subject | `CN=<hostname or host>, OU=libvirt-<region>, O=<metadata.name>` |
| DNS SANs | the node's `hostname` (when set), `localhost` |
| IP SANs | `host`, `cluster_address` (when set), the migration address (from the list of 6.1a), `127.0.0.1` |
| Validity | 3 years, never beyond the libvirt CA; re-issued under the rules of node certificates (signed by the CA, the expected names, more than 30 days left) |

`tls_allowed_dn_list = ["O=<metadata.name>,OU=libvirt-<region>,CN=*"]` in the server configuration: only the region's VM hosts match, and the CA of the region signs nothing else. The RDNs are in the order of the certificate's encoding, the order libvirt compares (R7, resolved by the lab; 12.3).

### 7.3 Files and settings on a VM host

| Path | Content | Owner, mode |
| --- | --- | --- |
| `/etc/pki/CA/cacert.pem` | the libvirt CA of the region | root, 0644 |
| `/etc/pki/libvirt/servercert.pem`, `clientcert.pem` | the host certificate | root, 0644 |
| `/etc/pki/libvirt/private/serverkey.pem`, `clientkey.pem` | its key | root, 0600 (directory 0700) |
| `/etc/pki/qemu/ca-cert.pem`, `server-cert.pem`, `client-cert.pem` | the libvirt CA and the host certificate | root, 0644 |
| `/etc/pki/qemu/server-key.pem`, `client-key.pem` | the key | root:`<qemu group>` 0640 (`libvirt-qemu` / `qemu` / `qemu`, section 4.1) *(verify that QEMU opens them as that user and not through libvirt)* |
| server config (`libvirtd.conf` or `virtproxyd.conf`) | `tls_allowed_dn_list`; Alpine also `listen_tls = 1`, `listen_tcp = 0` | existing file, keys set |
| `/etc/libvirt/qemu.conf` | `migrate_tls_x509_cert_dir = "/etc/pki/qemu"`, `migrate_tls_x509_verify = 1`, `migrate_tls_force = 1`, `migration_address`, `migration_host`, `migration_port_min`, `migration_port_max` | existing file, keys set |
| Alpine `/etc/conf.d/libvirtd` | the token `--listen` in `LIBVIRTD_OPTS` | existing file, token added |
| `/var/lib/norca-deployer/libvirt` | the record: files written, keys set and tokens added (with the shipped default each replaced), units enabled, CRB enabled | root, 0600 |
| `/var/lib/norca-deployer/libvirt-restart-pending` | a deferred daemon restart (6.4) | root, 0600 |

**Editing libvirt's configuration files** (decided). libvirt has no drop-in directory for `libvirtd.conf`, `virtproxyd.conf` or `qemu.conf`. The deployer manages **only its own keys**, in place:

- a key that is **absent** (or only present as a commented-out line), or whose active value is **the shipped default** of the family (table below), is set: the active line replaced, or a line appended under a marker comment (`# managed by norca-deployer`);
- a key whose active value is the deployer's own value is left alone;
- a key with a **third value** (neither the shipped default nor the deployer's) refuses the node in the preflight, naming the file and the key; the operator's choice is never overwritten;
- in an **option string** (Alpine's `LIBVIRTD_OPTS`) only the token `--listen` is added, and the other options are kept; an `LIBVIRTD_OPTS` without `--listen` is not a conflict;
- **removal** undoes only what the deployer added: its token is removed from the string, a key it set is put back to the shipped default where the file had it active, or removed where it was absent (as recorded).

*(verify how libvirt's config parser treats a key that appears twice; replacing in place avoids depending on it.)*

Shipped defaults of the managed keys. In every file the deployer checked, **all managed keys are shipped commented out**, so on a fresh host they are absent and libvirt uses its built-in default:

| File (families) | Key | Shipped | Built-in default | Deployer sets |
| --- | --- | --- | --- | --- |
| `libvirtd.conf` (Debian 12, 13, Ubuntu 22.04, 24.04, RHEL 9/10, Alpine 3.22/3.23) / `virtproxyd.conf` (RHEL 9/10) | `tls_allowed_dn_list` | commented out (verified) | none (any certificate of the CA) | the region's DN glob |
| `libvirtd.conf` (Alpine) | `listen_tls` | commented out `#listen_tls = 0` (verified) | 1 *(verify)* | `1` |
| `libvirtd.conf` (Alpine) | `listen_tcp` | commented out `#listen_tcp = 1` (verified on Debian/Ubuntu; Alpine *(verify)*) | 0 *(verify)* | `0` |
| `qemu.conf` (Debian 12, 13, Ubuntu 22.04, 24.04, RHEL 9/10; Alpine *(verify)*) | `migrate_tls_x509_cert_dir` | commented out | `/etc/pki/libvirt-migrate`, falling back to `default_tls_x509_cert_dir` | `"/etc/pki/qemu"` |
| same | `migrate_tls_x509_verify` | commented out (Debian/Ubuntu verified; RHEL *(verify)*) | follows `default_tls_x509_verify` (1) | `1` |
| same | `migrate_tls_force` | commented out `#migrate_tls_force = 0` | 0 | `1` |
| same | `migration_address` | commented out `#migration_address = "0.0.0.0"` | 0.0.0.0 (or `::`) | the migration address |
| same | `migration_host` | commented out | the host name of the host | the migration address |
| same | `migration_port_min` / `_max` | commented out `49152` / `49215` | 49152 / 49215 | the block's values |
| `/etc/conf.d/libvirtd` (Alpine 3.22, 3.23) | `LIBVIRTD_OPTS` | commented out `#LIBVIRTD_OPTS="--listen"` (verified) | empty | token `--listen` added |

A value equal to the built-in default written actively (an operator uncommented the shipped line) counts as the shipped default.

The daemon is restarted when one of its keys changed (`systemctl restart libvirtd.service` / `virtqemud.service` / `virtproxyd.service`; OpenRC `rc-service libvirtd restart`), unless a migration runs (then deferred, 6.4), and the TLS socket started when its unit was just enabled. A changed certificate: the daemon reads its certificates at start *(verify whether a reload (SIGHUP) is enough)*; QEMU reads `/etc/pki/qemu` per migration, so no restart for it.

### 7.4 Firewall

Through the existing firewall handling (`internal/platform/firewall`, rules with `norca:` ids, ufw / firewalld / nftables / iptables, applied in step 6 when `tuning.apply_firewall_rules` is on):

| Port | Proto | Sources | Nodes |
| --- | --- | --- | --- |
| 16514 | tcp | `migration.cidrs`, default the migration addresses of the **other** selected VM hosts (/32 each, from the list of 6.1a) | the selected VM hosts |
| `port_min`–`port_max` (49152–49215) | tcp | the same | the selected VM hosts |

They enter `firewall.Spec.Extra` as `extra_ports` do today (`D: internal/engine/firewall.go`), so a rule the plan no longer asks for is removed by the same reconciliation. Adding a VM host changes the sources on all VM hosts: the same `apply` updates them, since the list is known before the parallel prepare. Without `tuning.firewall.default_deny` these rules only add allowances; `validate` warns (section 5). **Never opened:** 16509 (`libvirtd-tcp.socket`, plain TCP; the deployer never enables it).

The `default` network of Debian/Ubuntu makes libvirt add its own firewall rules for `virbr0` (and on firewalld a `libvirt` zone); the deployer's rules do not touch them *(verify that libvirt's nftables/iptables rules and the `inet norca` table with `default_deny` coexist)*.

### 7.5 Migration address

- Default: the node's **cluster address** (`cluster_address`, else `host`), the address the nodes reach each other on.
- `migration.interface: ens5`: the first IPv4 address of that interface on the node, read at apply time.
- Per node (decided, Q7): `libvirt.migration_address` or `libvirt.migration_interface` on the node in the inventory overrides the block (3.2).
- All addresses are resolved once, before the parallel prepare (6.1a).
- The address is written to `migration_address` (where QEMU listens for incoming migrations) and `migration_host` (what the source is told to connect to), and is put into the certificate's IP SANs. The TLS listener listens on all addresses (the socket units have `ListenStream=16514`); the firewall limits the sources.
- How the driver learns a peer's address (for the URI `qemu+tls://<address>/system`) is decided with the driver (Q10); the deployer can then add it to the client meta of the VM hosts (`libvirt.migration_address`; a meta change restarts the agent once).

### 7.6 Why not SSH transport

`qemu+ssh://` would need an SSH key pair per VM host whose public key is authorized on every other VM host (n² trust relations), a user with access to the libvirt socket, known_hosts management between the hosts, and rotation of those keys; the deployer would have to create and distribute private keys between hosts, which it does nowhere else. The data stream would either stay unencrypted or go through the daemons (`VIR_MIGRATE_TUNNELLED`), which costs CPU and throughput. TLS reuses what the deployer already does (a CA, certificates per node, rotation by re-issue), encrypts both the control channel and QEMU's stream, and limits trust to one CA.

---

## 8. Removal

When the block is removed, `migration.enabled` turns false, or a node leaves the selection (roles, hosts):

- **Removed:** what the deployer added for remote access: the TLS listener (`libvirtd-tls.socket` / `virtproxyd-tls.socket` disabled and stopped; on Alpine the `--listen` token removed and the daemon restarted), the certificates and keys it wrote (by the record), its keys in the libvirt configuration (back to the shipped default, or removed, 7.3), the firewall rules (by the firewall reconciliation). A daemon restart here follows the migration rule of 6.4 (deferred while a migration runs). CRB stays enabled (other packages may come from it now) and the record says so.
- **Which nodes are probed:** the deployer cannot know from the plan which nodes an earlier plan selected. When the block is absent, or a node is not selected, **every Linux node** of the inventory is probed for the record `/var/lib/norca-deployer/libvirt` (one file test per node, in the facts phase); a node with a record gets the removal, a node without one nothing.
- **Kept:** the packages, the running daemon, `libvirt-guests` disabled, and every domain, pool and secret. Removing libvirt from a host with running VMs would kill them, and the deployer cannot know whether the driver has drained the host. Uninstalling is the operator's (a script, or a later `libvirt.state: absent`, not proposed now).
- A node that leaves the plan's inventory is decommissioned by `decommission`; it removes the Norca agent and, with this design, also runs the removal above when the record exists. **The record-based removal runs before the decommission script removes `/var/lib/norca-deployer`** (`D: internal/engine/decommission.go`, `rm -rf /var/lib/norca-deployer`), since the record lives there.

`apply` prints what it removed per node.

---

## 9. Security

### 9.1 What is exposed

- Only the TLS listener (16514) and QEMU's migration ports, both only to the other VM hosts by default. No TCP listener without TLS, no SASL, no change to the local socket permissions (polkit / `libvirt` group stay as the distribution sets them).
- The libvirt CA key of each region stays on the deployer machine, encrypted with the master key when one exists (as the cluster CA key).
- `migrate_tls_force = 1`: a migration without TLS is refused by QEMU's side.

### 9.2 Keys on the hosts

The host key is in `/etc/pki/libvirt/private` (root only) and `/etc/pki/qemu` (root and the QEMU user's group). A QEMU process can read the host key; this is libvirt's model for QEMU's native TLS and is a reason to keep the VM hosts' certificate under a CA of its own.

### 9.3 SELinux and AppArmor

- **RHEL family:** the deployer restores SELinux labels of what it wrote (existing behaviour); the list gains `/etc/pki/CA/cacert.pem`, `/etc/pki/libvirt`, `/etc/pki/qemu` and the edited configuration files. *(verify under enforcing that `svirt_t` QEMU can read `/etc/pki/qemu` with the restored label.)* SELinux enforcing keeps its existing warning.
- **Debian/Ubuntu:** the `libvirt-qemu` AppArmor abstraction already allows `/etc/pki/qemu/**` (verified in the Debian 12 package; Ubuntu *(verify)*), which is why that directory is used. RBD disks: `virt-aa-helper` adds the paths a domain uses; network disks need no file access *(verify a domain with an RBD disk under AppArmor in the lab)*.

### 9.4 Ceph credentials

The deployer never handles Ceph keys: the libvirt secret of usage `ceph` (the key of a Ceph client) is created by the driver from Norca's secrets, and the RBD pool XML carries the monitors, so `/etc/ceph` is not needed (decided, Q11).

---

## 10. Idempotency and drift

- **Packages:** part of the install transaction; an installed package without a version is not upgraded (dnf, apk) or is taken to the candidate (apt), exactly as `host_packages` behaves today (`doc/host-packages-and-scripts.md`). Pinning libvirt or QEMU to a version is done in `host_packages` (section 3.5).
- **Units:** `is-enabled` / `is-active` (OpenRC `rc-update show`, `rc-service status`) checked first; nothing is done when they are as wanted.
- **Files:** written only when the content differs (digest), as the deployer's other files; keys of the configuration set only when their value differs.
- **Certificates:** kept while valid under the rules of 7.2; re-issued otherwise; a re-issue restarts the daemon once.
- **Drift:** a unit disabled by hand, a key changed by hand to the deployer's old value, a removed certificate: the next `apply` puts it back and reports it. A key changed by hand to **another** value is a conflict (7.3), reported and not overwritten.
- **Second apply:** no package transaction, no write, no restart, no firewall change. This is an acceptance criterion of the tests (section 11).

---

## 11. Testing

**Unit tests** (`go test`, no host):

- the table: for each family (debian with releases 11/12/13, ubuntu, rhel 9/10, alpine) and each option set, the packages, units, paths and the QEMU user (table-driven, compared to section 4);
- plan decode and `validate`: every rule of section 5 with its message and line; `host_packages` winning over the table (3.5);
- the steps rendered for SSH and for the script renderer (`internal/platform/step` render tests), including the CRB step for Rocky, RHEL and dnf5;
- the configuration editing: replace, append under the marker, conflict, restore on removal, a second run being a no-op;
- certificates: subject with `OU=libvirt-<region>`, SANs (with the block's `interface`, the per-node overrides and `cluster_address`), both EKUs, never beyond the CA, one CA per region kept like the cluster CA (encrypted key, configured pair);
- the migration addresses resolved before the parallel prepare: firewall sources and SANs include a peer prepared later; the per-node override precedence;
- the restart deferral: a running job (`domjobinfo`) or an incoming migration (`domstate --reason`) writes the marker and restarts nothing; the next run restarts and clears it;
- the candidate check after the repositories and before the transaction: a missing package fails the node with the repository named and installs nothing;
- removal: every Linux node probed for the record when the block is absent; removal before decommission removes `/var/lib/norca-deployer`; a token removed from `LIBVIRTD_OPTS` keeps the other options;
- firewall: the `Extra` rules from the VM hosts' addresses; a host added or removed changes the sources.

**Container tests** like `internal/platform/packages/*_system_test.go` (`NORCA_TEST_LIBVIRT=1`, root in a container, cpu-capped):

- `debian:12`, `debian:13`, `ubuntu:24.04`, `rockylinux:9`, `almalinux:10`, `alpine:3.22`: the install steps for `daemon`, `rbd`, `development` (with CRB enabled by the step on Rocky); the files of section 4.1 present; a second run changes nothing; the CRB refusal without `enable_crb`;
- a **privileged systemd container pair** (`debian:12` and `rockylinux:9` with `/sbin/init`) on one Docker network: the daemons start, `virsh -c qemu+tls://<peer>/system list` works with the deployer's certificates and fails with a certificate of the cluster CA; `virsh pool-capabilities` shows the `rbd` pool type as supported. *(verify that libvirtd runs in such a container; if not, this moves to the lab.)*
- arm64 names checked once in `arm64v8/*` images (emulated) to remove the "not tested" warning.

**Lab case `libvirt`** (`L: cases/libvirt`):

- **The lab VMs have no `/dev/kvm`:** `Get-VMProcessor` on 2026-12-05 shows `ExposeVirtualizationExtensions = False` for every lab VM (nt-*, node1–4). Two ways:
  1. without KVM: the deployer warns, and the test domains run with `type='qemu'` (TCG). Enough to test installation, TLS, certificates, firewall and a live migration of a small domain (a diskless or tiny image, from `artifacts`) between two hosts;
  2. with nested virtualization: the user turns it on per VM while it is off (`Set-VMProcessor -VMName <vm> -ExposeVirtualizationExtensions $true`; the host is an AMD Ryzen on Windows 11, where Hyper-V supports nested virtualization on AMD *(verify)*), for a `/dev/kvm` run. This is the user's action, not the lab runner's.
- VMs: `nt-r1-dc1` (server) and the Debian 12 clients `nt-r1-dc2`, `nt-r1-dc3` as VM hosts with `rbd` and `migration`; `nt-alpine-1` with `daemon` only (one Alpine VM: no Alpine migration). No RHEL VM exists in the lab: the RHEL family is covered by the containers.
- Steps: apply; daemon and TLS socket active; `virsh -c qemu+tls://<peer>/system` both ways; the firewall rules present with the peer's /32 as source and 16514 refused from the server node; a domain defined, started and migrated live with `--p2p --tls` and back; a second apply restarts nothing (agent and libvirt); a configuration change applied while a migration runs defers the restart (marker present, migration completes) and the next apply restarts; `migration.enabled: false` removes the listener, certificates and rules and leaves the domain running; the block removed leaves the packages and the daemon.
- **RBD in the lab:** there is no Ceph cluster. The case checks `virsh pool-capabilities` (`rbd` supported) and the QEMU module file only. A real RBD pool needs a small Ceph cluster in the lab, later, as a separate lab item (decided, Q12).

---

## 12. Decisions (2026-12-05)

The maintainer decided every open question of this design on 2026-12-05, and four points of an independent builder read the same day. The sections above are written to these decisions.

### 12.1 The open questions

| | Question | Decision |
| --- | --- | --- |
| Q1 | Does the Norca binary load libvirt with `libvirt_dlopen`, or link it? | **`libvirt_dlopen`.** Only the VM hosts need the library; the block installs it on the nodes it selects (1.1). |
| Q2 | Does the driver fingerprint libvirt periodically, so that installing libvirt on a running agent needs no restart? | **Yes** (driver design); the libvirt step never restarts the agent (6.2). |
| Q3 | The `default` network of Debian/Ubuntu (`virbr0`, autostarted): leave, or disable its autostart? | **Leave it** and report it once; a `disable_default_network` key only if the driver needs it later (6.4). |
| Q4 | `libvirt-guests` disabled by default? | **Yes:** Norca owns the lifecycle of the domains (6.4). |
| Q5 | Install UEFI firmware with `daemon`? | **Yes, on amd64:** `ovmf` / `edk2-ovmf` (4.1). |
| Q6 | Debian 11 and Ubuntu 20.04 for the block? | **Refused for `libvirt`** with the reason; the deployer's own minimum stays (4.5, 6.1). |
| Q7 | One set of VM hosts per plan, or a list of blocks? | **One `libvirt` block per plan, plus a per-node override** of the migration address or interface in the inventory (`libvirt.migration_address` / `libvirt.migration_interface` on the node), which wins over the block (3.2, 7.5). A list of blocks stays a later, backward-compatible addition: a host in one group only, migration only within a group. |
| Q8 | The libvirt CA? | **A separate CA, one per region** (see 12.2, point 3). |
| Q9 | Scaled machines? | **Inventory nodes only**; scaled machines get nothing from the block. A libvirt node CA for the operator is a later item. |
| Q10 | Publish the migration address as client meta for the driver? | **Decided together with the driver**; the deployer can then add `libvirt.migration_address` to the client meta (7.5). |
| Q11 | Should the plan carry a Ceph key and define the libvirt `ceph` secret? | **No:** the driver does it from Norca's secrets; the deployer stays without Ceph credentials (9.4). |
| Q12 | A Ceph cluster in the lab for an RBD test? | **Later**, as a separate lab item; the first version tests packages and capabilities only (11). |
| Q13 | Select VM hosts by node pool or meta? | **Not now:** roles and hosts, as the rest of the plan. |

### 12.2 Decisions from the builder read

1. **When the package candidates are checked.** Before any change only static facts are checked: OS, version, family, whether the block supports them (6.1). Whether every package has a candidate is checked inside the node's install step, after its repositories are written, CRB is enabled and the index is updated, and before the install transaction; a missing package fails that node with a message naming the repository (Ubuntu universe, RHEL/Rocky/Alma CRB, Alpine community). The promise is "nothing of libvirt is installed when a package is missing" (2, 6.2).
2. **Configuration keys.** The deployer manages only its own keys. A key that is absent or holds the shipped default of the family is set; a key with a third value refuses the node, naming the file and the key. In option strings (Alpine's `LIBVIRTD_OPTS`) only the `--listen` token is added, keeping the other options. Removal removes only what the deployer added: its token, or the key it set, back to the shipped default or removed. The shipped defaults per family are recorded in 7.3, marked *(verify)* where not checked.
3. **CA scope.** One libvirt CA per region: `certs/libvirt-ca-<region>.pem` like `certs/node-ca-<region>.pem`, the key encrypted with the master key. The certificates carry `OU=libvirt-<region>` and `tls_allowed_dn_list` matches only the region's VM hosts. No migration across regions or plans: Norca allocations do not cross regions (7.2).
4. **No restart during a migration.** Before restarting a libvirt daemon, the step asks `virsh list` + `virsh domjobinfo` (outgoing jobs) and `virsh domstate --reason` (incoming migrations). When one runs, the restart is deferred with the marker `/var/lib/norca-deployer/libvirt-restart-pending` and a warning, and the next apply performs it; a migration is never aborted (6.4).

### 12.3 Smaller points, decided in this design

- The migration addresses of all VM hosts are resolved **before the parallel prepare**, and the firewall sources and certificate SANs come from that list (6.1a).
- When the block is removed or a node is not selected, **every Linux node is probed for the record** (8).
- The record-based removal runs **before `decommission` removes `/var/lib/norca-deployer`** (8).
- `validate` **warns when `tuning.firewall.default_deny` is off** with migration on (5).
- **The order of the DN in `tls_allowed_dn_list` (R7, resolved by the lab):** libvirt (GnuTLS) compares the peer DN in the order of the certificate's encoding. Lab run 20261206-020619 logged `Peer DN is O=lab-libvirt,OU=libvirt-r1,CN=nt-r1-dc2` (Debian 12, libvirt 9.0.0, GnuTLS 3.7.9), and the container pair on Rocky 9 refused the RFC 4514 order. The list has one entry, `"O=<metadata.name>,OU=libvirt-<region>,CN=*"` (7.2). A host still carrying the earlier two-entry line has it replaced as the deployer's own line.

---

## 13. Documentation

A new page **`doc/libvirt.md`** (and a row in `doc/README.md`), synced into norca-doc's Deployer section later:

1. What the block prepares and what it does not (the driver, `norca.hcl`, Ceph).
2. The block: keys, defaults, an example; selection by roles and hosts; precedence of `host_packages`.
3. Support table per OS: the packages per option, the repositories (Ubuntu universe, RHEL CRB, Alpine community), the daemons and units; Fedora/CentOS Stream detected, not tested; Windows not supported; arm64 not tested.
4. `/dev/kvm` and nested virtualization (the warning, TCG).
5. Live migration: the model, the libvirt CA per region (`certs/libvirt-ca-<region>.pem`, configuring your own), the per-node migration address, deferred restarts during a migration, files on the hosts, the firewall rules, the migration address, why TLS and not SSH.
6. Order within `apply`, idempotency, what a second apply does.
7. Removal: what is removed and what stays.
8. Limits: no RBD pool test without Ceph, no uninstall, scaled machines not covered, one group of hosts.

`doc/supported-platforms.md` gets a line pointing to the page; `doc/host-packages-and-scripts.md` gets the libvirt step in its order list; `doc/security.md` a section on the libvirt CA.

---

## 14. Files (expected)

| File | Change |
| --- | --- |
| `D: pkg/plan/types.go`, `pkg/plan/libvirt.go` (+ tests) | `LibvirtConfig`, the per-node `libvirt` override on `NodeConfig`, decode, `validate` rules |
| `D: internal/platform/libvirt/` (+ tests, system tests) | the table, the steps (units, files, config keys, CRB), the record |
| `D: internal/engine/runner.go` | the merged install selection with the candidate check, the migration addresses before the parallel prepare, the libvirt step and its restart marker, the record probe on every Linux node, the version comparison |
| `D: internal/engine/pki.go`, `internal/engine/libvirt_pki.go` | the libvirt CA per region (`certs/libvirt-ca-<region>.pem`) and host certificates |
| `D: internal/engine/firewall.go` | the libvirt rules in `Spec.Extra` |
| `D: internal/engine/decommission.go` | removal by the record, before `/var/lib/norca-deployer` is removed |
| `D: doc/libvirt.md`, `doc/README.md`, `doc/supported-platforms.md`, `doc/host-packages-and-scripts.md`, `doc/security.md` | section 13 |
| `L: cases/libvirt/` | the lab case of section 11 |
