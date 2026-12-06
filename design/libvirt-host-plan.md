# libvirt on the Hosts Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Build the `libvirt` block of the deployer plan. It prepares the VM hosts for Norca's built-in VM driver: the libvirt library, the daemon with QEMU/KVM, RBD support, development headers, and live migration over TLS with a libvirt CA per region.

**Architecture:** The new package `internal/platform/libvirt` holds the per-family table (packages, units, paths, shipped defaults), the steps (units, config files, TLS files), configuration-key editing done in Go on the deployer side, the record kept on the node, and the parser of migration jobs. `pkg/plan` gets the block and the per-node override. `internal/engine` wires it in:
- the static checks in `checkNodeFacts`;
- the migration addresses resolved before `prepareAll`;
- the libvirt packages merged into `packageSelection`, with a candidate check inside the install step;
- a libvirt step after the init-system step;
- the firewall `Extra` rules;
- the libvirt CA per region beside `pki.go`;
- the removal, including in `decommission`.

**Tech Stack:** Go (module `github.com/bacanoo-io/norca-deployer`), `github.com/bacanoo-io/norca-pki` v0.3.1 for certificates, `gopkg.in/yaml.v3`, POSIX sh step scripts (`internal/platform/step`), Docker containers for the system tests, and the Hyper-V lab (`norca-lab`).

**Spec:** `design/libvirt-host-design.md` at `34ded59`, section 12 "Decisions (2026-12-05)" included. Read it before every task; section numbers below (§) refer to it.

## Global Constraints

- **Go skills:** load `cc-skills-golang:golang-how-to` first, then the skills it names (testing, error handling, safety; code style for every task).
- **Commits:** `git commit -s` (the commit-msg hook also adds the sign-off). The message says what changed and why, and names the failing check and its cause for a fix. It ends with a `Manually reviewed: <what you checked>` line and `Co-Authored-By: Claude Opus 5.5 <noreply@anthropic.com>`. Write the message to a file and use `-F`.
- **Staging:** stage by path, never `git add -A` or `git add .`. Files under `design/` need `git add -f` (the directory is in `.gitignore`).
- **Wording:** never mention patents, legal reasons or other products or companies' plans in code, docs, commits or tests. Never link `norca/design/` files.
- **No Ceph library anywhere:** no `librbd-dev`, `librbd-devel`, `ceph-dev`, `ceph-common`, and no Go module of Ceph. RBD comes only through libvirt's RBD storage backend and QEMU's RBD block driver (§1, §4.1).
- **Containers:** every `docker run` gets `--cpus 8`.
- **Avast:** Avast intercepts TLS on this machine. For downloads inside a container, mount `C:/Users/rawen/AppData/Local/Temp/claude/s/058172157380/scratchpad/avast-root.pem` read-only and trust it:
  - Debian/Ubuntu: copy it to `/usr/local/share/ca-certificates/avast-root.crt`, then `update-ca-certificates`; apt over plain-HTTP mirrors does not need it;
  - RHEL family: copy it into `/etc/pki/ca-trust/source/anchors/`, then `update-ca-trust`;
  - Alpine: append it to `/etc/ssl/certs/ca-certificates.crt`;
  - Go TLS tests: run in a Linux container with `SSL_CERT_FILE` pointing at it.
- **No `make`** in Git Bash: run the Makefile's commands directly (`go test -count=1 ./...`, `go vet ./...`, `gofmt -l .`, `golangci-lint run ./...`).
- **Python edits:** if a script edits files, open them with `newline=''` (no CRLF); check `git diff --stat`.
- **Inventory nodes only.** Scaled machines get nothing; no changes to `internal/engine/machine*.go` (§12 Q9).
- **The libvirt step never restarts the Norca agent** (§6.2, Q2). It never aborts a migration (§6.4).
- **Exact values from the spec:**
  - ports 16514 and 49152-49215;
  - marker `/var/lib/norca-deployer/libvirt-restart-pending`;
  - record `/var/lib/norca-deployer/libvirt`;
  - CA files `certs/libvirt-ca-<region>.pem` and `certs/libvirt-ca-<region>-key.pem`;
  - DN `CN=<hostname or host>, OU=libvirt-<region>, O=<metadata.name>`;
  - QEMU TLS directory `/etc/pki/qemu`;
  - minimum versions for the block: Debian 12, Ubuntu 22.04, RHEL 9, Alpine 3.22.
- **Do not push.** Do not merge into `main`. Work on branch `feat/libvirt-host` in `E:/orchestrate/wt/dep-libvirt` (deployer tasks 1-11). Task 12 works in a norca-lab worktree.

## Review Focus

1. **An operator-written active key with the shipped default value but other spacing or quoting** must count as the shipped default, not as a conflict. Examples: `migration_port_min=49152`, `migration_address = '0.0.0.0'`, a trailing comment. Test: `TestEditKeysShippedDefaultSpellings` (Task 5).
2. **A VM host whose migration address changes between applies** (a new interface IP, or the override edited) must get a new certificate. The same apply must update the firewall sources on every peer. Test: `TestMigrationAddressChangeReissuesAndUpdatesPeers` (Task 7).
3. **Removal while a migration runs on the host** (the host taken out of `hosts`, or `migration.enabled: false`) must defer the daemon restart and the listener stop exactly as a configuration change does, never cut the migration, and finish on the next apply. Test: `TestRemovalDefersWhileMigrating` (Task 9).
4. **An apply interrupted after the packages and before or inside the libvirt step:** the next apply must complete the step. The record must list only what was really written. Removal must not touch files the record does not name. Test: `TestRecordWrittenBeforeEachChange` (Task 3) and `TestRemovalOnlyRecordedPaths` (Task 9).
5. **A node with only `host` (an IP) and no `hostname`:** the CN is the IP, the SANs carry it, and `tls_allowed_dn_list` still matches the region's glob. Test: `TestHostCertificateWithoutHostname` (Task 6).

---

## File Structure

| File | Responsibility |
| --- | --- |
| `pkg/plan/libvirt.go` (+ `libvirt_test.go`) | `LibvirtConfig`, `LibvirtMigration`, `NodeLibvirt`; selection helpers; `validateLibvirt`, `libvirtWarnings` |
| `pkg/plan/types.go` | field `Libvirt *LibvirtConfig` on `DeploymentPlan`, `Libvirt *NodeLibvirt` on `NodeConfig` |
| `pkg/plan/loader.go` | `Validate` calls `validateLibvirt`; `Warnings` appends `libvirtWarnings` |
| `internal/platform/libvirt/table.go` (+ test) | the per-family table: packages per option, units, paths, QEMU group, server config file, shipped defaults; version support |
| `internal/platform/libvirt/record.go` (+ test) | the node record (JSON) and its step |
| `internal/platform/libvirt/crb.go` (+ test) | the CRB step for the RHEL family |
| `internal/platform/libvirt/daemon.go` (+ test) | the daemon units step, `libvirt-guests`, the default network report |
| `internal/platform/libvirt/confedit.go` (+ test) | editing of `key = value` files and the `LIBVIRTD_OPTS` token; conflict detection |
| `internal/platform/libvirt/tls.go` (+ test) | TLS files, listener step, managed keys of migration |
| `internal/platform/libvirt/jobs.go` (+ test) | parsing `virsh domjobinfo` / `domstate --reason`; `MigrationsRunning` |
| `internal/platform/libvirt/remove.go` (+ test) | removal steps from the record; the decommission script fragment |
| `internal/platform/libvirt/checks.go` (+ test) | `/dev/kvm` and version probes |
| `internal/platform/libvirt/system_test.go` | container tests (`NORCA_TEST_LIBVIRT=1`) |
| `internal/platform/packages/{apt,dnf,apk}.go` | `Context.Candidates`; the candidate check before the install command |
| `internal/engine/libvirt.go` (+ test) | the runner glue: static checks, addresses, the libvirt step, firewall extras, removal, version warning |
| `internal/engine/libvirt_pki.go` (+ test) | the libvirt CA per region and the host certificates |
| `internal/engine/{runner,facts,nodesteps,firewall,decommission}.go` | calls into `libvirt.go` |
| `doc/libvirt.md`, `doc/README.md`, `doc/supported-platforms.md`, `doc/host-packages-and-scripts.md`, `doc/security.md`, `CHANGELOG.md` | documentation |
| norca-lab: `cases/libvirt/plan.yaml.tmpl`, `labctl/libvirt.go`, `run-tests.ps1`, `README.md` | the lab case |

