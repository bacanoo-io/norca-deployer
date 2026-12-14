# Multi-Region

A Norca cluster can span several regions. (Nearby sites with low latency can also be datacenters of one region: see [one region over several datacenters](multi-datacenter.md).)

Every region is on its own: it has its own servers and Raft quorum, its own ACLs and tokens, and its own namespaces, node pools, policies, secrets and objects. Nothing is replicated between the regions. Workload mTLS and service discovery stay in their region too: a service finds and trusts the services of its own region only.

The regions are joined over Serf. That gives two things:

- a request can name another region (`-region` of the CLI, `?region=` of the API), and the servers forward it there. A token is valid in its own region only: the region the request is forwarded to checks it against its own ACLs, so the request needs a token of that region (or ACLs off there). With ACLs, a token of one region is refused in another, unless that region was bootstrapped with the same token;
- the regions are listed: `/v1/regions` and the region list of the UI.

So the plan of a region manages that region: its `apply`, its Rigger stack and its GitOps bindings run with its own management token, in its own region.

## One plan per region

Write one plan per region and keep the plans **in the same directory**. Then they share:

- the CA (`certs/`), so the servers of one region trust those of another when they forward a request;
- the gossip key (`.norca-deployer/gossip.key`), which Serf needs to join the regions.

```text
plans/
  eu-central.yaml
  us-east.yaml
  ap-south.yaml
  certs/              # shared CA
  .norca-deployer/    # shared gossip key, the state of each region
```

Each plan bootstraps the ACLs of its own region. Give each plan its own management token file, so that each region has a token of its own:

```yaml
metadata:
  region: eu-central
security:
  acl:
    enabled: true
    auto_bootstrap: true
    management_token_output: .norca-deployer/management-token-eu-central
```

Without it the plans share `.norca-deployer/management-token`: the region applied later is bootstrapped with the token stored by the first, which is then valid in both, and a request of one plan that names the other region is accepted there. With a token file per region it is refused there.

What `apply` writes into the cluster of a region (ACL policies, node pools, namespaces, secrets) comes from the plan of that region. The records of what it wrote name the region of the plan, so what one region wrote does not skip the write in another.

## Joining the regions

```yaml
metadata:
  region: us-east
federation:
  join:                 # servers of another region
    - 10.8.0.10         # host or host:serf_port (default: network.ports.serf)
    - 10.8.0.11
    - 10.8.0.12
```

- The `join` addresses are added to the servers' `retry_join`. A new region needs the servers of one region that is already joined.
- `federation` has no other key. `authoritative_region` and `replication_token_file` are refused: every region is on its own; configure the regions with one GitOps repository and `regions/<region>.vars.hcl`.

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

## Order

1. Apply first the region whose servers the other plans name in `join`: the servers join what they reach when they start.
2. Apply the other regions. Each starts as a cluster of its own and joins the regions over Serf.

Check the result with `norca operator api /v1/regions` on any server: it lists every region.
