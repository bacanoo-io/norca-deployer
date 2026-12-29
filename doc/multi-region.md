# Multi-Region

Norca runs in several regions as several clusters: **every region is its own cluster**. (Nearby sites with low latency can also be datacenters of one region: see [one region over several datacenters](multi-datacenter.md).)

A region has its own servers and Raft quorum, its own ACLs and tokens, and its own namespaces, node pools, policies, secrets and objects. Nothing joins the regions, and nothing is replicated or forwarded between them:

- a server joins the servers of its own region only: a Serf member of another region is refused;
- a request for another region (`-region` of the CLI, `?region=` of the API) is refused with HTTP 400, "region `<b>` is not served here: every region is its own cluster; send the request to an address of region `<b>`";
- `/v1/regions` lists the region of the servers only;
- workload mTLS and service discovery are region-local: a service finds and trusts the services of its own region only. To let a service of one region reach a service of another, link the regions with the region-link module of the norca registry: see [Region links](https://bacanoo-io.github.io/norca-doc/docs/networking/region-links/).

## One plan per region

Write one plan per region. Keep each plan **in a directory of its own** (recommended): each region then has its own CA (`certs/`), its own gossip key (`.norca-deployer/gossip.key`), its own management token and its own deployer state.

```text
regions/
  eu-central/
    cluster.yaml        # metadata.region: eu-central
    certs/              # the CA of eu-central
    .norca-deployer/    # the gossip key, the management token and the state of eu-central
  us-east/
    cluster.yaml
    certs/
    .norca-deployer/
```

```yaml
metadata:
  name: shop-eu-central
  region: eu-central
security:
  tls_enabled: true
  gossip_encryption_key: AUTO_GENERATE
  acl:
    enabled: true
    auto_bootstrap: true
```

Each plan joins the servers of its own inventory (`retry_join`), bootstraps the ACLs of its own region, and writes what it manages (ACL policies, node pools, namespaces, secrets, its Rigger stack) into its own cluster.

The machines of all regions can be in one [inventory directory](inventory.md), next to the directories of the plans. Each plan then names it with `inventory.dir` and reads the files of its own region, and what the machines of all regions have in common is written once. The regions stay clusters of their own: the directory shares files, not state.

Plans in one directory share the CA and the gossip key. That works, since the regions never talk to each other, but a stolen CA key or gossip key is then one of every region. The management token is of each region: its default file names the region (`.norca-deployer/management-token-<region>`), so the plans of several regions in one directory never read each other's token. A plan that sets `security.acl.management_token_output` itself needs a file of its own in each region.

What `apply` writes into the cluster of a region is recorded with the region of the plan, so the plans of several regions in one directory do not skip each other's writes.

**Two regions with the same private addresses need a directory for each plan.** Behind [bastions](configuration.md#bastions), a node in each of two regions can have the address `10.0.0.11`. The deployer stores the key of a node under its address, in `.norca-deployer/known_hosts` next to the plan. When both plans are in one directory, the second region is refused with a changed host key. If the plans must share a directory, give the nodes of one region a [`known_hosts_file`](security.md#ssh-host-keys) of their own that has their keys.

## Region links

The links of the region-link module trust one **link root**, shared by the regions, and each region signs the certificates of its links with a **link intermediate** that the root signed for that region only. With `security.region_links` the deployer keeps both: nobody makes a link certificate by hand. Put the same block into the plan of every region:

```yaml
security:
  region_links:
    ca: AUTO_GENERATE
    ca_dir: ../link-ca   # the same directory for the plans of every region
```

```text
regions/
  link-ca/
    link-root.pem       # the link root (a certificate, public)
    link-root.key       # its key, encrypted with the master key
    link-root-next.pem  # during a rotation: the next root and its key
    link-root-next.key
    link-rotation.json  # during a rotation: its state
  eu-central/
    cluster.yaml
  us-east/
    cluster.yaml
```

- **The root.** The first `apply` that finds no root in `ca_dir`, for a region without an intermediate, creates it (ECDSA P-256, valid for 10 years). Apply one region first and keep `ca_dir` (commit it to the plan repository) before you apply the next: two first applies at once, on two machines, would make two roots. `ca_dir` may also hold a root made by `norca mtls link-ca create-root -out <dir>`; `ca: "<certificate>,<key>"` names the files of a root kept elsewhere, which the deployer never writes.
- **The intermediate.** `apply`, `gitops run` and `gitops daemon` then look at the intermediate of the region. It gets one when it has none, when less than a third of its own lifetime is left (from its start to its end of validity; 2 years for an intermediate the deployer signs, less when the root ends sooner), or when a request waits for one: run `norca mtls link-ca request` in a region to renew its intermediate early, and the next `apply`, `gitops run` or pass of `gitops daemon` completes it (a `gitops run` in plan-only mode only reports that one is due). The servers make the key of the intermediate, which never leaves the region; the deployer signs the request with the region of the plan. A new intermediate chains to the same root, so the links of the other regions notice nothing.
- **Never a stray root.** A region that has an intermediate keeps its root: when `ca_dir` holds no root, or another one that is not part of a rotation of `ca_dir`, the step stops with an error that names the fingerprint of the region's root and the directory it looked in, and changes nothing. The same holds after the servers dropped an intermediate whose key was lost (`norca mtls link-ca request -force`, after a restore that lost a root key of the keyring): they still name the root of the region, and the next `apply`, `gitops run` or pass of `gitops daemon` signs the new intermediate with the root in `ca_dir`. A root of `ca: "<certificate>,<key>"` is not rotated by the deployer: when it has less than 2 years left the step warns; rotate it with `norca mtls link-ca trust` and `install`, and once a region trusts the root the plan names as its next root, the step switches the region to it.
- **Region names.** A region with links needs a name of letters, digits and `-` (not first or last, at most 63 characters): its link trust domain is `<lowered region>.link`. The names of two linked regions must differ after lowering (`US-East` and `us-east` have one trust domain).

### Rotating the link root

The deployer rotates an `AUTO_GENERATE` link root in two steps, without an interruption of the links:

1. **Preparation.** When less than a third of the lifetime of the root is left (`rotate_root_percent_left`, in percent; a third by default, the rule the servers use for their own workload CA), `apply` or a pass of `gitops daemon` creates the next root in `ca_dir` (`link-root-next.pem` and `.key`, the key encrypted with the master key) and records in `link-rotation.json` when it becomes the root: after `activation_delay` (default `720h`, 30 days). `norca-deployer pki rotate-link-root` prepares it at once, for a rotation you want now. Each run of a region from then on has the servers of the region trust the next root besides the root (`norca mtls link-ca status` shows it as the next root): it enters the link bundle of the tasks at once, and signs nothing yet.
2. **Switch.** The first `apply`, `gitops run` or pass of `gitops daemon` after the activation time makes the next root the root of `ca_dir` (the old root key is deleted: it signs nothing any more) and installs an intermediate of the new root in the region, which switches it. The old root stays in the link bundle of the region as the **previous root**, so the links with the regions that have not switched yet keep working. A region whose servers do not trust the new root yet (it missed every run during the delay) trusts it first, then switches.
3. **End.** A link certificate lasts at most 24 hours (whatever [`mtls.leaf_cert_ttl`](configuration.md#mtls) of the servers says; a shorter `leaf_cert_ttl` makes it shorter), so once 24 hours and `previous_root_grace` (default `1h`) have passed after the switch of `ca_dir`, the next run lets the previous root go: `link-rotation.json` is removed, and the previous root leaves the link bundle of each region at its next run.

```yaml
security:
  region_links:
    ca: AUTO_GENERATE
    ca_dir: ../link-ca
    rotate_root_percent_left: 33   # default: a third of the lifetime
    activation_delay: 720h          # default
    previous_root_grace: 1h         # default
```

What the rotation needs from you:

- **Commit `ca_dir`** after each step that changed it (the run warns: `The link root rotation changed ...`): the plans of every region must use the same next root and the same root. Where the plans of the regions run on several machines, each with a copy of `ca_dir`, each copy may prepare a next root of its own: commit one of them (the first) to every copy before the activation, and the runs of the other regions trust that one instead of their own.
- **Run every region within the activation delay**: `apply` it, or keep its `gitops daemon` running, so that each region trusts the next root before any region switches. A region that did not trust it when another region switched cannot verify the links of that region until it runs.
- **Run every region soon after the activation**, together: each region switches at its own first run after it, and the previous root leaves a region's link bundle at its first run a day and `previous_root_grace` after the switch of its `ca_dir`. A region that switches later than that has its links fail until it switches and its tasks renew their link certificates.

A rotation waits while a previous root is still trusted, and `ca_dir` keeps at most one next root.

**A compromised root** is replaced in one step: `norca-deployer pki rotate-link-root --immediately` makes a new root in `ca_dir` at once, gives up a next root, and lists the old roots as replaced in `link-rotation.json`. Each region then moves to the new root at its next `apply`, `gitops run` or pass of `gitops daemon` (`norca mtls link-ca install -replace-root`): the old roots leave its link bundle at once, so **the links between a region that moved and one that has not fail until every region has moved**. Commit `ca_dir` and apply every region right after the command. If the command is interrupted, the next `apply` or pass of `gitops daemon` finishes the replacement. Commit `ca_dir` after it. The deployer never starts a replacement on its own.

The root key is the one secret of the links: whoever has it can make an intermediate for any region. With a master key (see [Security](security.md#the-link-root-of-region-links)) it is written encrypted in the form of the other secrets of the deployer, so `ca_dir` can be committed to the plan repository and used by every machine or CI runner that has the master key. Without one it is written in the clear (mode 0600) and `apply` warns; create a master key before you share `ca_dir`, and the next `apply` encrypts the key in place. Every plan that shares `ca_dir` must use the same master key (the same `NORCA_DEPLOYER_SECRET_KEY`, `--secret-key` or `--secret-key-file`, or a copy of the same `.norca-deployer.key` in `eu-central/` and `us-east/`): `.norca-deployer.key` is read from the directory a plan is applied from, so a key created per region would encrypt the root key for one region only.

`apply` uses the management token. `gitops run` and `gitops daemon` use the token of the environment (`NORCA_TOKEN`): it needs `operator:read` to check the intermediate and `operator:write` to renew it.

## The CLI and the API

Point the CLI at an address of the region it works on, with a token of that region:

```sh
NORCA_ADDR=https://eu-central.example.com:4646 NORCA_TOKEN=<token of eu-central> norca job status
NORCA_ADDR=https://us-east.example.com:4646    NORCA_TOKEN=<token of us-east>    norca job status
```

A job, a Rigger stack or a GitOps binding is submitted in each region on its own. A stack or a binding that names a region is refused by the servers of any other region, so let it name none (it is then of the region of the servers it reaches) or the region it is sent to.

## The web UI of a region

The web UI of a region manages that region only and links to no other region. Open the UI of each region at an address of that region and sign in with a token of that region.

## One GitOps repository for every region

Bind the same repository in the plan of each region. The stack names no region: the servers of each region take it as a stack of their own region and apply it there. The stack's `regions/<region>.vars.hcl` sets the values of that region; the servers read it, the binding needs no entry for it:

```text
stack/
  stack.hcl
  variables.hcl
  regions/
    eu-central.vars.hcl
    us-east.vars.hcl
```

```hcl
# stack.hcl: no region
rigger {
  name      = "shop"
  namespace = "shop"
}

module "web" {
  source  = "acme/web"
  version = "~> 1.0"
  values  = { replicas = var.replicas, domain = var.domain }
}
```

```hcl
# variables.hcl
variable "replicas" {
  default = 2
}

variable "domain" {}
```

```hcl
# regions/eu-central.vars.hcl
replicas = 5
domain   = "shop.eu.example.com"
```

```hcl
# regions/us-east.vars.hcl
domain = "shop.us.example.com"
```

The binding, the same in the plan of each region:

```yaml
gitops:
  enabled: true
  bindings:
    - name: shop
      namespace: shop
      forgejo:
        url: https://git.example.com/apps/shop.git
        branch: main
        subpath: stack
```

In `eu-central` the stack runs with 5 replicas, in `us-east` with the default 2, and each region gets its own domain. The file of another region is never read. The values of the run (the binding's `values` and `values_files`) win over the region file, variable by variable; [One repository for several regions](gitops.md#one-repository-for-several-regions) shows how to raise a values file of the region above the entries before it.

A binding may name its region (`region: eu-central`) as a check: a run against the servers of another region is refused before anything is fetched.

## Order

The regions are independent: apply their plans in any order, one at a time or at once. Check a region with `norca operator api /v1/regions` on one of its servers: it lists that region.