---

### Task 1: Plan schema and validation

**Files:**
- Create: `pkg/plan/libvirt.go`, `pkg/plan/libvirt_test.go`
- Modify: `pkg/plan/types.go` (`DeploymentPlan` after `HostPackages`, `NodeConfig` after `HostFacts`), `pkg/plan/loader.go` (`Validate`, `Warnings`)

**Interfaces:**
- Produces:
  - `type LibvirtConfig struct { Roles, Hosts []string; Daemon *bool; RBD, Development, EnableCRB bool; DisableGuestsService *bool; Migration *LibvirtMigration }`. YAML keys: `roles`, `hosts`, `daemon`, `rbd`, `development`, `enable_crb`, `disable_guests_service`, `migration`.
  - `type LibvirtMigration struct { Enabled bool; Interface string; PortMin, PortMax int; CIDRs []string; CACertPath, CAKeyPath string }`. YAML keys: `enabled`, `interface`, `port_min`, `port_max`, `cidrs`, `ca_cert_path`, `ca_key_path`.
  - `type NodeLibvirt struct { MigrationInterface, MigrationAddress string }`. YAML keys: `migration_interface`, `migration_address`.
  - Fields `DeploymentPlan.Libvirt *LibvirtConfig` (`yaml:"libvirt,omitempty"`) and `NodeConfig.Libvirt *NodeLibvirt` (`yaml:"libvirt,omitempty"`).
  - `func (c *LibvirtConfig) DaemonOn() bool` (default true), `GuestsOff() bool` (default true), `MigrationOn() bool`, `MigrationPorts() (min, max int)` (default 49152, 49215).
  - `func (p *DeploymentPlan) LibvirtSelects(node *NodeConfig, isMaster bool) bool`. The default roles are `[client]`. A master with `ClientSettings != nil` counts as a client, as in `internal/engine/firewall.go`. Windows nodes are never selected.
  - `func (p *DeploymentPlan) LibvirtNodes() []LibvirtNode` with `type LibvirtNode struct { Node *NodeConfig; IsMaster bool }`, in inventory order.
  - Constants `DefaultLibvirtMigrationPortMin = 49152`, `DefaultLibvirtMigrationPortMax = 49215`, `LibvirtTLSPort = 16514`.

- [ ] **Step 1: Write the failing tests** in `pkg/plan/libvirt_test.go`. Tests are table-driven over plans built in Go, like `TestValidateHostPackagesAndScripts`; each case asserts the error contains a fragment:
  - `TestLibvirtDefaults`: an empty block selects only clients; `DaemonOn()` and `GuestsOff()` are `true`; `MigrationPorts()` is `49152, 49215`.
  - `TestLibvirtSelection`: `roles: [master]` selects masters only; `hosts: [vm-01]` matches `hostname: vm-01` and `host: 10.0.0.1`; a master with `client_settings` is selected by `[client]`; a Windows client in `roles` is not selected.
  - `TestValidateLibvirt` cases and fragments:
    - `hosts: [nope]` gives `libvirt.hosts: nope is not a host or hostname of the inventory`;
    - `roles: [worker]` gives `libvirt.roles: worker must be master or client`;
    - a Windows node in `hosts` gives `is a Windows node`;
    - `rbd: true, daemon: false` gives `libvirt.rbd needs libvirt.daemon`;
    - `migration.enabled, daemon: false` gives `libvirt.migration needs libvirt.daemon`;
    - `enable_crb` without `development` gives `libvirt.enable_crb needs libvirt.development`;
    - `port_min: 1000` gives `between 1024 and 65535`;
    - `port_min: 50000, port_max: 49999` gives `port_min must not be above port_max`;
    - `port_min: 20000` overlapping `network.dynamic_ports` gives `overlaps the dynamic ports 20000-32000`;
    - a range containing the RPC port gives `overlaps the Norca port`;
    - `cidrs: [x]` gives `not a CIDR or address`;
    - `interface: "a b"` gives `not an interface name`;
    - node `libvirt` on an unselected node gives `has libvirt settings but libvirt does not select it`;
    - node with both overrides gives `migration_interface or migration_address, not both`;
    - `migration_address: x` gives `not an IP address`;
    - two nodes with the same `migration_address` give `the same migration address`;
    - `ca_cert_path` without `ca_key_path` gives `ca_cert_path and ca_key_path go together`.
  - `TestLibvirtWarnings`:
    - no node selected gives `libvirt selects no node`;
    - one selected node with migration gives `migration needs two VM hosts`;
    - `apply_firewall_rules: false` with migration gives `open 16514/tcp and 49152-49215/tcp between the VM hosts yourself`;
    - `default_deny` off with migration gives `nothing denies other sources`;
    - `development: true` and no `dnf` block gives `libvirt-devel needs the CRB repository`.
  - `TestLibvirtUnknownKey`: YAML `libvirt: {daemons: true}` loaded through `LoadFromFile` on a temp file fails with the line number, like the existing unknown-key tests in `decode_test.go`.

- [ ] **Step 2: Run them to see them fail.** Run: `go test ./pkg/plan/ -run 'TestLibvirt|TestValidateLibvirt' -count=1`. Expected: FAIL (undefined `LibvirtConfig`).

- [ ] **Step 3: Implement.**
  - `pkg/plan/libvirt.go` holds the types and helpers above, plus `func (p *DeploymentPlan) validateLibvirt() error` (errors joined with `errors.Join`, messages exactly as tested) and `func (p *DeploymentPlan) libvirtWarnings() []string`.
  - Use `netip.ParseAddr`/`ParsePrefix` for the CIDR and address checks.
  - Interface names match `^[A-Za-z0-9_.:@-]{1,15}$`.
  - Port overlap uses `p.DynamicPortRange()` and `p.Network.Ports` (HTTP, RPC, Serf, `BusPorts()`).
  - Call `validateLibvirt` after `validateNodeSettings` in `Validate`, and append `libvirtWarnings()` in `Warnings` before the GitOps warnings.

- [ ] **Step 4: Run the tests to see them pass.** Run: `go test ./pkg/plan/ -count=1 && go vet ./pkg/plan/`. Expected: `ok`.

- [ ] **Step 5: Commit.**

```bash
git add pkg/plan/libvirt.go pkg/plan/libvirt_test.go pkg/plan/types.go pkg/plan/loader.go
git commit -s -F <msg>   # "plan: the libvirt block and the per-node migration override"
```

---

### Task 2: The per-family table

**Files:**
- Create: `internal/platform/libvirt/doc.go`, `internal/platform/libvirt/table.go`, `internal/platform/libvirt/table_test.go`

**Interfaces:**
- Consumes: `host.Facts` (`Family`, `OSID`, `OSVersion`, `Arch`, `Init`), `config.LibvirtConfig` (Task 1).
- Produces:
  - `type Options struct { Daemon, RBD, Development bool }` and `func OptionsOf(c *config.LibvirtConfig) Options`.
  - `type Profile struct { Family host.Family; Modular bool; QEMUGroup, QEMUBinary, ServerConf, DaemonVersionCmd string; Sockets, Services []string; TLSUnit, ServerService, GuestsUnit string; OpenRC bool }`.
  - `func ProfileFor(f *host.Facts) (*Profile, error)`. It returns an error, worded as in §6.1, for: an unsupported family or init; a version below Debian 12, Ubuntu 22.04, RHEL 9 or Alpine 3.22; an architecture other than amd64 or arm64.
  - `func Packages(f *host.Facts, o Options) []Package` with `type Package struct { Name, Repository string }`. `Repository` is the hint used in errors: `main`, `universe`, `AppStream`, `CRB`, `community`.
  - `func ArchWarning(f *host.Facts) string`: `"libvirt on arm64 is not tested"` for arm64, otherwise `""`.
  - `func UntestedWarning(f *host.Facts) string`: Fedora and CentOS Stream (`OSID` `fedora`, `centos`) give `"libvirt: Fedora/CentOS Stream are not tested"`.
  - `type Default struct { File, Key, Shipped string; Active bool }` and `func ShippedDefaults(p *Profile) []Default`. `Shipped` is the built-in value; `Active=false` means shipped commented out.

