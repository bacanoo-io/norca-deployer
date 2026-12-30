# Multi-Region

When Norca runs in several regions, every region is its own cluster. Nearby sites with low latency can also be datacenters of one region (see [one region over several datacenters](multi-datacenter.md)).

A region has its own servers and Raft quorum, its own ACLs and tokens, and its own namespaces, node pools, policies, secrets and objects. Nothing joins the regions, and nothing is replicated or forwarded between them:

- A server joins only the servers of its own region, and it refuses a Serf member of another region.
- A request for another region (`-region` of the CLI, `?region=` of the API) is refused with HTTP 400, "region `<b>` is not served here: every region is its own cluster; send the request to an address of region `<b>`".
- `/v1/regions` lists only the region of the servers.
- Workload mTLS and service discovery are region-local. A service finds and trusts only the services of its own region.

To let a service of one region reach a service of another region, link the regions with the region-link module of the norca registry (see [Region links](https://bacanoo-io.github.io/norca-doc/docs/networking/region-links/)).

## One plan per region

Write one plan for each region. We recommend that you keep each plan in a directory of its own. Each region then has its own CA (`certs/`), its own gossip key (`.norca-deployer/gossip.key`), its own management token and its own deployer state.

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

Each plan joins the servers of its own inventory (`retry_join`) and bootstraps the ACLs of its own region. It writes what it manages (ACL policies, node pools, namespaces, secrets and its Rigger stack) into its own cluster.

The nodes of all regions can be in one [inventory directory](inventory.md), next to the directories of the plans. Each plan then names it with `inventory.dir` and reads the files of its own region. You write what the nodes of all regions have in common only once. The regions are still clusters of their own, because the directory shares files and not state.

Plans in one directory share the CA and the gossip key. That works, because the regions never talk to each other. But a stolen CA key or gossip key is then a key of every region. If you [replace the CA](ca-rotation.md#several-regions-with-one-ca), you have to apply the plan of every region for each step.

The management token belongs to one region also in a shared directory. Its default file has the name of the region (`.norca-deployer/management-token-<region>`), so the plans of several regions in one directory never read each other's token. If a plan sets `security.acl.management_token_output` itself, it needs a file of its own in each region.

`apply` records what it writes into the cluster of a region together with the region of the plan. So the plans of several regions in one directory do not skip each other's writes.

Two regions with the same private addresses need a directory for each plan. Behind [bastions](configuration.md#bastions), a node in each of two regions can have the address `10.0.0.11`. The deployer stores the SSH host key of a node under its address, in `.norca-deployer/known_hosts` next to the plan. If both plans are in one directory, the deployer refuses the second region because of a changed host key. If the plans must share a directory, give the nodes of one region a [`known_hosts_file`](security.md#ssh-host-keys) of their own that has their keys.

## Region links

The links of the region-link module trust one link root, which the regions share. The root signs a link intermediate for each region, and each intermediate is for that region only. Each region signs the certificates of its links with its link intermediate.

With `security.region_links`, the deployer looks after the root and the intermediates, so nobody makes a link certificate by hand. Put the same section into the plan of every region:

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

### The link root

If `ca_dir` holds no root and the region has no intermediate, the first `apply` creates the root (ECDSA P-256, valid for 10 years). Apply one region first, and commit `ca_dir` to the plan repository to keep it before you apply the next region. Two first applies at the same time on two machines make two roots.

`ca_dir` can also hold a root that you made with `norca mtls link-ca create-root -out <dir>`. If you keep the root in another place, name its files with `ca: "<certificate>,<key>"`. The deployer never writes these files.

The key of the root is the one secret of the links, because whoever has it can make an intermediate for any region. If there is a master key (see [Security](security.md#the-link-root-of-region-links)), the deployer writes the root key encrypted, in the form of its other secrets. You can then commit `ca_dir` to the plan repository, and every machine or CI runner that has the master key can use it.

Without a master key, the deployer writes the root key in the clear (mode 0600) and `apply` warns. Create a master key before you share `ca_dir`. The next `apply` then encrypts the root key in place.

Every plan that shares `ca_dir` must use the same master key. This is the same `NORCA_DEPLOYER_SECRET_KEY`, `--secret-key` or `--secret-key-file`, or a copy of the same `.norca-deployer.key` in `eu-central/` and `us-east/`. The deployer reads `.norca-deployer.key` from the directory from which you apply a plan. So if you create a master key for each region, the root key is encrypted for one region only.

### The link intermediate

When there is a root, `apply`, `gitops run` and `gitops daemon` look at the intermediate of the region. The region gets a new intermediate in these cases:

- It has none.
- Less than a third of the lifetime of its intermediate is left, counted from the start to the end of the validity of this intermediate. An intermediate that the deployer signs is valid for 2 years, or for less if the root ends sooner.
- A request waits for an intermediate. To renew the intermediate of a region early, run `norca mtls link-ca request` in the region. The next `apply`, `gitops run` or pass of `gitops daemon` completes the request.

A `gitops run` in plan-only mode only reports that an intermediate is due.

The servers make the key of the intermediate, and this key never leaves the region. The deployer signs the request of the servers for the region of the plan. A new intermediate chains to the same root, so the links of the other regions notice nothing.

`apply` uses the management token. `gitops run` and `gitops daemon` use the token of the environment (`NORCA_TOKEN`). This token needs `operator:read` to check the intermediate and `operator:write` to renew it.

### A region keeps its root

A region that has an intermediate keeps its root. If `ca_dir` holds no root, or another root that is not part of a rotation of `ca_dir`, the deployer stops this step with an error and changes nothing. The error names the fingerprint of the root of the region and the directory in which the deployer looked.

The same is true after the servers dropped an intermediate whose key was lost (`norca mtls link-ca request -force`, after a restore that lost a root key of the keyring). The servers still name the root of the region, and the next `apply`, `gitops run` or pass of `gitops daemon` signs the new intermediate with the root in `ca_dir`.

The deployer does not rotate a root of `ca: "<certificate>,<key>"`. If this root has less than 2 years left, the deployer warns. Rotate the root with `norca mtls link-ca trust` and `install`. When the plan names a root that the region already trusts as its next root, the deployer switches the region to it.

### Region names

A region with links needs a name of letters, digits and `-`. The `-` cannot be first or last, and the name has at most 63 characters. The link trust domain of the region is `<lowered region>.link`, with the name in lower case. So the names of two linked regions must also differ in lower case. For example, `US-East` and `us-east` have one trust domain.

### Rotating the link root

The deployer rotates an `AUTO_GENERATE` link root in two steps, the preparation and the switch, without an interruption of the links. After the switch, the previous root goes:

1. The preparation creates the next root in `ca_dir` (`link-root-next.pem` and `.key`, the key encrypted with the master key). `apply`, `gitops run` or a pass of `gitops daemon` does this when less than a third of the lifetime of the root is left. The key `rotate_root_percent_left` changes this limit, in percent. The default of a third is the rule that the servers use for their own workload CA. If you want a rotation now, `norca-deployer pki rotate-link-root` prepares the next root at once.

   The preparation also records in `link-rotation.json` when the next root becomes the root. This is after `activation_delay` (default `720h`, 30 days). From the preparation on, each run of a region makes the servers of the region trust the next root besides the root (`norca mtls link-ca status` shows it as the next root). The next root enters the link bundle of the tasks at once, and it signs nothing yet.
2. The switch makes the next root the root of `ca_dir`. The first `apply`, `gitops run` or pass of `gitops daemon` after the activation time does this. If the key of the next root is encrypted, the switch needs the master key. Without it, the region stays on its present root, and a warning names the last day of this root. It deletes the old root key, which signs nothing anymore, and installs an intermediate of the new root in the region, which switches the region. The old root stays in the link bundle of the region as the previous root, so the links with the regions that did not switch yet keep working.

   If the servers of a region do not trust the new root yet, because the region missed every run during the delay, the region trusts the new root first and then switches. This works only until the previous root goes, which is the next step. After that, the region needs your help, as the end of this section describes.
3. At the end, the previous root goes. A link certificate lasts at most 24 hours, whatever [`mtls.leaf_cert_ttl`](configuration.md#mtls) of the servers says. A shorter `leaf_cert_ttl` makes it shorter. So the first run after 24 hours and `previous_root_grace` (default `1h`), counted from the switch of `ca_dir`, lets the previous root go. It takes the previous root out of `link-rotation.json`, and it deletes the file unless the file still lists roots that `pki rotate-link-root --immediately` replaced. The previous root leaves the link bundle of each region at the next run of the region.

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

- Commit `ca_dir` after each step that changed it, because the plans of every region must use the same next root and the same root. The run that changed it warns: `The link root rotation changed ...`. If the plans of the regions run on several machines, each with a copy of `ca_dir`, each copy can prepare a next root of its own. Then commit one of them (the first) to every copy before the activation. The runs of the other regions trust that one instead of their own.
- Run every region within the activation delay, so that each region trusts the next root before any region switches. To run a region, `apply` it or keep its `gitops daemon` running. If a region did not trust the next root when another region switched, it cannot verify the links of the region that switched until it runs itself.
- Run every region soon after the activation, all of them together. Each region switches at its own first run after the activation. The previous root leaves the link bundle of a region at the first run of the region after a day and `previous_root_grace`, counted from the switch of its `ca_dir`. If a region that trusts the new root switches later than that, its links fail until it switches and its tasks renew their link certificates.

A rotation waits while a previous root is still trusted, and `ca_dir` keeps at most one next root.

A region that had no run from the preparation until the previous root went cannot switch by itself. Its `apply` stops with an error that says that the region "neither trusts it as its next root nor uses a root that this ca_dir rotated or replaced", and the steps after the link CA do not run. The deployer does not go on here, because it cannot tell this region from a region with a foreign root. Do this:

1. Make sure that `ca_dir` is the one that the other regions use, and that the fingerprint of the region in the error is the one of your old root.
2. Run `norca mtls link-ca trust link-root.pem` with the `link-root.pem` of `ca_dir`, against the servers of this region and with a token that has `operator:write`.
3. Run `apply` for this region. It switches the region to the root.

Until then, the links of this region fail.

### Replacing a compromised root

If the root is compromised, replace it in one step with `norca-deployer pki rotate-link-root --immediately`. The command makes a new root in `ca_dir` at once, gives up a next root that was prepared, and lists the old roots as replaced in `link-rotation.json`.

Each region then moves to the new root at its next `apply`, `gitops run` or pass of `gitops daemon` (`norca mtls link-ca install -replace-root`).

Until every region moved, the links between a region that moved and a region that did not move fail, because the old roots leave the link bundle of a region at once when it moves. So commit `ca_dir` and apply every region right after the command.

If the command is interrupted, the next `apply`, `gitops run` or pass of `gitops daemon` finishes the replacement. Commit `ca_dir` after that run.

The deployer never starts a replacement on its own.

## The CLI and the API

Point the CLI at an address of the region that it works on, with a token of that region:

```sh
NORCA_ADDR=https://eu-central.example.com:4646 NORCA_TOKEN=<token of eu-central> norca job status
NORCA_ADDR=https://us-east.example.com:4646    NORCA_TOKEN=<token of us-east>    norca job status
```

Submit a job, a Rigger stack or a GitOps binding in each region on its own. If a stack or a binding names a region, the servers of any other region refuse it. So let it name the region to which you send it, or no region. Without a region, it belongs to the region of the servers that it reaches.

## The web UI of a region

The web UI of a region manages only that region and links to no other region. Open the UI of each region at an address of that region, and sign in with a token of that region.

## One GitOps repository for every region

Bind the same repository in the plan of each region. The stack names no region, so the servers of each region take it as a stack of their own region and apply it there. The file `regions/<region>.vars.hcl` of the stack sets the values of that region. The servers read this file, and the binding needs no entry for it:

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

The binding is the same in the plan of each region:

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

In `eu-central` the stack runs with 5 replicas, and in `us-east` with the default of 2. Each region gets its own domain. The file of another region is never read.

The values of the run (the `values` and `values_files` of the binding) win over the region file, variable by variable. [One repository for several regions](gitops.md#one-repository-for-several-regions) shows how to raise a values file of the region above the entries before it.

A binding can name its region (`region: eu-central`) as a check. A run against the servers of another region is then refused before anything is fetched.

## Order

The regions are independent, so you can apply their plans in any order, one at a time or at once. To check a region, run `norca operator api /v1/regions` on one of its servers. The answer lists that region.
