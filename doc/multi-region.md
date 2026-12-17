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

Plans in one directory share the CA and the gossip key. That works, since the regions never talk to each other, but a stolen CA key or gossip key is then one of every region. The management token is of each region: its default file names the region (`.norca-deployer/management-token-<region>`), so the plans of several regions in one directory never read each other's token. A plan that sets `security.acl.management_token_output` itself needs a file of its own in each region.

What `apply` writes into the cluster of a region is recorded with the region of the plan, so the plans of several regions in one directory do not skip each other's writes.

## The CLI and the API

Point the CLI at an address of the region it works on, with a token of that region:

```sh
NORCA_ADDR=https://eu-central.example.com:4646 NORCA_TOKEN=<token of eu-central> norca job status
NORCA_ADDR=https://us-east.example.com:4646    NORCA_TOKEN=<token of us-east>    norca job status
```

A job, a Rigger stack or a GitOps binding is submitted in each region on its own. A stack or a binding that names a region is refused by the servers of any other region, so let it name none (it is then of the region of the servers it reaches) or the region it is sent to.

## The region links of the UI

The web UI of a region shows its own region. Its region switcher links to the UIs of the other regions that the plan lists in `ui.region_urls` ([configuration](configuration.md#ui)); the deployer writes them into the `ui` block of every agent:

```yaml
ui:
  region_urls:
    eu-central: https://eu-central.example.com:4646/ui
    us-east: https://us-east.example.com:4646/ui
```

Put the same map into the plan of every region: the agents ignore the entry of their own region. The UI of the other region asks for a sign-in with a token of that region.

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