- [ ] **Step 1: Write the failing tests** (`table_test.go`), with values copied from §4.1, §4.2, §7.3:
  - `TestPackagesDebian`: `debian 12` with all options gives exactly `libvirt0, libvirt-daemon-system, qemu-system-x86, qemu-utils, ovmf, libvirt-daemon-driver-storage-rbd, qemu-block-extra, libvirt-dev`. `debian 13` adds `libvirt-daemon-lock`.
  - `TestPackagesUbuntuUniverse`: `ubuntu 24.04` marks `libvirt-daemon-driver-storage-rbd` and `libvirt-dev` with `universe`, and everything else `main`.
  - `TestPackagesRHEL`: `rocky 9` with daemon+rbd gives exactly `libvirt-libs, libvirt-daemon-driver-qemu, libvirt-daemon-driver-storage-core, libvirt-daemon-driver-secret, libvirt-daemon-driver-network, libvirt-daemon-driver-nodedev, libvirt-daemon-proxy, libvirt-daemon-log, libvirt-daemon-lock, libvirt-daemon-common, libvirt-client, qemu-kvm-core, qemu-img, edk2-ovmf, libvirt-daemon-driver-storage-rbd, qemu-kvm-block-rbd`. It contains no `libvirt-daemon-kvm` and no `libvirt-daemon-config-network`. With `development`, `libvirt-devel` has `CRB`.
  - `TestPackagesAlpine`: `alpine 3.22` daemon+rbd gives `libvirt-libs, libvirt, libvirt-daemon, libvirt-daemon-openrc, libvirt-qemu, libvirt-client, qemu-system-x86_64, qemu-img, ovmf, qemu-block-rbd`, all `community`.
  - `TestPackagesLibraryOnly`: `Options{}` gives the library alone for each family.
  - `TestNoCephDevPackages`: over every family and option set, no name matches `^(librbd-dev|librbd-devel|ceph-dev|ceph-common)$`.
  - `TestProfileUnits`:
    - Debian 12 is not modular; sockets `libvirtd.socket, libvirtd-ro.socket, virtlogd.socket, virtlockd.socket`; services `libvirtd.service`; `TLSUnit` `libvirtd-tls.socket`; `ServerConf` `/etc/libvirt/libvirtd.conf`; `QEMUGroup` `libvirt-qemu`; `QEMUBinary` `/usr/bin/qemu-system-x86_64`.
    - Rocky 9 is modular; sockets `virtqemud.socket, virtqemud-ro.socket, virtqemud-admin.socket, virtstoraged.socket, virtsecretd.socket, virtnetworkd.socket, virtnodedevd.socket, virtproxyd.socket, virtlogd.socket, virtlockd.socket`; services `virtqemud.service`; `TLSUnit` `virtproxyd-tls.socket`; `ServerConf` `/etc/libvirt/virtproxyd.conf`; `QEMUGroup` `qemu`; `QEMUBinary` `/usr/libexec/qemu-kvm`.
    - Alpine is OpenRC; services `libvirtd, virtlogd`; `ServerConf` `/etc/libvirt/libvirtd.conf`; `QEMUGroup` `qemu`.
  - `TestProfileRefusals`: `debian 11`, `ubuntu 20.04`, `rhel 8.9`, `alpine 3.21`, `sles 15`, and Debian with init `openrc` all return errors. The first contains `Debian 11 is not supported for libvirt`. Arch `arm` returns an error; `arm64` does not, and `ArchWarning` returns the text above.
  - `TestShippedDefaults`: for Debian 12 it contains `{"/etc/libvirt/qemu.conf","migration_port_min","49152",false}`, `{"/etc/libvirt/qemu.conf","migrate_tls_force","0",false}`, and `{ServerConf,"tls_allowed_dn_list","",false}`. Alpine also has `listen_tls` `1` and `listen_tcp` `0`. Every key of §7.3 appears for every family.

- [ ] **Step 2: Run the tests to see them fail.** Run: `go test ./internal/platform/libvirt/ -count=1`. Expected: FAIL (package does not exist).

- [ ] **Step 3: Implement `table.go`.** Use plain Go tables (maps keyed by `host.Family`); versions are compared numerically on `OSVersion`. `doc.go` carries the package comment: what the package prepares, and that it holds no Ceph library.

- [ ] **Step 4: Run the tests to see them pass.** Run: `go test ./internal/platform/libvirt/ -count=1 && go vet ./internal/platform/libvirt/`. Expected: `ok`.

- [ ] **Step 5: Commit** `internal/platform/libvirt/doc.go table.go table_test.go` ("libvirt: the per-family table of packages, units and defaults").

---

### Task 3: Install-step integration (candidate check, CRB, record, static preflight)

**Files:**
- Modify: `internal/platform/packages/apt.go` (`Context`, the `apt packages` step), `internal/platform/packages/dnf.go`, `internal/platform/packages/apk.go`, plus their `_test.go`
- Create: `internal/platform/libvirt/crb.go`, `internal/platform/libvirt/record.go` (+ tests), `internal/engine/libvirt.go`, `internal/engine/libvirt_test.go`
- Modify: `internal/engine/nodesteps.go` (`packageSelection`), `internal/engine/runner.go` (step 0b), `internal/engine/facts.go` (`checkNodeFacts`)

**Interfaces:**
- Consumes: `libvirt.Packages`, `libvirt.ProfileFor`, `libvirt.UntestedWarning`, `libvirt.ArchWarning` (Task 2); `plan.LibvirtSelects` (Task 1).
- Produces:
  - `type Candidate struct { Name, Repository string }` and the field `Context.Candidates []Candidate` in `internal/platform/packages`. Each manager runs the candidate check in the install step, after the index update and before the install command. The step fails with `package <name> has no candidate: enable the <repository> repository` (apt `universe`: `(add-apt-repository universe)`; dnf `CRB`: `(set libvirt.enable_crb or dnf config-manager --set-enabled crb)`; apk `community`).
  - `func CRBStep(f *host.Facts) step.Step` (in `libvirt`). Its check is `dnf repolist --enabled` listing `crb` or `codeready-builder`. Apply:
    - RHEL (`OSID` `rhel`): `subscription-manager repos --enable codeready-builder-for-rhel-<major>-<x86_64|aarch64>-rpms`;
    - others with dnf 4: install `dnf-plugins-core` when `dnf config-manager --help` fails, then `dnf config-manager --set-enabled crb`;
    - dnf5: `dnf config-manager setopt crb.enabled=1`.
  - `type Record struct { Files []string; Keys []RecordedKey; Tokens []RecordedToken; Units []string; CRB bool; TLS bool }` with `RecordedKey{File, Key string; HadActive bool; Previous string}` and `RecordedToken{File, Key, Token string}`. Also `func ReadRecord(conn connector.Connector) (*Record, bool, error)`, `func (r *Record) Step() step.Step` (writes `/var/lib/norca-deployer/libvirt`, mode 0600, JSON) and `const RecordPath = "/var/lib/norca-deployer/libvirt"`.
  - `func (r *Runner) libvirtPackages(t *target, sel *packages.Selection) (*packages.Selection, []packages.Candidate)` (engine). It merges the table into the selection; a name already in `host_packages` keeps that entry (§3.5).
  - `func (r *Runner) checkLibvirtFacts(t *target) []error` (engine), called from `checkNodeFacts`.

