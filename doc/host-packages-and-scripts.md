# Host Packages and Scripts

<!-- description: Before Norca is configured, `apply` can install packages with apt, dnf or apk, place programs and run scripts: sh or bash on Linux nodes, PowerShell on Windows nodes. -->

Before `apply` configures Norca on a node, it can install packages, place programs and run scripts. Packages are for Linux nodes only. Programs and scripts are for Linux and Windows nodes.

The plan has one block of packages per package manager, and a node takes only the block of its own package manager. The scripts of Windows nodes run in Windows PowerShell. A [program](#programs) that is one file needs no package.

## The order on a node

`apply` does this on each node, in this order:

1. On Linux, it writes the names of the [`hosts` section](networking-and-tuning.md#names-in-etchosts) into `/etc/hosts`. Then it runs the `pre_install` scripts.
2. It adds the repositories and installs the packages in one install transaction. There are two exceptions: a held apt package without a version, and local `.apk` files. Each of them has an install of its own after that. If the plan has a [`libvirt` block](libvirt.md), the packages of that block are in the same transaction, and `apply` first checks that each of them has a candidate. If `enable_crb` of that block asks for it, `apply` enables the CRB repository before the transaction.
3. On OpenRC (Alpine), it makes the init system ready to start the services of the packages (see below).
4. On the VM hosts, it runs the [`libvirt` step](libvirt.md): the units of the daemon, the user of QEMU on Alpine, the TLS files and settings of live migration, and the restart.
5. It places the [programs](#programs).
6. It runs the `post_packages` scripts.
7. It sets up the tuning, the DNS of the host for the consul domain, the directories, the Norca binary, CNI, the certificates, `norca.hcl`, the firewall (with the libvirt rules) and the service. On RHEL, it then restores the [SELinux labels](#selinux).
8. It runs the `post_install` scripts, after the agent was restarted and is healthy, or was unchanged.

An error in any step stops that node.

### Services of the packages on Alpine

A `post_packages` script can start a service that the packages installed, such as Docker. On an Alpine node, the deployer prepares OpenRC for this before the scripts run. It does so on every apply, whatever `tuning.apply_sysctl` says.

First, the deployer reads the dependencies of the services again (`rc-update -u`, while OpenRC runs). OpenRC keeps them in a cache, and it renews the cache only when `/etc/init.d` or `/etc/conf.d` is newer than the cache. A cache can be from a time when the clock was ahead, for example on a virtual machine whose clock starts on local time and is then set back by NTP. Such a cache hides a service that apk installed a moment ago, and `rc-service docker start` then starts dockerd without the services that it needs. The cache is a file of `/run`, so renewing it changes nothing else and restarts nothing.

Then the deployer mounts the cgroups. If no cgroup file system is mounted, it puts the `cgroups` service of OpenRC into the `sysinit` runlevel, and starts the service while OpenRC runs. The cloud images of Alpine do not mount a cgroup file system, but Docker needs the cgroups (`failed to start daemon: Devices cgroup isn't mounted`). The agent needs them too: a client that runs as root does not start without its cgroups (`client cannot run tasks without its cgroups`). If something else mounted the cgroups, such as a container, the deployer leaves them alone.

A `pre_install` script runs before the packages and before this step. On systemd nodes there is no such step, because the packages reload the units of systemd themselves, and systemd mounts the cgroups.

## Which block a node takes

Before it changes anything, the deployer finds out what every node is (see [`host_facts`](configuration.md#host_facts)): its family and its package manager. Debian and Ubuntu are the `debian` family.

| Block | Nodes | Status |
| --- | --- | --- |
| `host_packages.apt` | package manager `apt`: Debian 11+, Ubuntu 20.04+ | supported |
| `host_packages.dnf` | package manager `dnf`: RHEL 9+, Rocky Linux 9+, AlmaLinux 9+ (dnf 4 and dnf5) | supported |
| `host_packages.apk` | package manager `apk`: Alpine 3.22+ (apk 2.14 and apk 3) | supported |

- A node gets nothing if the block of its package manager selects nothing for it.
- A node with `host_facts.package_manager: none` is a system without a package manager. The plan must not give it any package.
- `update_cache` and `lock_timeout` are common to all blocks.
- Each block has the keys of its own format. An unknown key is an error of the plan, with its line. So is a key that belongs to the repositories of another block, such as `suite` in `dnf`, `baseurl` in `apt` or `tagged` in `apt`.

A cluster with Debian, RHEL and Alpine nodes writes the three blocks:

```yaml
host_packages:
  apt:
    install:
      - { name: chrony }
  dnf:
    install:
      - { name: chrony }
  apk:
    install:
      - { name: chrony }
```

> [!NOTE]
> Plans of earlier versions of the deployer had `repositories` and `install` directly under `host_packages`. The deployer refuses such a plan with a message that names `host_packages.apt`. Move both lists into `apt` unchanged.

### A block that is missing

A forgotten block is an error. If a block of another package manager selects packages for a node and the plan has no block for the package manager of the node, `apply` fails before any node is changed: `node [10.0.0.5]: the node uses dnf, but host_packages has packages for its roles only in apt`.

`validate` only warns about this, and `apply` decides. `validate` does not connect to the nodes, so it cannot know their package managers. If every Linux node of the inventory takes packages or repositories of one block and another package manager has no block, `validate` prints a warning and the plan stays valid: `[WARN] host_packages: every Linux node of the inventory takes packages or repositories of host_packages.apt, and the plan has no block for dnf or apk: it works only if every Linux node uses apt. apply checks this against the package manager it finds on each node, before it changes anything`. Entries that `roles` or `hosts` narrow to some nodes do not count for this. With `-o json` the warning is in `warnings`.

If all nodes of the plan use that package manager, the plan needs nothing more. If not, add the block of the other package manager, or narrow the entries with `roles` or `hosts`.

## APT repositories

```yaml
host_packages:
  apt:
    repositories:
      - name: docker
        uri: https://download.docker.com/linux/debian
        suite: bookworm
        components: [stable]
        architectures: [amd64]
        key_file: keys/docker.asc
        pin_priority: 600
        roles: [client]
```

Each repository becomes:

| File on the node | Content |
| --- | --- |
| `/etc/apt/sources.list.d/norca-<name>.sources` | deb822 source with `Signed-By` |
| `/etc/apt/keyrings/norca-<name>.asc` or `.gpg` | The key (ASCII-armored or binary), uploaded from the machine of the operator |
| `/etc/apt/preferences.d/norca-<name>.pref` | The pin, if `pin_priority` is set |
| `/etc/apt/auth.conf.d/norca-<name>.conf` (0600) | The credentials, if `auth` is set |

Every repository needs a key, in exactly one of `key` (inline) or `key_file`. Unsigned repositories are not supported. The node never downloads a key.

For a flat repository, write `suite: "./"` without `components`.

`pin_priority` writes an APT preference for the packages of the repository. The preference is for the packages in `pin_packages`, and by default for all of them. Without `pin_release`, the pin is `Pin: origin "<host>"`, which applies to every repository on that host. To target one repository, use `pin_release`, for example `n=bookworm-backports` or `o=MyCorp,a=stable`. A priority above 1000 also allows downgrades.

Write credentials only in `auth`. The password can be an `!enc:` secret. The deployer refuses credentials in the URI, because every user of the node can read the source files. Credentials need an `https` repository: `validate` refuses `auth` with an `http` URI, because basic auth travels in clear text there.

If the plan does not give a repository to a node anymore, the deployer deletes the files of this repository from the node: the `norca-*` sources, keyrings, pins and credentials. It does so also when the node gets nothing else from `host_packages`.

## Packages

```yaml
host_packages:
  apt:
    install:
      - name: docker-ce
        roles: [client]                 # master | client; empty = all nodes
      - name: mycorp-agent
        version: "2.4.1-1"              # exact Debian version; empty = candidate
        hold: true                      # apt-mark hold
        hosts: [norca-worker-01]        # host or hostname; empty = all nodes of the roles
      - name: mycorp-tool
        file: debs/mycorp-tool_1.0-1_{arch}.deb   # local .deb, {arch} -> amd64 | arm64 | armhf | i386
        sha256: ""                      # optional; only for a file name without {arch}
```

The deployer installs with `apt-get install -y --no-install-recommends --allow-change-held-packages`, and with `--force-confdef --force-confold`, so local configuration files are kept. Afterwards it checks the installed versions against the requested ones.

A package with a `version` (or a local `.deb`) ends at that version, also when the node has a newer one. A node can have a newer version because of an upgrade by hand or by unattended-upgrades, or because the plan has a lower version than before. The install then adds `--allow-downgrades`. As with apk, the version of the plan wins.

`hold: true` holds the package. If the plan does not ask for the hold anymore, the deployer releases it. A held package without a `version` is installed once and then stays at its version, as with apk. To change the version with the plan, give the package a `version`.

`update_cache` (default `true`) runs `apt-get update` first. With `update_cache: false`, it runs only when the files of a repository changed, so that a new repository is indexed. It runs again on the next apply until an update has read these files, so a failed update is tried again. The deployer keeps a digest for this in `/var/lib/norca-deployer/apt-index/`.

`lock_timeout` (default 300 s) is how long the deployer waits for the dpkg lock.

The names and versions follow the rules of Debian.

### Local `.deb` files (no repository)

Not every site has an APT repository. The deployer copies a package with `file` from the machine of the operator to `/var/lib/norca-deployer/debs/` and installs it from there:

- `{arch}` in `file` is the Debian name of the architecture of the node (`amd64`, `arm64`, `armhf`, `i386`).
- The file is copied again only when its SHA-256 differs.
- `dpkg-deb -f` checks the package name and version in the file.
- If a node gets only local files and no repository, `apt-get update` is skipped, so the node can be offline.
- Dependencies must come from the sources that the node has already, or from more `file` entries.

`validate` checks that the file exists for every architecture of the selected nodes.

## dnf repositories

```yaml
host_packages:
  dnf:
    repositories:
      - name: docker
        baseurl: https://download.docker.com/linux/rhel/$releasever/$basearch/stable
        key_file: keys/docker.asc
        priority: 10                    # 1-99, lower wins; dnf's default is 99
        include: [containerd.io, docker-ce, docker-ce-cli]   # includepkgs
        exclude: []                     # excludepkgs
        roles: [client]
```

Each repository becomes:

| File on the node | Content |
| --- | --- |
| `/etc/yum.repos.d/norca-<name>.repo` | The repository `norca-<name>`: `baseurl` or `metalink`, `enabled=1`, `gpgcheck=1`, `gpgkey=file://…`, `priority`, `includepkgs`, `excludepkgs`, and the credentials of `auth`. With credentials the file is 0600 |
| `/etc/pki/rpm-gpg/norca-<name>.asc` | The key, uploaded from the machine of the operator |

The location of a repository is exactly one of `baseurl` or `metalink`, with an `http` or `https` URL. The URL can contain the dnf variables `$releasever` and `$basearch`.

Every repository needs a key, in exactly one of `key` or `key_file`. The key is an ASCII-armored OpenPGP public key, because rpm imports no binary key. dnf checks every repository with its key (`gpgcheck=1`). Unsigned repositories are not supported.

Write credentials only in `auth`. The password can be an `!enc:` secret, and it must be one line. dnf reads the credentials from the repository file, which only root can read then. The deployer refuses credentials in the URL. It also refuses `auth` with an `http` `baseurl` or `metalink`, because credentials need an `https` repository. The install script of a scaled machine cannot use a repository with credentials at boot (see [node scaling machines](node-scaling-machines.md)).

If the key or the file of a repository changed, `dnf makecache --repo=norca-<name>` reads its metadata, so a wrong URL or key fails at that step. The command runs again on the next apply until it has read the metadata, so a failed read is tried again. The deployer keeps a digest for this in `/var/lib/norca-deployer/dnf-index/`.

If the plan does not give a repository to a node anymore, the deployer deletes its files from the node (`norca-*.repo` and the key), so a dropped repository does not stay enabled. It does so also when the node gets nothing else from `host_packages`.

## dnf packages

```yaml
host_packages:
  dnf:
    install:
      - name: containerd.io
        version: "1.7.27-3.1.el9"       # [epoch:]version-release; empty = what dnf finds
        hold: true                      # a versionlock entry
        roles: [client]
      - name: docker-ce
        version: "3:27.3.1-1.el9"       # with the epoch
      - name: mycorp-tool
        file: rpms/mycorp-tool-1.0-1.{arch}.rpm   # local .rpm, {arch} -> x86_64 | aarch64
```

The deployer installs with `dnf -y install --setopt=install_weak_deps=False`. This installs no weak dependencies, as apt installs no recommended packages. While `update_cache` is on and a repository is used, the command also has `--refresh`. Afterwards the deployer checks the installed versions with `rpm -q`.

A version has the form `[epoch:]version-release`. A version without an epoch matches the installed version of any epoch, so `27.3.1-1.el9` matches `3:27.3.1-1.el9`.

A package with a `version` (or a local `.rpm`) ends at that version, also when the node has a newer one. If `dnf install` left the package at another version, `dnf downgrade` takes it to the version of the plan. As with apk and apt, the version of the plan wins.

A package without a version is installed once. The deployer names it to `dnf install` only when it is missing, because dnf 4 upgrades an installed package that an install names. `apt-get install` does the same, but dnf5 does not. So such a package stays at the version that it was installed with. To change the version with the plan, pin a `version`.

`hold: true` adds a versionlock entry for the installed version. If the plan does not ask for the hold anymore, the deployer removes the entry. If a held package gets another version in the plan, the deployer releases it for the install and holds it again afterwards. If a package is held, a step before the holds installs the versionlock command. On dnf 4 (RHEL 9 and 10) this is the plugin `python3-dnf-plugin-versionlock`. dnf5 has its own versionlock, so the step normally installs nothing there. If the command is missing, the step installs `dnf5-command(versionlock)`.

Before every dnf call, the deployer waits until no other `dnf`, `yum` or `rpm` process runs, but at most as long as `lock_timeout` says (default 300 s). If one still runs after that time, the node fails. The deployer does this wait itself, because dnf 4 waits for its own lock without an end, and dnf and rpm stop at once on the lock of the rpm database.

The names and versions follow the rules of RPM.

### Local `.rpm` files

Local `.rpm` files work as local `.deb` files do. The deployer copies a file to `/var/lib/norca-deployer/rpms/` when its SHA-256 differs, checks its name and version with `rpm -qp`, and installs it with `dnf install /path/file.rpm`. dnf does not check the signature of a local file. The SHA-256 of the plan is the check instead.

`{arch}` is the RPM name of the architecture (`x86_64`, `aarch64`). If a node gets only local files, the install has no `--refresh`. But if the node has no metadata of its enabled repositories in the cache, dnf still reads them.

### SELinux

If SELinux is enforcing or permissive on a RHEL node and `apply` changed something there, `apply` restores the SELinux labels of what it wrote (`restorecon`). It does this after the service and before it starts the agent. This is necessary because the deployer uploads a file next to its place and then moves it there. A moved file keeps the label of the place that it came from, and systemd refuses this label for the unit and the binary.

`apply` restores these labels with everything below them:

- The binary and the unit.
- The configuration and certificates.
- The CNI directories.
- The tuning and DNS files.
- The dnf repository files and their keys.
- The copied `.rpm` files in `/var/lib/norca-deployer/rpms/`.
- On a VM host with live migration, the TLS files and the configuration files of libvirt.

The data directory, the log directory and the directories of the application volumes get only their own label, because their contents belong to the agent and the allocations.

Norca under SELinux enforcing is not verified yet. `apply` prints one warning for each node under enforcing and goes on. If SELinux denies something to the agent or its drivers, set SELinux to permissive.

## apk repositories

```yaml
host_packages:
  apk:
    repositories:
      - name: community
        url: https://dl-cdn.alpinelinux.org/alpine/v3.22/community   # no key: signed by a key of Alpine
      - name: mycorp
        url: https://apk.mycorp.example/v3.22/main
        key_file: keys/packager-6165ee59.rsa.pub   # the key that signs its index
        tagged: true                    # packages are taken from it only when they name it
        roles: [client]
```

The repositories become:

| File on the node | Content |
| --- | --- |
| `/etc/apk/repositories.d/norca.list` | The repositories of the deployer, one line each (`@norca-<name> <url>` for a tagged one). The deployer writes this file whole, and `/etc/apk/repositories` stays yours |
| `/etc/apk/keys/<key name>` | The key, under the name of the key file (or `key_name`) |

The location of a repository is its `url`: the `http` or `https` directory above `<arch>/APKINDEX.tar.gz`. apk reads the `.list` files of `/etc/apk/repositories.d` from apk 2.14 (Alpine 3.20) on, and apk 3 reads them too.

apk finds the key of a signed index by the name that the signature carries, so a key keeps its own name. The deployer installs `key_file` under its file name. An inline `key` needs `key_name`, which is the name of the key that signed the index, for example `packager-6165ee59.rsa.pub`. The key is an RSA public key in PEM (`BEGIN PUBLIC KEY`), as apk keys are. A repository without a key must be signed by a key that apk has already (the keys of Alpine). The deployer refuses two different keys under one name.

An apk repository cannot have credentials. apk reads credentials only from the URL in its repositories files, and every user of the node can read these files. So the deployer refuses `auth`, and it refuses a user in the `url`. To use a private repository, take local `.apk` files (see `file` below) or a proxy that adds the credentials.

`tagged: true` writes the repository as `@norca-<name>`. apk takes a package from a tagged repository only when the package names it (`repository: <name>` in `install`), so the repository cannot replace a package of Alpine.

If a key or the repositories file changed, `apk update` reads the indexes, so a wrong URL or key fails at that step. The command runs again on the next apply until it has read the indexes, so a failed read is tried again. The deployer keeps a digest for this in `/var/lib/norca-deployer/apk-index/`.

### Repositories that the plan dropped

The deployer writes the repositories file whole, so a dropped repository is not in it anymore. For the keys, the deployer keeps a record of those that it installed (`/var/lib/norca-deployer/apk-keys`). If the plan does not give a repository to a node anymore, the deployer deletes its key, unless a package owns the key. So the keys of Alpine stay. This happens also when the node gets nothing else from `host_packages`.

A package of a tagged repository that the plan dropped stays in `/etc/apk/world` as `name@norca-<name>`. apk refuses every change while a tag of this file has no repository, so the node stops with a message that names the tag. Keep the repository, or remove its packages (`apk del`) first.

## apk packages

```yaml
host_packages:
  apk:
    install:
      - name: containerd
        version: "1.7.27-r0"            # version-rN; empty = what apk finds
        hold: true                      # the version stays in /etc/apk/world
        roles: [client]
      - name: mycorp-agent
        repository: mycorp              # from the tagged repository: mycorp-agent@norca-mycorp
      - name: mycorp-tool
        file: apks/mycorp-tool-1.0-r0.{arch}.apk   # local .apk, {arch} -> x86_64 | aarch64
```

The deployer installs with `apk add` of `name[@norca-<repository>][=version]`. While `update_cache` is on and a repository is used, the command also has `-U`. The command runs when a package is missing, when it is not at its version, or when its entry in `/etc/apk/world` is not the one that the plan asks for. Afterwards the deployer checks the installed versions (from `/lib/apk/db/installed`).

A version has the form `version-rN`, for example `1.7.27-r0`, `1.1.1w-r0` or `0.3.0_rc1-r2`. `apk add` does not upgrade an installed package, so a package without a version is installed once. To change the version with the plan, pin a `version`.

The holds are those of apk itself: a version constraint in `/etc/apk/world` keeps `apk upgrade` from changing the package. `hold: true` keeps `name=version` there, with the installed version if the plan names none. A package with a version and without `hold` is installed at that version and then released, so its entry is the name alone. `apk upgrade` can then change it, as `apt upgrade` can change a package that is not held. The next `apply` installs the version of the plan again.

`lock_timeout` (default 300 s) is how long every apk call waits for the lock of apk (`apk --wait`). After that, the node fails.

The names and versions follow the rules of apk.

### Local `.apk` files

Local `.apk` files work as local `.deb` files do. The deployer copies a file to `/var/lib/norca-deployer/apks/` when its SHA-256 differs, and checks the name and version in its `.PKGINFO`. The packages must have the format that abuild builds. `{arch}` is the name of the architecture in Alpine (`x86_64`, `aarch64`).

The dependencies of a local file must be installed already. Either the step before installed them from the repositories of the block, or the node has them.

The deployer installs local files with `apk add --allow-untrusted --no-network`. Without the first flag, apk refuses a file that no key of `/etc/apk/keys` signed. The deployer can use it because the file is the plan's own (its SHA-256). But it holds for every package of the call, so with the second flag the call takes nothing from the network. apk holds a package of a local file at that file, because the entry of the package in `/etc/apk/world` names the checksum of the file.

## Norca as a host package

With `release.source: host-package`, the norca binary comes from a package of `host_packages`. `release.package` names the package, and its default is `norca`. Every node must install the package from the block of its own package manager, and `apply` checks this for every node before it changes anything.

The `norca` of `bin_dir` is then the file of the package, which `dpkg -L`, `rpm -ql` or `apk info -L` names. If the package puts the file elsewhere, such as `/usr/bin/norca`, the deployer links it into `bin_dir`. If a binary of another source is in that place, such as the downloaded one of `official`, the link replaces it.

## Programs

`programs` places programs that are one file on the nodes, such as an exporter from a release page or a tool of your own. The deployer downloads them on the machine of the operator, so the nodes need no internet access.

```hcl
programs "node_exporter" {
  url     = "https://github.com/prometheus/node_exporter/releases/download/v1.9.1/node_exporter-1.9.1.linux-{arch}.tar.gz"
  extract = "node_exporter"
  checksums_sha256 {
    linux_amd64 = "..."
    linux_arm64 = "..."
  }
  roles = ["client"]
}

programs "shoptool" {
  file = "files/shoptool_{os}_{arch}"        # already on the operator machine
}

scripts {
  name     = "node-exporter-service"
  phase    = "post_packages"
  path     = "scripts/node-exporter-service.sh"
  programs = ["node_exporter"]               # runs again for a new version
  roles    = ["client"]
}
```

The keys are listed in [programs](configuration.md#programs).

A machine that [node scaling](node-scaling-machines.md) creates gets no programs, because no deployer visits it. Put the programs into the image. `validate` warns about this.

### The directory of the programs

A program goes into `programs_dir` under its name: `/opt/norca/programs/node_exporter`, or on Windows `C:\norca-programs\node_exporter.exe`. `programs_dir` cannot be a directory of the system or one that jobs can write (see [Paths and volumes](networking-and-tuning.md#paths-and-volumes)). The directory and the files belong to root with mode 0755, and on Windows to the Administrators and SYSTEM. Other users can read and run them.

### Download and upload

The deployer downloads each file once for all nodes, compares it with its digest and keeps it in `.norca-deployer/cache/`. If a download fails for a reason that can pass, the deployer tries it again. All programs are on the machine of the operator before the first node is changed. A redirect must lead to `https`, and `auth` is sent only to the host of the `url`.

The deployer copies a program to a node only when its digest there differs. It copies the program under another name first, and the program takes its place only when it arrived whole. On Linux, a program that runs goes on with the old file. On Windows, the old file of a running program becomes `<name>.exe.old`, and a later `apply` deletes it after the program ended. If another new version arrives while the old file still runs, the node stops with an error, and the present version stays. Stop the old program and run `apply` again.

### A service for a program

The deployer does not start a program, but a `post_packages` script can set up a service with it. Name the program in `programs` of the script. Without that, the script does not run for a new version, and the service goes on with the old one. This works in every phase, for example to stop a service in `pre_install`.

If a node does not get the program anymore, the scripts that name it run once more there. So they must expect that the file is missing.

### Removal of programs

The deployer keeps a record of its programs on each node: `/var/lib/norca-deployer/programs.json`, or on Windows `C:\ProgramData\norca-deployer\programs.json`. It deletes a program that the node does not get anymore, also after a change of `programs_dir`. When the node is decommissioned, it deletes all of them. If the deployer made the directory and it is empty, the directory goes with the last program.

If somebody other than root can change the directory by then, nothing is deleted and the node stops. The error names the directory. Another `programs_dir` does not help until the rights of the directory are right again.

On Windows, a program that still runs cannot be deleted at once. The next `apply` deletes it, and a decommission stops with an error until the program is stopped.

### Files that the deployer did not place

If a file with the name of a program is on the node and the record does not have it, the deployer leaves the file as it is, and the node stops with an error. Move the file away, or give the program another name. If the record cannot be read, the node stops too, and nothing is deleted.

## Scripts

```yaml
scripts:
  - name: docker-log-limits
    phase: post_packages              # pre_install | post_packages | post_install
    interpreter: bash                 # bash | sh | powershell (default: bash on Linux, powershell on Windows)
    families: [debian]                # optional: debian | rhel | alpine | windows
    path: scripts/docker-log-limits.sh   # relative to the plan; or inline: |
    roles: [client]
    hosts: []
    env:
      LOG_MAX_SIZE: 50m
      API_TOKEN: "!enc:v1:aes-gcm:..."
    programs: []                      # names of programs: a new version runs the script again
    timeout: 600                      # seconds (default 600)
    always: false                     # true: run on every apply
```

Do not format a disk in a script: use the [`storage` block](storage.md), which never formats a disk that has something on it.

A script runs as root, and on Windows as the administrator of the connection. It runs with its `interpreter` and under its `timeout`. If its exit code is not zero, the node fails.

[Windows nodes](windows.md#scripts) describes how a script runs on a Windows node: the environment file, the exit code and the timeout.

### The interpreter and the system of the node

A script is written for Linux or for Windows. `bash` and `sh` run on Linux nodes, and `powershell` (Windows PowerShell 5.1, `powershell.exe`) runs on Windows nodes. If the interpreter of a script is for the other platform, the node skips the script without a warning. So Linux nodes skip a `powershell` script, and Windows nodes skip a `bash` or `sh` script.

Without `interpreter`, a script runs with `bash` on Linux nodes and with `powershell` on Windows nodes. So a plan with Linux and Windows nodes must tell which of them a script is for. `validate` refuses a script without `interpreter` and `families` if its `roles` and `hosts` select nodes of both platforms. Set `interpreter`, or set `families` to `[windows]` or to Linux families.

`families` limits a script to the nodes of those families, and other nodes skip it. The families must fit the interpreter, so these are errors of `validate`:

- `interpreter: bash` or `sh` with `families: [windows]`.
- `interpreter: powershell` with a Linux family.
- `families` with `windows` and a Linux family, without an interpreter.

`interpreter: sh` runs the script with the `/bin/sh` of the node: dash on Debian and Ubuntu, bash on RHEL, busybox ash on Alpine. Write such a script without bash features.

If a node has no bash, a `bash` script is an error of that node before anything is changed. Alpine has no bash unless `host_packages.apk` installs it. Set `interpreter: sh`, or install `bash` with `host_packages`, which helps only the scripts after `pre_install`.

### The environment of a script

The deployer writes the environment variables to a private file, which the script runner reads and which is deleted afterwards. On Linux the file has mode 0600. On Windows it is in a directory that only the Administrators and SYSTEM can open. The variables never appear on a command line.

### When a script runs again

After a successful run, the deployer stores a SHA-256 of the script, its environment and the digests of its `programs`. The file is `/var/lib/norca-deployer/scripts/<name>.sha256`, or on Windows `C:\ProgramData\norca-deployer\scripts\<name>.sha256`. The script runs again only when one of these changed, or with `always: true`. Write your scripts so that a second run is harmless anyway.

`programs` names [programs](#programs) of the plan that the script works with. The script then runs again when one of them has a new version on the node, or is not there anymore.

## Validation

`validate` and `plan` check:

- Package names and versions, with the Debian rules in `apt`, the RPM rules in `dnf` and the apk rules in `apk`.
- Repository names, URIs and base URLs (`http` or `https` only), suites, components, architectures and pin expressions.
- dnf priorities and package filters.
- apk keys and their names, and the tagged repositories of apk packages.
- Script names, interpreters, families and the names of environment variables.

Because of these checks, no value of the plan can inject shell commands or repository options. The values of script environments are not restricted. They are quoted for the shell, or as PowerShell literals on Windows, and reach the script as they are.

`apply` decides from the facts of the nodes which block each node takes. `validate` only warns about a plan that works only if every Linux node uses one of the package managers that have a block (see [Which block a node takes](#which-block-a-node-takes)).

## Privileges

If the SSH user is not root, set `connection.become: true`. The user then needs passwordless `sudo` or `doas` (`connection.become_method`), or `sudo` with `become_password`. Alpine often has only `doas`, with the rule `permit nopass <user> as root`.
