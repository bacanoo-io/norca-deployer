# Machines of the node scaling operator

This page describes what a machine must have so that the node scaling operator can make it a node of the cluster, how one install script that is generated from the plan puts it there, and where the keys of such a node are.

The node scaling operator (`norca-nodescaler` of `norca-platform`) asks a provider for new machines. It gives each machine a bootstrap, which is a cloud-init document with the configuration and the identity of the node. The bootstrap does not install anything. It expects that the machine already has the agent and what the agent needs.

[Node groups](https://bacanoo-io.github.io/norca-doc/docs/features/node-scaling/nodegroup/) describes the node groups themselves.

## What a scaled machine needs

A scaled node is a Linux client of the plan. Before its bootstrap runs, the machine needs:

| What | Where (plan defaults) | From |
| --- | --- | --- |
| The `norca` binary of the release (the musl build on Alpine) | `paths.linux.bin_dir` (`/usr/local/bin/norca`) | `release` |
| The CNI plugins | `paths.linux.cni_bin_dir` (`/opt/cni/bin`) | `cni`, if `cni.install` is true |
| `norca-join`, for nodes that make their own key | `node_scaling.machine.join_binary` (`/usr/local/bin/norca-join`) | `node_scaling.machine.join_download`: a release of norca-platform (`source: official`) or a file of your own. The binary of the release is static, so it runs on Alpine and on the glibc distributions. Build a file of your own with `CGO_ENABLED=0`, so that it is static and runs on Alpine too |
| The directories: bin `0755`, config `0750`, data `0750`, log `0750`, tls `0700`, CNI bin and config `0755` | `paths.linux` | The modes are the same as those of `apply` |
| The service of the agent, enabled but not started | `/etc/systemd/system/norca.service`. On Alpine, the OpenRC service `/etc/init.d/norca` in the default runlevel | The service that `apply` writes, with `tuning.file_descriptor_limit` and the stop timeout of `drain_on_shutdown` (see [Draining on shutdown](node-labels-and-pools.md#draining-on-shutdown)) |
| The host packages of a client (Docker, for example) | APT (Debian, Ubuntu), dnf (RHEL, Rocky Linux, AlmaLinux) or apk (Alpine) | `host_packages.apt`, `host_packages.dnf` and `host_packages.apk` with the role `client` (or no role) |
| The sysctl tuning and the kernel modules | `/etc/sysctl.d/99-norca-production.conf`, `/etc/modules-load.d/norca-bridge.conf` | `tuning.apply_sysctl` |
| The names of the `hosts` section, in a section of their own | `/etc/hosts` | `hosts` (see [Names in /etc/hosts](networking-and-tuning.md#names-in-etchosts)) |
| A TPM 2.0, only for keys in the TPM (`join_key_store` of the operator `tpm` or `auto`) | `/dev/tpmrm0` | The machine: a virtual TPM in a cloud (Google Shielded VM, Azure Trusted Launch, AWS NitroTPM), the firmware TPM on hardware |

The configuration (`norca.hcl`), the certificate of the cluster CA and the certificate of the node are not in this list. The configuration and the certificate of the node belong to one node, the cluster CA is the same for all nodes, and the bootstrap writes all three (see [What the bootstrap writes](#what-the-bootstrap-writes)).

The firewall is not in the list either. A scaled machine gets its network rules from the security group of the cloud or from its image. The Variable `nodescaler/network/<region>` has the ranges of the region (`cluster_cidrs` and `api_cidrs` of `tuning.firewall`), and the node scaling operator checks the network of a node group against them.

`apply` writes the Variables of the node scaling operator into the namespace `node_scaling.namespace`. The default is `norca-system`, where the `nodescaler-operator` module runs and reads them.

## One script, two modes

`norca-deployer node-scaling install-script` prints a POSIX `sh` script that installs everything in the table above. The script has the same steps that `apply` runs over SSH on the nodes of its inventory, written as shell code: the names in `/etc/hosts`, the packages, the tuning, the DNS forwarding, the directories, the binary, the CNI plugins and the unit.

The key `node_scaling.machine.install` of the plan decides when the script runs:

- `image` is the default. When you build the image of the provider, with Packer or by hand, run the script. Every machine of the image then starts with everything in place and needs no download at boot.
- With `boot`, `apply` writes the script into the bootstrap Variable `nodescaler/bootstrap/<region>` (item `install_script`). The bootstrap writes it to `/usr/local/sbin/norca-node-install.sh` (mode `0700`) and runs it first, before it starts `norca-join` or the agent. The machine then downloads the release, the CNI plugins and `norca-join` at its first boot, so it must be able to reach the download URLs. A plain image of the distribution is enough.

```yaml
node_scaling:
  enabled: true
  machine:
    install: image            # image (default) | boot
    arch: amd64               # the architecture of the boot script
    join_binary: /usr/local/bin/norca-join
    join_download:            # a release of norca-platform
      source: official
      version: v0.1.0
      # or a file of your own:
      # url: https://downloads.example.com/norca-join/v0.3.0/norca-join_linux_amd64
      # checksum_sha256: 9f2c...  # 64 hex characters
```

The [configuration reference](configuration.md#node_scaling) describes the keys.

`boot` has limits that `image` does not have:

- The machine must be able to download the release and the CNI plugins. So `release.source` must be `official`, `custom-url` or `host-package`, and `cni.source` must not be `local-path`. The deployer refuses `local-path` with `boot`.
- With `boot`, the password of a repository travels in the user data of every machine. So the deployer refuses an APT or dnf repository with `auth` that a scaled client gets (`... has auth, and at boot the credentials would travel in the user data of every machine; use install: image (or limit the repository to roles: [master])`). A repository with `roles: [master]` is not in the script, and apk repositories take no credentials at all.
- One region has one bootstrap Variable, so the script is for one architecture (`node_scaling.machine.arch`). Machines of another architecture need an image that you build with `install-script --arch`. A `join_download.url` is the `norca-join` of `node_scaling.machine.arch`, so `install-script --arch` refuses it for another architecture. Use `join_download.source: official` then, or a plan with that `arch` and the URL of its build.
- The script travels in the user data, base64 encoded. Repositories with their keys, and several blocks (`apt`, `dnf`, `apk`) in one plan, make it larger. A cloud with a small limit for the user data (16 KB on some) may need `image`.

### The address of a scaled machine

An agent tells the servers an address of its machine. By default, this is the first private address that it finds. On a machine with two networks, that can be the wrong one. If the plan has the range of the cluster network, the agent takes the address in this range, whatever the name of the card is:

```yaml
network:
  cluster_network: 10.8.0.0/16     # for the nodes of the inventory and for the scaled machines
node_scaling:
  enabled: true
  machine:
    install: boot
```

`apply` writes the range into the agent configuration of the bootstrap Variable. Machines that exist already keep their configuration. The other keys of `network` for a card (`interface_prefix`, `interface_suffix`, `vpn`) do not reach a scaled machine.

There is one range for all scaled machines. So the machines that the operator makes must have their addresses in this range, in each datacenter.

The deployer cannot ask a machine that does not exist yet, so the agent looks for the address when it starts. Two things can go wrong:

- No address is in the range, for example because the private network comes up later. The agent takes no other address. It stops with the message `this machine has no address in the network 10.8.0.0/16`, and its service starts it again after 5 seconds, until there is an address in the range. The message is in the log of the service `norca`.
- Addresses in the range are on more than one card. The agent then takes the first one in the order of the system. For a node of the inventory, the deployer stops in this case. So choose a range that only one network of the machine has. The [bridges for containers](networking-and-tuning.md#the-address-of-a-node), such as `docker0`, do not count.

With `install: boot`, the script looks for the address too and writes into its log what it found. This is `the address of this machine in the cluster is 10.8.0.21 (enp7s0)`, or a warning with all addresses of the machine. A script for an image does not look, because the machine that builds the image is another one.

### Generate the script

```shell
norca-deployer node-scaling install-script -c cluster.yaml > norca-node-install.sh
norca-deployer node-scaling install-script -c cluster.yaml --arch arm64 > norca-node-install-arm64.sh
```

The script is the whole output on stdout. The deployer only resolves the URLs and the SHA-256 digests of the files, and the machine downloads the files itself. The URLs are the same as for `apply` (`release.download_base_url`, `cni.download_base_url`).

The digests are those of `release.checksums_sha256` and `cni.checksums_sha256` for the platform of each archive: `linux_amd64`, `linux_amd64_musl` for the Alpine family, `linux_arm64` with `--arch arm64`, and so on. The Debian and the RHEL family take the same release archive (glibc), and the Alpine family takes another one (musl). If a script is for Alpine and for one more family, the deployer refuses the single `release.checksum_sha256`, with an error that names the map. The single digest works for a script that needs one archive.

If the plan has no digest for a platform, the deployer downloads the checksum file of the release (`norca_<version>_SHA256SUMS`, `cni-plugins-linux-<arch>-<version>.tgz.sha256`) and writes the digest into the script. So the machine checks the archive against a digest that the deployer chose. `norca-join` of `join_download.source: official` is checked in the same way, against `norca-platform_<version>_SHA256SUMS`.

The same plan always gives the same script, so `apply` writes the bootstrap Variable again only when the plan changes.

This is an example with Packer:

```hcl
provisioner "file" {
  source      = "norca-node-install.sh"
  destination = "/tmp/norca-node-install.sh"
}
provisioner "shell" {
  inline = ["sudo sh /tmp/norca-node-install.sh"]
}
```

### What the script does

The script runs as root under `set -eu` in `sh` (dash, bash or busybox ash). It is idempotent: it writes a file only when the content or the mode of the file differs, and a second run changes nothing. Such a run ends with `done: nothing to change`.

First, the script finds out the family of the machine from `/etc/os-release`. It looks at `ID` and then at `ID_LIKE`, as `apply` does over SSH. Then it runs the steps for the packages and for the service of that family. It has the steps of the families on which `apply` can install a client:

- the Debian family (Debian, Ubuntu), with `host_packages.apt`,
- the RHEL family (RHEL, Rocky Linux, AlmaLinux), with `host_packages.dnf`,
- the Alpine family, with `host_packages.apk` and OpenRC.

The script leaves out a family that `apply` refuses with the same plan:

- If the block of a family is missing while another block has packages for the clients, the script has no steps for this family.
- If `consul.dns_forwarding` needs systemd-resolved (`method: systemd-resolved` or `docker: true`), the script has no steps for the Alpine family.

If the plan leaves no family, `install-script` ends with an error.

On a machine of a family that it has no steps for, the script stops before it changes anything: `this script has no install for rocky (family rhel); it installs on the families: debian`. It also stops on a version that is older than those on which `apply` installs. The oldest ones are Debian 11, Ubuntu 20.04, RHEL and its rebuilds 9, and Alpine 3.22 (see [Supported operating systems](getting-started.md#supported-operating-systems)). The script gives the same reason as `apply`: `this machine is not supported: it runs debian 10, but Debian is supported from version 11: ...`.

If the tuning or the `norca` binary of a family differs from that of the others, it is in a function of that family. On Alpine, these are the tuning of OpenRC and the musl build.

If the plan has a `hosts` section, the script first writes its names into `/etc/hosts`, because the package repositories can need them. Then it does these steps in this order:

1. It installs the host packages of a client, with the package manager of the family:
   - `host_packages.apt`: the script writes the keyring, the deb822 source, the pin and the credentials of each repository. Then it runs `apt-get update` and `apt-get install`. While `update_cache` is on, it does this on every run, as `apply` does. Otherwise it does this only when a package is missing or does not have its version. It sets the holds with `apt-mark hold` and `unhold`, and it checks the installed versions.
   - `host_packages.dnf`: the script writes the key and the repository file of each repository, and runs `dnf makecache` for a repository when they changed. `dnf install` installs the packages that are missing or do not have their version. If a package is held, the script also installs the versionlock command. Then it sets the holds and checks the installed versions.
   - `host_packages.apk`: the script writes the keys and `/etc/apk/repositories.d/norca.list`, and runs `apk update` when they changed. It deletes the keys of dropped repositories. `apk add` installs the packages that are missing, do not have their version or have no world entry, which is the hold of apk. Then the script checks the installed versions.

   The script writes the same files as `apply`. It cannot download a package from a local `.deb`, `.rpm` or `.apk` file. It checks that such a package is installed, and otherwise tells you to install it into the image first.

   On Alpine, the script then prepares the init system as `apply` does (see [Host packages and scripts](host-packages-and-scripts.md)), with or without `tuning.apply_sysctl`. It reads the dependencies of the OpenRC services again (`rc-update -u`). If no cgroup file system is mounted, it puts the `cgroups` service into the `sysinit` runlevel and starts it. If OpenRC does not run, as in an image that is built in a container, the script only puts the service into the runlevel. The cgroups are then mounted at the next boot, and the script prints a warning.
2. It does the sysctl tuning. It writes the modules file (`/etc/modules-load.d/norca-bridge.conf`), so that the modules load at boot, and the sysctl file. Then it runs `modprobe` and `sysctl --system`. If a module cannot be loaded now, the script warns. If `sysctl --system` fails, the script stops with an error, except where `/proc/sys` cannot be written. There, as in an image that is built in a container, it only warns, because systemd applies the files at the next boot.

   On Alpine, the script writes the same files, which the `modules` and `sysctl` services of OpenRC read at boot, and applies them with `sysctl -p`. If the machine does not have a sysctl key, or if the key is read-only there (a container), the script warns. If the `modules` and `sysctl` services are in no runlevel, it puts them into the boot runlevel.

   If `consul.dns_forwarding` is enabled, the script also sets up the DNS forwarding of the consul domain. It writes the POSIX `sh` script that `apply` runs on the nodes of the inventory to `/var/lib/norca-deployer/consul-dns.sh` and runs it (see [DNS of the hosts](networking-and-tuning.md#dns-of-the-hosts-the-consul-domain)). The lines of this second script are logged as `consul.dns_forwarding: ...`. It drives the init system of the family of the machine: systemd on Debian and RHEL, OpenRC on Alpine (dnsmasq, with `rc-service`). If a machine has neither systemd-resolved nor dnsmasq, the install script stops with the error that `apply` gives.

   If the init system does not run, as in an image that is built in a container, the DNS forwarding differs in these points:
   - The script chooses the resolver by its enabled unit, and on Alpine by dnsmasq in a runlevel.
   - It does not check `/etc/resolv.conf`, and it restarts nothing.
   - With `docker: true`, it leaves the containers out if `docker0` is missing, and warns.

   The install script does not run the `scripts` of the plan. So when you build an image of an Alpine machine for a plan with this DNS forwarding, install dnsmasq (`apk add dnsmasq`) and run the script of [Alpine: dnsmasq](networking-and-tuning.md#alpine-dnsmasq) before the install script.
3. It makes the directories with the modes above, and `/var/lib/norca-deployer` (`0700`). It also makes the directories of the host volumes in the client settings, as `apply` does on a client of the inventory. These are the directories of `native_app_volumes`, and those of `custom_host_volumes` with their `mode` and `owner`. Without `mode`, a new directory gets `0755` and an existing one keeps its mode.
4. It installs the `norca` binary. It downloads the release archive (on Alpine the `_musl` archive), checks its SHA-256, extracts `norca` and installs it. A marker with the digests of the archive and of the binary skips the download on the next run. If the binary changed since then, the script still replaces it.
   - With `release.source: local-path`, the build of the image names the file in `NORCA_BINARY`. This is the binary or a `.tar.gz` release archive. If `release.checksums_sha256` has a digest for the platform of the family, the script checks the file against it. If all families of the script take the same file, the digest can also be in `release.checksum_sha256`.
   - With `release.source: host-package`, the package installs the binary. If the binary is not in the bin directory, the script makes a link to it there. It also checks that the binary is executable.
5. It downloads the CNI plugins, checks them and unpacks them into `cni_bin_dir`, with the same marker file as `apply` (`.norca-deployer-cni.sha256`). With `cni.source: local-path`, the build of the image names the archive in `NORCA_CNI_ARCHIVE`.
6. It installs `norca-join` from `join_download` and checks it against its digest. With `source: official`, the file is `norca-join_<version>_linux_<arch>` of the release of norca-platform, and the digest is the one in `norca-platform_<version>_SHA256SUMS`. The deployer downloads this checksum file when it writes the script. It does so only once, because the file is then cached in the state directory. Every family gets the same static binary. Without `join_download`, the script warns if `join_binary` is missing and says how to provide it. If the node scaling operator has no join endpoint, it makes the key of the node itself, and the node does not use `norca-join`.
7. It writes the unit `norca.service`. Then it runs `systemctl daemon-reload`, if systemd runs and the unit changed, and `systemctl enable`. It does not start the agent. The bootstrap or `norca-join` starts the agent when the configuration and the certificate exist. If there is no `systemctl`, as in an image that is built in a container, the script enables the unit with the link `/etc/systemd/system/multi-user.target.wants/norca.service` and says so. `systemctl enable` creates the same link. On Alpine, the script writes the OpenRC service `/etc/init.d/norca` and runs `rc-update add norca default`. Without `rc-update`, it makes the link `/etc/runlevels/default/norca`.
8. On RHEL, it restores the SELinux labels of what it wrote with `restorecon`, as `apply` does (see [SELinux](host-packages-and-scripts.md#selinux)). It does this only if the run changed something and `getenforce` says that SELinux is not disabled. Under SELinux enforcing, the script warns once at its start that Norca under SELinux enforcing is not verified yet.

The downloads use `curl`, or `wget` if there is no `curl` (the `wget` of busybox on Alpine). The script needs no `bash` and no `cmp`. It needs `sha256sum`, `tar`, `install`, `base64`, `find`, `stat` and `mktemp`, from GNU coreutils or busybox. A minimal RHEL image and Alpine have all of them. It needs `apt-get`, `dnf` or `apk` only if there are host packages.

The bootstrap of the node scaling operator works on Alpine machines too, because it decides at boot between systemd and OpenRC (see [systemd or OpenRC](#systemd-or-openrc-decided-at-boot)). An Alpine image needs a cloud-init of its own. This is the `cloud-init` package of Alpine, or tiny-cloud, which is the bootstrapper of the Alpine cloud images.

This is a part of a generated script, with the defaults of the plan and `install: image`:

```sh
#!/bin/sh
# The install script of a scaled Norca node, generated by norca-deployer
# (node-scaling install-script) from the plan of cluster prod, region eu.
# Do not edit: generate it again when the plan changes.
...
set -eu
umask 022
...
# The family of this machine: the script has the steps of these families.
os_id=$(os_release ID)
os_family=$(family_of "$os_id" "$(os_release ID_LIKE)")
case $os_family in
debian | rhel) log "family $os_family (${os_id})" ;;
*) die "this script has no install for ${os_id:-this system} (family $os_family); it installs on the families: debian, rhel" ;;
esac
os_problem=$(os_too_old "$os_id" "$os_family" "$(os_release VERSION_ID)")
[ -z "$os_problem" ] || die "this machine is not supported: $os_problem"
...
# directories
ensure_dir '/usr/local/bin' 0755
ensure_dir '/etc/norca.d' 0750
...
ensure_dir '/var/lib/norca-deployer' 0700

# The norca binary (v0.3.0)
# norca binary
if ! {
[ -f '/var/lib/norca-deployer/norca-release.sha256' ] && [ -f '/usr/local/bin/norca' ] &&
  [ "$(cat '/var/lib/norca-deployer/norca-release.sha256')" = "4b0c...e1d2 $(sha256_of '/usr/local/bin/norca')" ]
}; then
fetch 'https://github.com/bacanoo-io/norca/releases/download/v0.3.0/norca_0.3.0_linux_amd64.tar.gz' "$work/norca.tar.gz"
verify "$work/norca.tar.gz" '4b0c...e1d2'
norca_src=$(extract_binary "$work/norca.tar.gz" norca)
put_file '/usr/local/bin/norca' 0755 <"$norca_src"
...
  changed=1
fi
...
case $os_family in
debian) service_debian ;;
rhel) service_rhel ;;
esac
```

## What the bootstrap writes

The node scaling operator renders one cloud-init document for each machine. The paths come from the bootstrap Variable (`tls_dir`, `config_file`, `service`), which `apply` fills from `paths.linux` of the plan. With the defaults they are `/etc/norca.d/tls`, `/etc/norca.d/norca.hcl` and `norca`.

In basic mode, the node scaling operator makes the key of the node. The bootstrap writes these files:

| File | Mode | Content |
| --- | --- | --- |
| `<tls_dir>/ca.pem` | `0644` | The cluster CA |
| `<tls_dir>/client.pem` | `0644` | The certificate of the node and the node CA |
| `<tls_dir>/client-key.pem` | `0600` | The key of the node |
| `<config_file>` | `0640` | The agent configuration of the node |
| `/usr/local/sbin/norca-node-install.sh` | `0700` | The install script, only with `install: boot` |

Then `runcmd` runs the install script, if the plan has `install: boot`. After that it enables and starts the service `norca` (see [systemd or OpenRC](#systemd-or-openrc-decided-at-boot)).

In join mode, the node scaling operator serves its join endpoint, and the key stays on the node. The bootstrap writes these files:

| File | Mode | Content |
| --- | --- | --- |
| `<tls_dir>/ca.pem` | `0644` | The cluster CA |
| `<config_file>` | `0640` | The agent configuration of the node, with the meta `norca.identity = "join"` |
| `<config dir>/norca-join.json` | `0600` | The configuration of `norca-join`, with the one-time token |
| `/etc/systemd/system/norca-join.service` | `0644` | The unit of `norca-join`, with `ExecStart=<join_binary> run -config <config dir>/norca-join.json`. It is restarted 10 seconds after it ended |
| `/etc/init.d/norca-join` | `0755` | The OpenRC service of `norca-join`, with the same command under `supervise-daemon`. It is started again 10 seconds after it ended, and its output is in syslog |
| `/usr/local/sbin/norca-node-install.sh` | `0700` | The install script, only with `install: boot` |

Then `runcmd` runs the install script, if the plan has `install: boot`. After that it enables and starts the service `norca-join`.

`norca-join` makes the key, gets the certificate from the endpoint, and writes `client.pem` and `client-key.pem` into `tls_dir`. Then it enables and starts the service of the agent with the same init system. After each renewal it sends the agent `SIGHUP`, with `systemctl kill --signal=HUP` or with `rc-service norca reload`. The OpenRC service that the install script writes has the second command.

### systemd or OpenRC, decided at boot

One document works for every family of the install script, because the last line of `runcmd` finds the init system when the machine boots. It is one line of POSIX `sh`:

```sh
if [ -d /run/systemd/system ]; then rm -f /etc/init.d/norca-join && systemctl daemon-reload && systemctl enable --now norca-join; elif command -v rc-service >/dev/null 2>&1; then rc-update add norca-join default && rc-service norca-join start; else echo "norca bootstrap: neither systemd nor OpenRC runs on this machine: norca-join is not started" >&2; exit 1; fi
```

- If `/run/systemd/system` exists, systemd runs, as on Debian, Ubuntu, RHEL and its rebuilds. The line then runs `systemctl daemon-reload` and `systemctl enable --now`. In join mode it deletes the OpenRC service `/etc/init.d/norca-join` first, because `systemctl enable` hands a script of `/etc/init.d` with the name of the unit to `update-rc.d`, which refuses a script without an LSB header.
- If systemd does not run and `rc-service` is there, as on Alpine, the init system is OpenRC. The line then runs `rc-update add <service> default` and `rc-service <service> start`.
- If the machine has neither, the line fails with the message above, and cloud-init reports the error of `runcmd` (`cloud-init status --long`, `/var/log/cloud-init-output.log`).

Basic mode has the same line for `norca`, but it deletes nothing. `norca-join` decides in the same way when it starts the agent. On a machine with neither systemd nor OpenRC it does not join, so the one-time token stays unused.

The entries of `runcmd` are shell lines (YAML strings) and not the list form `[cmd, arg]`, so both bootstrappers of Alpine images run them:

- cloud-init (the `cloud-init` package, version 24.3 on Alpine 3.22) runs them in its `sh` script and handles the whole document. The document passes `cloud-init schema`.
- tiny-cloud (version 3.2 on Alpine 3.22), the bootstrapper of the Alpine cloud images, runs each line with `sh -c` and writes the files of `write_files` (with `b64` content and `permissions`). It does not read `hostname`, so the machine keeps the host name of its metadata. The agent configuration names the node, so the node name is the same in both cases.

### The configuration of norca-join

This is an example of `norca-join.json`:

```json
{
  "instance": "ns-ng-scaled-3-1",
  "region": "ns",
  "urls": ["https://10.77.1.11:8490", "https://10.77.1.13:8490"],
  "endpoint": "spiffe://lab.norca/region/ns/nodescaler/join",
  "token": "<one-time token>",
  "ca_file": "/etc/norca.d/tls/ca.pem",
  "cert_file": "/etc/norca.d/tls/client.pem",
  "key_file": "/etc/norca.d/tls/client-key.pem",
  "state_file": "/etc/norca.d/tls/norca-join.state",
  "service": "norca",
  "key_store": "auto"
}
```

- `urls` are the join endpoints. `norca-join` tries them in this order.
- `endpoint` is the only name that the certificate of an endpoint may have. Without SPIFFE it is `spiffe://no-spiffe.invalid/...`.
- `token` is the one-time token. It is removed after its use.
- `state_file` keeps the endpoints that the node scaling operator named last, and the time when the certificate was issued.
- `service` is the unit that `norca-join` starts, and to which it sends `SIGHUP` after a renewal.
- `key_store` says where the key is made: `file`, `tpm` or `auto`. If it is missing, `file` is the default. The node scaling operator sets it from its `join_key_store` or from the `join.key_store` of the group.

### A key in the TPM

With `tpm`, or with `auto` on a machine that has `/dev/tpmrm0`, `norca-join` makes the key in the TPM 2.0 of the machine. `client-key.pem` is then a TSS2 key file (`-----BEGIN TSS2 PRIVATE KEY-----`) that only this TPM can load, and the agent signs with the TPM. This works on Linux only.

The install script needs nothing more for this, no TPM tools and no package. The units of `norca-join` and of the agent run as root, which can open `/dev/tpmrm0`. If an image runs the agent as another user, it must give this user access to the device (the group `tss` on most distributions).

## Where the keys are

| Key | Where | Who can read it |
| --- | --- | --- |
| The key of a node, basic mode | The node scaling operator makes it. It travels in the user data to the provider and stays in the user data of the machine in the cloud. On the node it is `<tls_dir>/client-key.pem`, `0600`, root | The root user of the node, and whoever can read the user data of the machine. This is the cloud account, and any process on the machine that can reach the metadata service, unless the cloud blocks it |
| The key of a node, join mode | `norca-join` makes it on the machine, and it never leaves the machine | The root user of the node |
| The key of a node, join mode with the TPM | It is made in the TPM 2.0 of the machine and never leaves the TPM. `<tls_dir>/client-key.pem` is a blob that only this TPM can load | Nobody. The root user of the node can sign with it while it runs on the machine, but cannot copy it |
| The key of the node CA of the region | The bootstrap Variable `nodescaler/bootstrap/<region>` (item `node_ca_key`), encrypted at rest in Raft like every Variable | The job of the node scaling operator. Give the namespace of the Variable to the node scaling operator only. This is `node_scaling.namespace`, by default `norca-system`, the namespace of the operator modules that `apply` creates |
| The key of the cluster root CA | Only with the deployer (`certs/` next to the plan), encrypted with the master key if there is one | Whoever runs the deployer with the master key |

The node CA can sign only client certificates of its region, so a stolen key of the node CA cannot make a server. This protects the servers only while `security.verify_server_hostname` is on, which is the default.

There is no revocation, so the validity of a node certificate (and of the node CA) limits what a stolen key is worth. A certificate of join mode lives 7 days by default, and it is renewed on the node.

## When the cluster CA is replaced

During a [rotation of the cluster CA](ca-rotation.md), each `apply` writes the CAs of its step into the bootstrap Variable. New machines have them from the start, and `ca.pem` then has two certificates for a time. A machine with `norca-join` gets them with its next certificate. A machine without `norca-join` keeps its files, so its node group has to replace it.

The rotation waits for all these machines before it goes on. [Machines of node scaling](ca-rotation.md#machines-of-node-scaling) says how long this takes, how to have the machines replaced at once, and what to do with machines that the operator never replaces.

## A container node is not a machine

The docker provider of `norca-platform` runs each node as a container on one host. It mounts `norca` and `norca-join` from the host and does not run the install script or `runcmd`. That is enough for a lab, but it is not the isolation of a machine:

- The root user and the members of the `docker` group of the host can read the key of every container node. In basic mode they read it from the files that the provider writes on the host, and in join mode from inside the container (`docker exec`, `docker cp`).
- The containers run `--privileged`, because the agent of a client needs it. A workload that breaks out of its container reaches the host.
- A container has no TPM of its own, but a privileged container sees the devices of the host. On a host with a TPM, `auto` and `tpm` make the keys of the container nodes in the TPM of the host, which all of them share. On a host without a TPM, `auto` keeps the keys in files and `tpm` does not join.
- A cloned container, for example one from `docker commit` that runs again, carries the identity of its node. The node scaling operator sees a second ready node with the name of an instance. It reports this node as foreign and makes it ineligible for new work, but the certificate of the node stays valid until it expires.

Use the docker provider for labs and hosts that you trust. In a cloud, each node is a machine of its own. It starts from an image that was built with the install script, or the script installs it at boot.