- [ ] **Step 1: Write the failing tests.**
  - `TestAptCandidateCheckBeforeInstall` (`apt_test.go`): with `Context.Candidates={{"libvirt-dev","universe"}}`, the Apply of the `apt packages` step contains `apt-get update` before `apt-cache policy 'libvirt-dev'`, which comes before `apt-get install`. The message contains `enable the universe repository`.
  - `TestDnfCandidateCheckBeforeInstall` and `TestApkCandidateCheckBeforeInstall` do the same with `dnf -q repoquery` and `apk search -x`.
  - `TestCandidateFileNeedsNone`: a candidate whose package `host_packages` gives as `file:` is not checked.
  - `TestCRBStep` (`crb_test.go`): for Rocky 9 the Apply contains `dnf config-manager --set-enabled crb`; for RHEL 9.5 it contains `codeready-builder-for-rhel-9-x86_64-rpms`; the check contains `dnf repolist --enabled`.
  - `TestRecordRoundTrip` (`record_test.go`): `Step()` writes a file of mode 0600 at `RecordPath`, and `ReadRecord` on a fake connector returns the same struct.
  - `TestRecordWrittenBeforeEachChange` (Review Focus 4): in the engine with a fake connector, the libvirt steps of a node carry the record step before every step that writes a TLS file or edits a key. A failure injected after the first file leaves a record that names exactly that file.
  - `TestLibvirtPackagesMerge` (`internal/engine/libvirt_test.go`): with `host_packages.apt.install: [{name: qemu-system-x86, version: "1:7.2+dfsg-7+deb12u18", hold: true}]`, the merged selection has one `qemu-system-x86` entry, with that version and hold, and the other table packages without a version. An unselected node gets no libvirt package.
  - `TestCheckLibvirtFacts`: Debian 11 gives an error containing `Debian 11 is not supported for libvirt`; Rocky 9 gives none; arm64 gives no error but prints the warning; a Windows node gives nothing.

- [ ] **Step 2: Run the tests to see them fail.** Run: `go test ./internal/platform/packages/ ./internal/platform/libvirt/ ./internal/engine/ -run 'Candidate|CRB|Record|LibvirtPackages|CheckLibvirtFacts' -count=1`. Expected: FAIL.

- [ ] **Step 3: Implement.**
  - The candidate check is a POSIX function per manager, put in the Apply of the install step after `update`:
    - apt: `apt-cache policy <name>` and `Candidate: (none)` or no output;
    - dnf: `dnf -q repoquery --latest-limit 1 <name>` empty, run after the `--refresh` of the install; use `dnf -q makecache` first when a refresh is due;
    - apk: `apk search -x <name>` empty.
  - The step dies with the message above before the install command.
  - In `prepareNode` step 0b, prepend `libvirt.CRBStep` to the dnf steps when `development && enable_crb` and the family is RHEL.
  - The record steps are added in later tasks. Here only the CRB flag is recorded, by a record step right after the CRB step.

- [ ] **Step 4: Run the tests to see them pass.** Run: `go test ./internal/platform/... ./internal/engine/ -count=1`. Expected: `ok`.

- [ ] **Step 5: Commit** the paths above ("libvirt: packages in the install transaction, candidate check, CRB and the node record").

---

### Task 4: Daemon units per family (the libvirt step, part 1) and the package container tests

**Files:**
- Create: `internal/platform/libvirt/daemon.go`, `daemon_test.go`, `system_test.go`
- Modify: `internal/engine/libvirt.go`, `internal/engine/runner.go` (a new step after `"init system"`, before the `post_packages` scripts)

**Interfaces:**
- Consumes: `Profile` (Task 2), `Record` (Task 3).
- Produces:
  - `func DaemonSteps(p *Profile, c *config.LibvirtConfig) []step.Step`. Each step checks before it acts.
    - systemd: `systemctl is-enabled`/`is-active` for every socket in `p.Sockets`, then `systemctl enable --now`; `systemctl enable` for every service in `p.Services`. With `GuestsOff()`: `systemctl disable libvirt-guests.service` when it is enabled.
    - OpenRC: `rc-update add <svc> default` and `rc-service <svc> start` for `libvirtd` and `virtlogd`.
    - On the RHEL family, `libvirtd.service` already enabled keeps the monolithic profile. Detect it in `ProfileFor` with `Facts.Tools`, or in `func DetectMonolithic(conn connector.Connector, p *Profile) (*Profile, error)`, which this task adds; it prints `libvirt: the monolithic libvirtd is enabled; kept`.
  - `func DefaultNetworkNote(conn connector.Connector) string`: `virsh -c qemu:///system net-info default` when it exists gives `"libvirt: the default network (virbr0) is defined and left alone"`.
  - `func (r *Runner) libvirtStep(t *target) error` (engine), called in `prepareNode` after the init-system step. It never sets `t.changed` (the agent is not restarted).

- [ ] **Step 1: Write the failing tests.**
  - `TestDaemonStepsSystemd`: for Debian 12 the step Apply contains `systemctl enable --now 'libvirtd.socket' 'libvirtd-ro.socket' 'virtlogd.socket' 'virtlockd.socket'`, `systemctl enable 'libvirtd.service'` and `systemctl disable 'libvirt-guests.service'`. With `disable_guests_service: false` the last is missing. No step has `Restart: true`.
  - `TestDaemonStepsModular`: Rocky 9 enables the ten sockets of Task 2 and `virtqemud.service`.
  - `TestDaemonStepsOpenRC`: Alpine contains `rc-update add libvirtd default` and `rc-service libvirtd start`.
  - `TestDetectMonolithicRHEL`: a fake connector answering `enabled` for `systemctl is-enabled libvirtd.service` turns the Rocky profile monolithic (`TLSUnit` `libvirtd-tls.socket`, `ServerConf` `/etc/libvirt/libvirtd.conf`).
  - `TestLibvirtStepNeverRestartsAgent` (engine): after `libvirtStep` on a fake target, `t.changed` stays false.
  - `TestLibvirtPackagesOnThisSystem` (`system_test.go`, skipped unless `NORCA_TEST_LIBVIRT=1`). It runs the package steps of Task 3 for daemon+rbd (+ development with CRB on Rocky) through `step.Executor` with `connector.NewLocalConnector`, then checks:
    - the files of §4.1 "Files that prove the drivers" exist (RBD backend `.so`, `block-rbd.so`, the QEMU binary);
    - the unit files of the profile exist under `/usr/lib/systemd/system` or `/lib/systemd/system`, or the init scripts under `/etc/init.d`;
    - a second run reports no change;
    - on Ubuntu, with universe removed from the sources, the run fails with `enable the universe repository` and `dpkg -s libvirt0` fails (nothing installed).

- [ ] **Step 2: Run the tests to see them fail.** Run: `go test ./internal/platform/libvirt/ ./internal/engine/ -run 'Daemon|Monolithic|NeverRestarts' -count=1`. Expected: FAIL.

- [ ] **Step 3: Implement** `daemon.go` and the engine hook. Unit names are shell-quoted with `connector.ShellQuote`.

- [ ] **Step 4: Run the unit tests and the container tests.**
  - Run: `go test ./internal/platform/libvirt/ ./internal/engine/ -count=1`. Expected: `ok`.
  - Build the test binary: `GOOS=linux GOARCH=amd64 go test -c -o bin/libvirt.test ./internal/platform/libvirt`.
  - Run it in each image (add the Avast mount and trust lines of the Global Constraints for `rockylinux:9`, `almalinux:10` and `alpine:3.22`):

```bash
for img in debian:12 debian:13 ubuntu:24.04 rockylinux:9 almalinux:10 alpine:3.22; do
  MSYS_NO_PATHCONV=1 docker run --rm --cpus 8 -e NORCA_TEST_LIBVIRT=1 \
    -v "$PWD/bin:/t:ro" $img /t/libvirt.test -test.run TestLibvirtPackagesOnThisSystem -test.v
done
```

  Expected: `PASS` in each. On `alpine:3.22` the binary needs `CGO_ENABLED=0` (static).

- [ ] **Step 5: Commit** the daemon, system test and engine files ("libvirt: daemon units per family; libvirt-guests off").

---

### Task 5: Configuration-key editing with the shipped defaults

**Files:**
- Create: `internal/platform/libvirt/confedit.go`, `confedit_test.go`
- Modify: `internal/engine/libvirt.go` (the conflict check in `checkLibvirtFacts`)

**Interfaces:**
- Consumes: `ShippedDefaults`, `Default` (Task 2); `RecordedKey`, `RecordedToken` (Task 3).
- Produces:
  - `type Key struct { Name, Value string }`. `Value` is written verbatim (strings already quoted, e.g. `"/etc/pki/qemu"`; lists as `["CN=*,OU=libvirt-eu,O=prod"]`).
  - `func EditKeys(content []byte, file string, want []Key, defaults []Default) (out []byte, rec []RecordedKey, err error)`.
    - Absent, commented, or active with the shipped default: set it (replace the active line, or append under `# managed by norca-deployer`).
    - Already the wanted value: unchanged, no record entry.
    - Any other value: `*ConflictError{File, Key, Value}`.
  - `func AddToken(content []byte, key, token string) (out []byte, added bool)` and `func RemoveToken(content []byte, key, token string) []byte` for `LIBVIRTD_OPTS="..."`.
  - `func RestoreKeys(content []byte, rec []RecordedKey) []byte`. A key recorded with `HadActive` goes back to `Previous`; otherwise its managed line is removed.
  - `type ConflictError struct{ File, Key, Value string }` with `Error()`: `<file>: <key> is set to <value>, neither the shipped default nor the deployer's; remove it or set it yourself to <wanted>`.

- [ ] **Step 1: Write the failing tests.**
  - `TestEditKeysAbsentAppends`: a shipped `qemu.conf` fragment with `#migration_port_min = 49152` gains `migration_port_min = 50000` under the marker; the commented line is unchanged; `rec` is `{File, "migration_port_min", false, ""}`.
  - `TestEditKeysReplacesShippedDefault`: an active `migrate_tls_force = 0` becomes `migrate_tls_force = 1` in place; `rec.HadActive=true`, `Previous="0"`.
  - `TestEditKeysShippedDefaultSpellings` (Review Focus 1): `migration_port_min=49152`, `migration_port_min = 49152 # x`, `migration_address = '0.0.0.0'` and `migration_address = "0.0.0.0"` all count as shipped, with no conflict.
  - `TestEditKeysConflict`: `migration_port_min = 50100` gives `*ConflictError` with the message above.
  - `TestEditKeysIdempotent`: editing the output again returns identical bytes and an empty `rec`.
  - `TestAddRemoveToken`: `LIBVIRTD_OPTS="--verbose"` becomes `LIBVIRTD_OPTS="--verbose --listen"` and back to the original. A missing key appends `LIBVIRTD_OPTS="--listen"`, and removal then removes the line. A string that has `--listen` already is unchanged and not recorded.
  - `TestRestoreKeys`: the shipped fragment, edited and restored, gives back the original bytes.
  - `TestCheckLibvirtFactsConfigConflict` (engine): a fake connector serving a `qemu.conf` with `migrate_tls_force = 2` makes `checkLibvirtFacts` return an error naming `/etc/libvirt/qemu.conf` and `migrate_tls_force`.

- [ ] **Step 2: Run the tests to see them fail.** Run: `go test ./internal/platform/libvirt/ -run 'EditKeys|Token|RestoreKeys' -count=1`. Expected: FAIL.

- [ ] **Step 3: Implement** `confedit.go`. A line parser recognises `key = value` with optional spaces, a `#` comment after the value, single or double quotes, and list values. Values are compared after unquoting.

- [ ] **Step 4: Run the tests to see them pass.** Run: `go test ./internal/platform/libvirt/ ./internal/engine/ -count=1`. Expected: `ok`.

- [ ] **Step 5: Commit** ("libvirt: edit only the deployer's keys; shipped defaults and conflicts").

---

### Task 6: The libvirt CA per region and the host certificates

**Files:**
- Create: `internal/engine/libvirt_pki.go`, `internal/engine/libvirt_pki_test.go`
- Modify: `internal/engine/runner.go` (`Apply`: load after `loadPKI`, keep with `savePKI`), `internal/engine/pki.go` only if a helper must be shared (`loadCA`, `protectCAKey`, `warnPlainCAKey` are reused as they are)

**Interfaces:**
- Consumes: `pki.NewCA`, `pki.ParseCA`, `(*pki.CertificateAuthority).IssueFor`, `Reusable` (norca-pki v0.3.1; check the exact signatures in the module before use), `state.Store` (`r.secretStore()`), `plan.LibvirtConfig.Migration.CACertPath/CAKeyPath`.
- Produces:
  - `func libvirtCAPaths(plan *config.DeploymentPlan) (cert, key string, configured bool)`: `certs/libvirt-ca-<metadata.region>.pem` and `-key.pem`, or the configured pair.
  - `func (r *Runner) loadLibvirtCA() error` (sets `r.libvirtCA *pki.CertificateAuthority`; a new CA has subject `<metadata.name> libvirt <region>` and is valid 10 years) and `func (r *Runner) saveLibvirtCA() error` (key encrypted with the master key as `protectCAKey` does; 0600). Both run only when `MigrationOn()`.
  - `func libvirtIdentity(plan *config.DeploymentPlan, node *config.NodeConfig, migrationAddr string) pki.Identity`. CN is `hostname`, else `host`; `OU=libvirt-<region>`; `O=<metadata.name>`; DNS `hostname` and `localhost`; IP `host`, `cluster_address`, `migrationAddr`, `127.0.0.1`; EKU server and client. If norca-pki cannot express OU or both EKUs, add a function to norca-pki in a separate commit there and say so in the task report. Do not hand-roll x509 in the deployer.
  - `func (r *Runner) libvirtHostCert(t *target, migrationAddr string) (certPEM, keyPEM []byte, reissued bool, err error)`. It reuses the certificate on the node (`/etc/pki/libvirt/servercert.pem`) while it fits (Reusable, more than 30 days, never beyond the CA).
  - `func AllowedDN(plan *config.DeploymentPlan) string` returns `CN=*,OU=libvirt-<region>,O=<metadata.name>`.

- [ ] **Step 1: Write the failing tests.**
  - `TestLibvirtCANewPerRegion`: a plan with `metadata.region: eu` and migration writes `certs/libvirt-ca-eu.pem` and `certs/libvirt-ca-eu-key.pem` (0600 on Linux). With a master key the key file starts with the `!enc:` form used by the cluster CA. A second load reuses the same certificate (equal `SerialNumber`).
  - `TestLibvirtCAConfiguredPair`: `ca_cert_path`/`ca_key_path` are read and never rewritten (mtime unchanged).
  - `TestLibvirtCANotCreatedWithoutMigration`: no `certs/libvirt-ca-*` files appear.
  - `TestHostCertificateSubjectAndSANs`: subject OU `libvirt-eu`, O the plan name, CN `vm-01`; IP SANs include host, cluster address, migration address and 127.0.0.1; ExtKeyUsage has both ServerAuth and ClientAuth; `NotAfter` is not after the CA's.
  - `TestHostCertificateWithoutHostname` (Review Focus 5): CN `10.0.0.5`, the SANs contain `10.0.0.5`, and `path.Match`-style globbing of `AllowedDN` against the certificate's DN string, as produced by `libvirtDN(cert)`, succeeds.
  - `TestHostCertificateNotSignedByClusterCA`: verifying the host certificate against a pool with only the cluster CA fails.
  - `TestHostCertificateReuse`: a fitting certificate on the fake node is not reissued (`reissued == false`); one whose IP SANs lack a new migration address is reissued.

- [ ] **Step 2: Run the tests to see them fail.** Run: `go test ./internal/engine/ -run 'LibvirtCA|HostCertificate' -count=1`. Expected: FAIL.

- [ ] **Step 3: Implement** `libvirt_pki.go`, and hook `loadLibvirtCA` and `saveLibvirtCA` into `Apply` next to `loadPKI` and `savePKI` (the same "nothing was changed" error wording). `warnCAExpiry` also covers the libvirt CA.

- [ ] **Step 4: Run the tests to see them pass.** Run: `go test ./internal/engine/ -count=1`. Expected: `ok`.

- [ ] **Step 5: Commit** ("libvirt: a CA per region and the VM host certificates").

---

### Task 7: TLS listener, firewall rules and migration addresses

**Files:**
- Create: `internal/platform/libvirt/tls.go`, `tls_test.go`
- Modify: `internal/engine/libvirt.go`, `internal/engine/runner.go` (resolve before `prepareAll` of the masters), `internal/engine/firewall.go`, `internal/engine/nodesteps.go` (`restoreSELinuxLabels` list)

**Interfaces:**
- Consumes: `EditKeys`, `AddToken` (Task 5); `libvirtHostCert`, `AllowedDN`, `r.libvirtCA` (Task 6); `Profile` (Task 2); `Record` (Task 3).
- Produces:
  - `func (r *Runner) resolveMigrationAddresses(ts []*target) error`. It fills `r.libvirtAddrs map[string]string` (key `config.NodeKey(node)`) using the precedence of §3.2: node `migration_address`, then node `migration_interface`, then block `interface` (first IPv4 from `ip -4 -o addr show dev <if>`), then `cluster_address`, then `host`. A `migration_address` not on the node (`ip -4 -o addr`) fails with `node [<host>]: libvirt migration_address <a> is not an address of the node (nothing was changed)`. It is called once after `checkFacts` and before `prepareAll(masters)`.
  - `type TLSFiles struct { CA, Cert, Key []byte }` and `func TLSSteps(p *Profile, f TLSFiles) []step.Step`. Files and modes follow §7.3:
    - `/etc/pki/CA/cacert.pem` 0644;
    - `/etc/pki/libvirt/servercert.pem` and `clientcert.pem` 0644;
    - `/etc/pki/libvirt/private/serverkey.pem` and `clientkey.pem` 0600, directory 0700;
    - `/etc/pki/qemu/ca-cert.pem`, `server-cert.pem`, `client-cert.pem` 0644;
    - `/etc/pki/qemu/server-key.pem`, `client-key.pem` 0640 with `chgrp <QEMUGroup>`.
  - `func MigrationKeys(p *Profile, allowedDN, addr string, min, max int) map[string][]Key` (file → keys):
    - server conf: `tls_allowed_dn_list`; on Alpine also `listen_tls = 1` and `listen_tcp = 0`;
    - `/etc/libvirt/qemu.conf`: `migrate_tls_x509_cert_dir = "/etc/pki/qemu"`, `migrate_tls_x509_verify = 1`, `migrate_tls_force = 1`, `migration_address`, `migration_host`, `migration_port_min`, `migration_port_max`.
  - `func ListenerStep(p *Profile) step.Step`: systemd `systemctl enable --now <TLSUnit>`; OpenRC: none (the token, through `AddToken` on `/etc/conf.d/libvirtd`).
  - `func (r *Runner) libvirtFirewallExtras(t *target) []firewall.Extra`: `16514` and `<min>:<max>` tcp with sources `migration.cidrs`, or else the other VM hosts' addresses from `r.libvirtAddrs` as `/32`. It returns nil for unselected nodes or with migration off. It is appended to `spec.Extra` in `configureFirewall`.
  - The daemon restart after a key or certificate change goes through `r.restartLibvirt(t)` (Task 8), not a direct `systemctl restart`.

- [ ] **Step 1: Write the failing tests.**
  - `TestTLSStepsModes`: the step files have exactly the paths and modes above. The Apply contains `chgrp 'libvirt-qemu'` for Debian and `chgrp 'qemu'` for Rocky.
  - `TestMigrationKeysDebian`: `qemu.conf` keys equal the §7.3 list with `migration_address = "10.30.0.11"`. The server conf has `tls_allowed_dn_list = ["CN=*,OU=libvirt-eu,O=prod"]`, and there is no `listen_tls` on Debian.
  - `TestListenerStep`: Debian enables `libvirtd-tls.socket`; Rocky enables `virtproxyd-tls.socket`; never `libvirtd-tcp.socket` or `virtproxyd-tcp.socket` (assert absent in every profile).
  - `TestResolveMigrationAddressesPrecedence`: four nodes cover the four sources; the map matches; a `migration_address` absent from the fake `ip` output fails with the message above.
  - `TestLibvirtFirewallExtras`: with three VM hosts, the second node's extras are `{16514,tcp,[a1/32,a3/32]}` and `{49152:49215,tcp,[a1/32,a3/32]}`. With `cidrs: [10.30.0.0/24]` the sources are that CIDR. An unselected node gets nil.
  - `TestMigrationAddressChangeReissuesAndUpdatesPeers` (Review Focus 2): with the address of node 2 changed in the override, `libvirtHostCert` reissues for node 2, and the extras of nodes 1 and 3 contain the new `/32` and not the old one, in the same run.
  - `TestSELinuxLabelsIncludeLibvirt`: the restorecon list contains `/etc/pki/CA/cacert.pem`, `/etc/pki/libvirt`, `/etc/pki/qemu`, `/etc/libvirt/qemu.conf` and the server conf when migration is on.
  - `TestLibvirtTLSPairOnThisSystem` (`system_test.go`, `NORCA_TEST_LIBVIRT_TLS=1`): two privileged systemd containers (`debian:12` with `/sbin/init`, `rockylinux:9`) on one Docker network, each with the files and keys of these steps from a CA made by the test. `virsh -c qemu+tls://<peer>/system list` succeeds both ways. With a client certificate of another CA it fails. `virsh pool-capabilities` shows `<pool type='rbd' supported='yes'>`. If libvirtd cannot run in the container, the test skips with that reason, and the check moves to Task 12.

- [ ] **Step 2: Run the tests to see them fail.** Run: `go test ./internal/platform/libvirt/ ./internal/engine/ -run 'TLS|MigrationKeys|Listener|ResolveMigration|FirewallExtras|MigrationAddressChange|SELinuxLabels' -count=1`. Expected: FAIL.

- [ ] **Step 3: Implement.** In `libvirtStep`, when `MigrationOn()`: record step, then TLS steps, then key edits (read each file with `conn.ReadFile`, `EditKeys`, write via a step `File`, record the keys), then the listener, then `restartLibvirt` when something changed.

- [ ] **Step 4: Run the tests.**
  - Run: `go test ./internal/... -count=1 && go vet ./...`. Expected: `ok`.
  - The TLS pair: build `bin/libvirt.test` as in Task 4 and run the documented docker commands (`--privileged --cpus 8`, one network). Expected: PASS or SKIP with the reason.

- [ ] **Step 5: Commit** ("libvirt: TLS listener, migration settings, firewall rules between the VM hosts").

---

### Task 8: Deferred restart during a migration

**Files:**
- Create: `internal/platform/libvirt/jobs.go`, `jobs_test.go`
- Modify: `internal/engine/libvirt.go`

**Interfaces:**
- Consumes: `Profile` (Task 2).
- Produces:
  - `func MigrationsRunning(conn connector.Connector) ([]string, error)`. It runs `virsh -c qemu:///system list --all --name`; for each domain, `virsh -c qemu:///system domjobinfo <d>` (a `Job type:` other than `None` counts as busy) and `virsh -c qemu:///system domstate --reason <d>` (a reason containing `migrat` counts as busy, which covers `paused (migrating)`, `running (migrated)` while incoming, and `paused (post-copy)`). It returns the busy domains.
  - `func parseJobType(out string) string` and `func parseStateReason(out string) (state, reason string)`.
  - `const RestartMarker = "/var/lib/norca-deployer/libvirt-restart-pending"`.
  - `func (r *Runner) restartLibvirt(t *target, reason string) error`:
    - with busy domains: write the marker, print `[WARN] [<host>] libvirt: a migration runs (<domains>): the restart of <service> is deferred to the next apply`, return nil;
    - otherwise: `systemctl restart <ServerService>` (OpenRC `rc-service libvirtd restart`), and on the RHEL modular profile with migration also `virtproxyd.service`; then remove the marker.
  - `func (r *Runner) pendingLibvirtRestart(t *target) error`: at the start of `libvirtStep`, a present marker calls `restartLibvirt` again.

- [ ] **Step 1: Write the failing tests.**
  - `TestParseJobType`: `"Job type:         Unbounded\n..."` gives `Unbounded`; `"Job type:         None\n"` gives `None`.
  - `TestParseStateReason`: `"paused (migrating)\n"` gives `paused, migrating`; `"running (booted)\n"` gives `running, booted`.
  - `TestMigrationsRunning`: a fake connector with domains `a` (job Unbounded), `b` (state `paused (migrating)`) and `c` (idle) gives `[a b]`; no domains gives an empty result.
  - `TestRestartDeferredWhileMigrating`: busy domains mean no `systemctl restart` command was sent, the marker was written, and the warning contains `deferred to the next apply`.
  - `TestRestartAfterMarker`: the marker exists and no migration runs, so `systemctl restart 'libvirtd.service'` was sent and the marker removed.
  - `TestRestartNeverAbortsMigration`: across all paths, no command sent contains `domjobabort` or `migrate-setmaxdowntime`.

- [ ] **Step 2: Run the tests to see them fail.** Run: `go test ./internal/platform/libvirt/ ./internal/engine/ -run 'Parse|MigrationsRunning|Restart' -count=1`. Expected: FAIL.

- [ ] **Step 3: Implement.**

- [ ] **Step 4: Run the tests to see them pass.** Run: `go test ./internal/... -count=1`. Expected: `ok`.

- [ ] **Step 5: Commit** ("libvirt: defer a daemon restart while a migration runs").

---

### Task 9: Removal and decommission

**Files:**
- Create: `internal/platform/libvirt/remove.go`, `remove_test.go`
- Modify: `internal/engine/libvirt.go`, `internal/engine/facts.go` (probe), `internal/engine/runner.go` (call removal in `prepareNode` for unselected nodes), `internal/engine/decommission.go` (`uninstall`, `linuxUninstallScript`)

**Interfaces:**
- Consumes: `Record`, `ReadRecord`, `RestoreKeys`, `RemoveToken`, `restartLibvirt`, `Profile`.
- Produces:
  - `func RemovalSteps(p *Profile, rec *Record, keepDaemon bool) ([]step.Step, error)`:
    - the TLS unit disabled and stopped (`systemctl disable --now <TLSUnit>`), or the token removed on OpenRC;
    - the recorded files removed, and only those;
    - keys restored (`RestoreKeys`);
    - the record rewritten without the removed parts, and deleted when empty except `CRB`, which stays recorded.
  - `func UninstallScript(rec *Record, p *Profile) string`: the same, as a POSIX fragment for `linuxUninstallScript`, inserted **before** `rm -rf /var/lib/norca-deployer`.
  - `t.libvirtRecord *libvirt.Record`, set in `probeAll` for **every Linux node** (one `FileExists(RecordPath)` plus a read).
  - `func (r *Runner) removeLibvirt(t *target) error`: for an unselected node with a record, or with migration off and `rec.TLS`. The daemon restart goes through `restartLibvirt`, so it is deferred during a migration.

- [ ] **Step 1: Write the failing tests.**
  - `TestRemovalStepsSystemd`: Debian removes the files named in the record, runs `systemctl disable --now 'libvirtd-tls.socket'`, never contains `apt-get remove`, `purge` or `rm -rf /etc/libvirt`, and keeps `libvirt-guests` as it is.
  - `TestRemovalStepsOpenRC`: Alpine removes the token and keeps `--verbose`.
  - `TestRemovalOnlyRecordedPaths` (Review Focus 4): a record with one file removes only that one, even when `/etc/pki/qemu/server-key.pem` exists on the fake node.
  - `TestProbeRecordOnEveryLinuxNode`: with the block absent, every Linux target of a three-node fake inventory got one `FileExists("/var/lib/norca-deployer/libvirt")` call; Windows targets none.
  - `TestRemoveWhenBlockDropped`: a node with a record and no block gets the removal steps; a node without a record gets none.
  - `TestRemovalDefersWhileMigrating` (Review Focus 3): with busy domains, the removal writes the marker, does not restart, stops nothing, and leaves the TLS unit enabled until the restart can run. The next run with no migration completes the removal.
  - `TestDecommissionRemovesLibvirtBeforeStateDir`: `linuxUninstallScript` with a record contains the libvirt fragment, and its index is below the index of `rm -rf /var/lib/norca-deployer`.

- [ ] **Step 2: Run the tests to see them fail.** Run: `go test ./internal/platform/libvirt/ ./internal/engine/ -run 'Removal|Probe|RemoveWhen|Decommission' -count=1`. Expected: FAIL.

- [ ] **Step 3: Implement.** In the deferred case, keep the listener until the restart runs: the listener stop happens together with the restart. Extend `linuxUninstallScript` with the fragment through a parameter (no global state).

- [ ] **Step 4: Run the tests to see them pass.** Run: `go test ./internal/... -count=1`. Expected: `ok`.

- [ ] **Step 5: Commit** ("libvirt: remove what the deployer added; decommission first removes it").

---

### Task 10: `/dev/kvm` and version-mismatch warnings

**Files:**
- Create: `internal/platform/libvirt/checks.go`, `checks_test.go`
- Modify: `internal/engine/libvirt.go`, `internal/engine/runner.go` (after `restartClients` of the clients phase)

**Interfaces:**
- Produces:
  - `func KVMWarning(conn connector.Connector) string`: when `test -c /dev/kvm` fails and `grep -Eq 'vmx|svm' /proc/cpuinfo` fails, it returns `"no /dev/kvm: VMs run with QEMU's emulation (TCG), much slower"`. When `/dev/kvm` exists but its group is not `kvm` or its mode is not `0660`: `"/dev/kvm is <mode> <group>, expected 0660 kvm"`. Otherwise `""`.
  - `func Versions(conn connector.Connector, p *Profile) (libvirt, qemu string, err error)`: from `<DaemonVersionCmd> --version` and `<QEMUBinary> --version`, as major.minor.
  - `func VersionWarning(v map[string][2]string) string`: when more than one major.minor exists among the VM hosts it returns `"libvirt/QEMU versions differ between the VM hosts (<host>: libvirt <a>, QEMU <b>; ...): live migration from a newer QEMU to an older one can fail"`; otherwise `""`.
  - Engine: `KVMWarning` is printed as `[WARN] [<host>] libvirt: ...` in the libvirt step. `VersionWarning` is printed once after all clients are prepared, only with `MigrationOn()`.

- [ ] **Step 1: Write the failing tests.**
  - `TestKVMWarningMissing`, `TestKVMWarningWrongMode` and `TestKVMWarningOK` use fake connector outputs.
  - `TestVersionsParse`: `libvirtd (libvirt) 9.0.0` gives `9.0`; `QEMU emulator version 7.2.18 (Debian ...)` gives `7.2`; `/usr/libexec/qemu-kvm --version` output `QEMU emulator version 10.1.0 (qemu-kvm-10.1.0-24.el9_9.1)` gives `10.1`.
  - `TestVersionWarning`: equal versions give `""`; `{a: 9.0/7.2, b: 11.10/10.1}` gives a message containing `can fail`, `a:` and `b:`.
  - `TestVersionWarningOnlyWithMigration` (engine): with migration off, nothing is printed.

- [ ] **Step 2: Run the tests to see them fail.** Run: `go test ./internal/platform/libvirt/ ./internal/engine/ -run 'KVM|Version' -count=1`. Expected: FAIL.

- [ ] **Step 3: Implement.**

- [ ] **Step 4: Run the full suite and the linters.** Run: `go test -count=1 ./... && go vet ./... && test -z "$(gofmt -l .)" && golangci-lint run ./...`. Expected: all clean.

- [ ] **Step 5: Commit** ("libvirt: /dev/kvm and version warnings").

---

### Task 11: Documentation and CHANGELOG

**Files:**
- Create: `doc/libvirt.md`
- Modify: `doc/README.md` (a row), `doc/supported-platforms.md` (a line and a link), `doc/host-packages-and-scripts.md` (the order list gets the libvirt step and the candidate check), `doc/security.md` (a section "libvirt CA per region"), `doc/configuration.md` (the `libvirt` block and the node `libvirt` keys, if the file lists plan keys), `CHANGELOG.md` (`## Unreleased` → `### Added`)

**Interfaces:**
- Consumes: the messages and defaults of Tasks 1-10, copied exactly.

- [ ] **Step 1: Write `doc/libvirt.md`** with the outline of §13:
  1. What the block prepares and what it does not;
  2. The keys with defaults and an example, plus the per-node override;
  3. The support table per OS (§4.1 packages, repositories, units; Fedora/CentOS Stream, Windows, arm64);
  4. `/dev/kvm` and TCG;
  5. Live migration (the model, the CA per region and configuring your own, files, firewall, address, deferred restart, why TLS and not SSH);
  6. The order in `apply` and what a second apply does;
  7. Removal;
  8. Limits (no RBD pool test without Ceph, no uninstall, inventory nodes only, one block).

  Add a `<!-- description: ... -->` line like the other pages. Follow the doc formatting style of the repo (bold, lists and boxes by hand).
- [ ] **Step 2: Update** the other pages and `CHANGELOG.md`. One `### Added` entry names the block, the options, migration over TLS with the CA per region, the deferred restart and the removal, and links `doc/libvirt.md`.
- [ ] **Step 3: Check.** Every message quoted in the docs exists in the code: `grep -rn "<message>" internal pkg` for each quoted string. Every relative link resolves: `for f in doc/*.md; do grep -o '](\([^)#]*\)' "$f"; done`, then check each target exists. Read the new text once more against the Wording rule of the Global Constraints.
- [ ] **Step 4: Commit** the doc paths and `CHANGELOG.md` ("doc: libvirt on the hosts").

---

### Task 12 (later, in the norca-lab repo): lab case `libvirt`

Runs after Tasks 1-11 are merged into the deployer's `main` (or from the branch with a `-BinDir` built from it; see the lab README "run from a worktree"). It needs the user first: the user enables nested virtualization while nt-r1-dc1..3 are off:

```powershell
Set-VMProcessor -VMName nt-r1-dc1,nt-r1-dc2,nt-r1-dc3 -ExposeVirtualizationExtensions $true
```

On 2026-12-05 it was `False` on every lab VM.

**Files (norca-lab):**
- Create: `cases/libvirt/plan.yaml.tmpl`, `labctl/libvirt.go`, `labctl/libvirt_test.go`
- Modify: `run-tests.ps1` (`ValidateSet` and the case block), `README.md` (the cases table), `artifacts/` (a cirros image, downloaded once with its checksum: `cirros-0.6.2-x86_64-disk.img`, the SHA-256 from the cirros download site, verified)

**Interfaces:**
- Consumes: the deployer `libvirt` block (Task 1) and its messages; labctl's `checker`, `VM` and SSH helpers (see `labctl/alpine.go`).
- Produces: `func verifyLibvirt(c *checker)` registered for the case `libvirt`.

**The case:** region `r1`. nt-r1-dc1 is the server and the firewall negative check; it is not a VM host. The clients nt-r1-dc2 and nt-r1-dc3 are the VM hosts. Nested virtualization is enabled on all three, so the server can become a third VM host later.

- [ ] **Step 1: Write the failing unit test** `TestLibvirtPlanTemplate`. The rendered plan has `libvirt.hosts` equal to the clients nt-r1-dc2 and nt-r1-dc3, `rbd: true`, `migration.enabled: true`, and `tuning.firewall.default_deny: true`.
- [ ] **Step 2: Write `verifyLibvirt`.** The checks, in order, each a `c.check(...)` line:
  1. `/dev/kvm` exists on nt-r1-dc2 and nt-r1-dc3 (`test -c /dev/kvm`). Without it the case **stops** with "enable nested virtualization (Set-VMProcessor ... -ExposeVirtualizationExtensions $true) and start again". It does not fall back to TCG.
  2. The apply succeeds. The deployer output has no `[WARN] ... no /dev/kvm`.
  3. `systemctl is-active libvirtd.socket libvirtd-tls.socket` on each host.
  4. `virsh -c qemu+tls://<peer>/system list` works both ways between dc2 and dc3, as root.
  5. From nt-r1-dc1 (not a VM host) `nc -z -w3 <dc2> 16514` fails (the firewall).
  6. `virsh pool-capabilities | grep "type='rbd' supported='yes'"` on each host. This is the RBD capability check only; there is no Ceph in the lab.
  7. A cirros guest is defined on dc2 from a qcow2 copy of the image on a **shared** path. Shared storage is a lab-only NFS export on nt-r1-dc1 at `/srv/vmimages`, mounted at the same path on both hosts by the case's `post_packages` script. The guest has 256 MiB, `type='kvm'`, and its serial console logged to a file. It is started, and the case waits for `login:` in the console log.
  8. `virsh migrate --live --p2p --tls --verbose cirros qemu+tls://<dc3>/system` succeeds. `virsh -c qemu+tls://<dc3>/system domstate cirros` is `running`, and the console log on dc3 continues.
  9. It is migrated back to dc2.
  10. A second apply prints no restart for the agent or libvirt.
  11. A configuration change applied while a migration runs: start a migration with `--bandwidth 1` in the background, apply with a changed `port_max`. The output contains `deferred to the next apply`, the migration completes, and the next apply restarts libvirtd.
  12. Inactive domains never defer a restart (final review C1): on dc2, define a template domain (defined, never started) and a second cirros domain that is started and then shut off (`virsh shutdown`, wait for `shut off`). `virsh list --all` shows both as `shut off`. Change a configuration value of the block that reaches dc2 (for example `port_max` again) and apply. The output has no `deferred to the next apply` and no `cannot determine whether a migration runs` for dc2, libvirtd on dc2 restarts in this apply, and `/var/lib/norca-deployer/libvirt-restart-pending` is absent on dc2 afterwards. Undefine both domains.
  13. `migration.enabled: false`, then apply: `libvirtd-tls.socket` is inactive, `/etc/pki/libvirt/servercert.pem` is absent, the 16514 rules are gone, and the guest still runs.
  14. The block removed: the packages and `libvirtd.socket` are still there.
  15. Cleanup: destroy and undefine the guest, unmount, restore the plan.
- [ ] **Step 3: Run** `go test ./labctl/ -run TestLibvirtPlanTemplate` (labctl module). Expected: PASS.
- [ ] **Step 4: Run the case** with `.\run-tests.ps1 -Cases libvirt` (lab CPU budget: three VMs at 2 vCPU, within 24). Expected: every check `OK`. Record the run log name in the commit message.
- [ ] **Step 5: Commit** in norca-lab (`git add -f` not needed; stage the listed paths; `git commit -s` with the "Manually reviewed:" and Co-Authored-By lines): "cases: libvirt on nt-r1-dc1..3 with live migration over TLS".

---

## Self-review (done while writing)

- **Spec coverage:**
  - §3 (block, override, host_packages precedence): Tasks 1 and 3.
  - §4 (table, repositories, Fedora/CentOS Stream, Windows, arm64, minimums): Tasks 1 and 2.
  - §5 (validate): Task 1.
  - §6.1 (static preflight, config conflicts): Tasks 3 and 5.
  - §6.1a (addresses before the parallel prepare): Task 7.
  - §6.2 (candidate check in the install step): Task 3.
  - §6.3 (CRB): Task 3.
  - §6.4 (units, libvirt-guests, default network, `/dev/kvm`, deferred restart): Tasks 4, 8 and 10.
  - §7.2 (CA per region, DN, SANs): Task 6.
  - §7.3 (files, keys, shipped defaults, record, marker): Tasks 3, 5, 7 and 8.
  - §7.4 (firewall): Task 7.
  - §7.5 (addresses): Task 7.
  - §8 (removal, probe, decommission order): Task 9.
  - §9.3 (SELinux labels): Task 7.
  - §10 (idempotency): the second-run assertions in Tasks 4, 5 and 12.
  - §11 (tests): Tasks 4, 7 and 12.
  - §13 (docs): Task 11.
  - Q10 (meta for the driver) is deferred to the driver; nothing to build.
- **Types:** these names are used the same way across tasks: `Profile`, `Options`, `Package`, `Candidate`, `Record`, `RecordedKey`, `RecordedToken`, `Key`, `Default`, `ConflictError`, `TLSFiles`, `MigrationsRunning`, `RestartMarker`, `RecordPath`, `restartLibvirt`, `libvirtAddrs`, `libvirtCA`.
- **Review Focus:** each of the five lines has its test in the owning task (Tasks 3, 5, 6, 7 and 9).
- **Open points for the implementer:**
  - the norca-pki support for OU and dual EKU (Task 6 says what to do if it is missing);
  - whether libvirtd runs in a privileged container (Task 7 skips with the reason and moves the check to Task 12);
  - the exact `domstate` reason strings (Task 8 matches `migrat`, which is to be verified in Task 12).
