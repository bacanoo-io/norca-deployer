# Multi-Region

A Norca cluster can span several regions. (Nearby sites with low latency can also be datacenters of one region: see [one region over several datacenters](multi-datacenter.md).) Each region has its own servers and Raft quorum; the regions are joined over Serf (federation) and forward API requests to each other. ACLs are bootstrapped in one **authoritative region** and replicated to the others.

## One plan per region

Write one plan per region and keep the plans **in the same directory**. Then they share:

- the CA (`certs/`), so the regions trust each other;
- the gossip key (`.norca-deployer/gossip.key`);
- the management token of the authoritative region (`.norca-deployer/management-token`).

```text
regions/
  eu-central.yaml     # authoritative region
  us-east.yaml        # replica
  ap-south.yaml       # replica
  certs/              # shared CA
  .norca-deployer/    # shared gossip key and ACL token
```

## Authoritative region

```yaml
metadata:
  region: eu-central
federation:
  authoritative_region: eu-central
```

It bootstraps ACLs as usual. Its servers get `authoritative_region` in the server block.

With ACLs, its servers also get its own management token as `acl.replication_token`. The leader needs it to delete the namespace of a [tenant](https://bacanoo-io.github.io/norca-doc/docs/features/tenants/): it asks every other region whether the namespace still has jobs there, and it asks with this token, because its own credentials never leave the region. Without the token a federation cannot delete tenants.

- **First apply:** the token does not exist before the bootstrap, so the deployer chooses it: it generates a secret, stores it as `<management_token_output>.pending` (encrypted with the master key), writes it into `norca.hcl` and gives it to `norca acl bootstrap`, which makes it the management token. The servers start with it; no second restart. An apply that stops in between finds the same secret again.
- **Running cluster:** the stored management token is written into `norca.hcl`, so adding the `federation` block restarts the servers one at a time (see [Order](#order)).
- **`auto_bootstrap: false` and no stored token:** the servers get no replication token, and `apply` warns. Put the management token into `management_token_output` and apply again.

`replication_token_file` is refused in the authoritative region: its servers always get its own management token.

## Replica regions

```yaml
metadata:
  region: us-east
federation:
  authoritative_region: eu-central
  join:                                    # servers of the authoritative region
    - 10.8.0.10                            # host or host:serf_port (default: network.ports.serf)
    - 10.8.0.11
    - 10.8.0.12
  replication_token_file: .norca-deployer/management-token
```

- The `join` addresses are added to the servers' `retry_join`, which federates the regions.
- `replication_token_file` (required with ACLs) is the authoritative region's management token. It is written to the servers as `acl.replication_token`.
- A replica region does not bootstrap ACLs: `apply` prints `Region us-east replicates ACLs from eu-central (no bootstrap)`, and what `apply` writes there (secrets, the Rigger stack, GitOps bindings) uses the authoritative token.

## Order

1. Apply the authoritative region. If it already runs, adding the `federation` block changes `norca.hcl` (`authoritative_region`, and with ACLs `acl.replication_token`), so its servers restart one at a time.
2. Apply the replica regions. They start as new clusters and join the authoritative region.

Check the result with `norca operator api /v1/regions` on any server: it lists every region.

## Regional mode

In the regional mode **every region is its own cluster**: one region, the **origin**, publishes the configuration package, and the other regions mirror it. Regions do not replicate ACLs, so there is no authoritative region and no replication token. Setting `federation.origin` turns the mode on.

```yaml
metadata:
  region: us-east
security:
  tls_enabled: true
  acl:
    enabled: true
  pki:
    ca_cert_path: certs/ca.pem
    ca_key_path: certs/ca.key
    spiffe:
      enabled: true
      trust_domain: fed.example.com
federation:
  origin: eu-central
  regions: [eu-central, us-east, ap-south]
  weight: 1
  labels:
    tier: primary
  cidrs:
    - 10.8.0.0/16
  join:
    - 10.8.0.10
  trusted_keys:
    - federation.pub
```

Each plan of the directory checks:

- `regions` holds the `origin` and the region of the plan, each once;
- `security.tls_enabled` and `security.acl.enabled` are on;
- `security.pki.spiffe.trust_domain` is written out, not derived;
- `weight` is 0 or more;
- every plan, the origin's too, names the shared CA certificate with `security.pki.ca_cert_path` (a region must not generate a CA of its own, which the other regions would not trust);
- `security.verify_server_hostname` is `true` unless the plan writes `false`, which only warns;
- each file of `trusted_keys` holds one ECDSA public key in PEM (the `.pub` file of `rigger key generate`), `apply_mode` is `apply` or `plan-only`, and `apply_mode` and `adopt` come with `trusted_keys`. The error names the file that does not read or holds anything else.

`validate` and `apply` also read the other plans of the directory (`*.yaml`, `*.yml`, `*.hcl`) that have `federation.origin`, and **refuse the plan when they disagree** on the `origin`, the set of `regions`, the `trust_domain` or the content of the CA certificate file, and **when two of them keep their management tokens in one file** (`security.acl.management_token_output`). The error names the plan files. A region of `regions` that has no plan in the directory is only a warning. A plan in the directory that is in the regional mode and does not load is an error that names its file; a file that is no plan of the federation is left alone.

`cidrs` opens Serf WAN, RPC and the bus leaf port on the servers to the networks of the other regions, with `apply_firewall_rules`. With `apply_firewall_rules` and no `cidrs`, `validate` warns: where the firewall denies by default (firewalld, or `tuning.firewall.default_deny`), the regions cannot reach each other.

What `apply` does in this mode:

- The servers' `norca.hcl` gets a `federation` block in `server` with `origin`, `regions`, `labels`, `weight` and `allowed_kinds`, and the bus leaf port (`ports.bus_leafnode`), on which the regions link their buses. It has no `authoritative_region` and no `acl.replication_token`.
- Every region bootstraps its own ACLs and writes its own policies, node pools and namespaces. **Each region's management token is in a file of its own:** `security.acl.management_token_output` defaults to `.norca-deployer/management-token-<region>` in this mode (the `.pending` file of the bootstrap follows it). A management token is valid in one region only, so a region never bootstraps with another region's token.
- After the namespaces, `apply` makes what the configuration binding of the region uses: the ACL policy `federation-binding`, a **management token** named `federation-binding`, and the secret `norca-system/gitops/federation/token` that holds it in its item `token`. The token is made once: while the secret holds a token the cluster accepts, a later `apply` makes nothing. When the cluster refuses the stored token (it was deleted, or the cluster was set up anew), `apply` makes a new one and overwrites the secret. The token is never printed. Name no policy of `security.acl.policies` `federation-binding`, and put no secret of `secrets.bootstrap` at `norca-system/gitops/federation/token`: `validate` refuses both.
- **With `trusted_keys`, `apply` writes the configuration binding** (below) after the Rigger stack, whose release of `norca/norca-gitops` registers the kind of the Binding and runs the operator. Without `trusted_keys` it writes no Binding, and the binding is yours to write.
- **A plan without `trusted_keys` leaves a federation Binding of the region as it is**, and the region goes on applying the packages signed by the keys of that object, which the plan does not name: keys taken out of the plan stay trusted there. `federation.binding_without_keys` says what `apply` does when it finds such a Binding `norca-system/federation`:
  - `warn` (the default): `apply` prints a `[WARN]` line and goes on, so a Binding you wrote by hand works. The line names the object and the number of its keys, and the three things to do: name the key files in `federation.trusted_keys` (`apply` then writes them into the object), or remove the object on purpose with `norca object delete -namespace norca-system gitops.norca.io/Binding federation` to stop the region applying the configuration package, or set `binding_without_keys = "refuse"`.
  - `refuse`: `apply` stops with an error that names the same two ways out. The check is the first step on the running cluster, after the nodes are set up and the ACLs bootstrapped (the read needs the API and the management token) and before the decommission, the policies, the namespaces, the secrets and the Rigger stack. A Binding read that fails is an error too.

  A region without that Binding, or with a Binding of that name that has no `federation` block, passes without a line. **Without a management token the Binding cannot be read: `apply` warns that it did not check, in both modes, and goes on.** `validate` and `plan` read no region, so they warn for every plan of the regional mode without `trusted_keys`, and say what `apply` will do.

**The configuration binding applies the package.** It is the Binding `federation` of `norca-gitops` in the namespace `norca-system`, with a `federation` source in place of a repository:

```hcl
kind      = "gitops.norca.io/Binding"
name      = "federation"
namespace = "norca-system"

spec {
  federation {
    trusted_keys = ["-----BEGIN PUBLIC KEY-----\n...\n-----END PUBLIC KEY-----\n"]
  }

  tokens {
    default = "gitops/federation/token"
  }
}
```

- `trusted_keys` are the PEM public keys of the publishers; the package must be signed by one of them.
- `adopt = true` lets the package take over resources of the region that no release owns.
- The binding applies the package as a release, and a release writes namespaces and ACL objects only with a management token: hence the token above.
- `tokens.default` is required: it names the secret of the token the binding applies with.
- The package brings the values of each region (`regions/<region>.vars.hcl`), so a federation Binding takes no `values`, `values_secret` or `key_secret`.
- **A federation Binding names no region:** the package applies in the region of the servers. `norca-gitops` does not fill in its own region for it, as it does for the other Bindings, and a `region` the Binding names is refused, even the local one.
- Any other name or namespace, a second source, or a key that does not parse is refused.

**`apply` writes this Binding from the plan** when `federation.trusted_keys` names the key files:

```hcl
federation {
  origin       = "eu"
  regions      = ["eu", "us", "ap"]
  trusted_keys = ["federation.pub"]  # Files, relative to the plan; one key each.
  apply_mode   = "apply"              # Or "plan-only": the policy mode of the Binding.
  adopt        = false                # true writes adopt = true into the Binding.
}

rigger {
  sync_registries = ["global"]

  stack {
    rigger {
      name      = "operators"
      namespace = "norca-system"
      region    = "eu"
    }

    module "norca-gitops" {
      source  = "norca/norca-gitops"
      version = "~> 0.2"
    }
  }
}
```

- The plan owns five keys of the Binding: `federation.trusted_keys` (the keys of the files), `policy.mode` (`apply_mode`, default `apply`), `policy.prune` (always `true`), `tokens.default` (`gitops/federation/token`, the secret `apply` stores the token in) and `federation.adopt` when the plan sets `adopt = true`.
- **`policy.prune = true` removes the release of a module the package no longer has.** The removal deletes the rest of the release, but what would stop work stays held as in every federation run (a node pool, a namespace, a resource whose deletion stops running work) until `--prune-guarded` (below).
- **Everything else on the object is kept:** `sync_request`, `prune_guarded_request`, the other keys of the spec and the labels. `apply` never writes a request, so it never starts a run of its own.
- **`adopt = false` in the plan (the default) leaves the Binding's `adopt` as it is**, so an `adopt = true` set on the object, as the review of the first package may ask for, stays until you remove it from the object. `adopt = true` in the plan writes `true` on every `apply`.
- The write is a check-and-set on the object as read: when another writer changed the object since, `apply` reads it again and writes again, up to five times. An `apply` whose keys already are on the object writes nothing.
- The release of `norca/norca-gitops` serves every namespace by default (its variable `namespace` is `*`). Its ACL policy grants the Bindings, their secrets and the federation only in the namespaces it serves, so a release of yours that sets `namespace` must keep `norca-system` (or `*`).
- A cluster where the kind is not registered (no release of `norca/norca-gitops`) fails the step with an error that says so; `validate` warns when the plan's `rigger` stack has no module of it. A Binding `federation` with a `repository`, `published` or `workbook` source is not written: remove that source, or the object, first.

What a run of the binding does:

- **The poll reads the pointer** of the region of the servers, and a pointer of another package starts a run. `norca-gitops` also polls the Binding at once when the servers publish `FederationPointerChanged` or `FederationOriginPromoted` (the event topic `Federation`), so a new package does not wait for the poll interval. Watching the events needs the federation read of the operator's ACL policy, which the module grants when its release serves `*` or `norca-system`; the regular poll stays as the floor and finds what an event missed. The revision of the binding is `e<epoch>.v<version>-<the first 12 hex digits of the digest>`, for example `e1.v4-3f9a0c21b7d4`.
- **The run fetches the package the pointer names and verifies it** before it sends anything: a signature by one of the `trusted_keys` must sign the digest of the pointer for the pair `<epoch>.<version>` the package was published as and for the lineage of the config of the federation the servers of the region report, and the stack of the package must have that digest. A package that fails either check is not applied, and the run fails with the reason. The lineage is the id the servers gave the config when they made it (`Lineage:` of `norca-federation status`): what the servers report is not signed, the statement of the package is, so a package signed in another config, or by a statement without a lineage, is refused (`no signature by a trusted key signs the digest ... for the version 1.2 of the lineage ...`).
- **A pointer can reach a region before its package**, most of all after a move of the origin, when every region makes its mirrors again. While the servers of the region answer that they have no such package (404), or cannot be reached or use their streams (a timeout, 5xx), the run is `Failed` with that error in `lastError` and is retried with the backoff of a failed run (1 minute, doubling, at most 30). These waits are counted in `waits`, not in `consecutiveFailures`: they never make the Binding `Degraded`, whatever `max_failures` says, and the package applies at the first retry after it arrived. A package that never arrives is therefore not an error of its own: the count and the time of the first wait (`waitSince`) are in the message of `Ready`, the `Waiting:` row of `gitops status` and the `Waiting:` line of `norca-federation status`, for example `Waiting: 6 runs waited for the package since 2026-12-13T10:00:00Z`; look at the mirror of the region when it grows. A run waits in the same way, and is counted in `waits` too, while the servers report a pointer and no lineage of their config (the lineage key holds another value, which the origin writes again by itself): `lastError` says that the lineage is not there yet, and the package is not fetched before it is. A read the servers refuse (403, 400) or answer without a package is a failure as any other: it counts and waits for a new pointer.
- **A promotion of a new origin raises the epoch of the pointer** over the same package (pointer `3.5` over the package published as `1.5`): the revision and the order take the pair of the pointer, the signature is still checked for the pair the package was published as. When the region already applied that package (the same object, `<epoch>.<version>-<digest>` as it was published, kept in the status as `lastAppliedObject`), the run records the new revision and reads, verifies and applies nothing: the package was verified when it was applied, and the region may not hold it yet. A status without `lastAppliedObject` compares the whole digest (`lastAppliedDigest`) and the version, and one without either applies the package again.
- **A package of another lineage than the applied one is never applied by itself.** When the config of the federation is made again (its streams were deleted and the origin made them fresh), it gets a new lineage and its versions start again at `1.1`: the pairs of the two configs do not order their packages, and a `1.6` of the new config is not the successor of the `1.5` the region applied. The status keeps the lineage of the applied package in `lastAppliedLineage`. A package the servers report under another lineage is verified for that lineage and then only planned: `older` (the `Ready` condition, the `Older:` rows) names both lineages, for example `the package of the pointer 1.1 (e1.v1-3f9a0c21b7d4) is of the lineage 0b7e4c52-..., the config of the federation the servers of region eu hold, and the applied package (e1.v5-8be41f07c2a9) is of the lineage 6f1c0c1e-...: the config was made again, and its pairs do not order the two`. Check that the config was made again on purpose and that its package is the one the region should run, then apply it with `norca-deployer gitops sync --object norca-system/federation`, asked after the status showed it: the sync applies the package and its lineage becomes the applied one. A status written before `lastAppliedLineage` was kept names no lineage of the applied package, so a run can't tell whether the config was made again since: every package but the applied one itself is then verified and only planned (`older` says that the status has no lineage of the applied package), and the same sync applies it and records its lineage. A run that only plans never records a lineage.
- **A pointer whose pair is not above the applied one is refused**, and so is another package of the applied pair. The applied package itself may run again.
- **A package published below the applied one is never applied by itself, whatever its pointer says.** The pair of the pointer is not signed; the signed pair is the one the package was published as, the pair of its object. When a pointer of a higher pair names a package that was published as a pair that is not above the pair the applied package was published as (the region applied `1.9`, and the pointer `2.3` names the object `1.3-<digest>`: the mirror of a new origin was behind when it was promoted), applying it would set the region back, and with `policy.prune` remove what the later packages made. The run only plans it: the Binding is `OutOfSync` (or `InSync` when the plan changes nothing), `lastAppliedCommit` stays, and `older` in the status, the `Ready` condition and the `Older:` row of `gitops status` and `norca-federation status` say so with both pairs, for example `the package of the pointer 2.3 (e2.v3-3f9a0c21b7d4) was published as 1.3, which is not above 1.9, the pair the applied package (e1.v9-8be41f07c2a9) was published as`. **Publish the missing versions again at the new origin**, which gives them pairs above every applied one. Only when the region is meant to go back, apply the older package by hand: `norca-deployer gitops sync --object norca-system/federation`, asked after the status showed it. A sync or prune-guarded request made before that does not apply it, also when it is still pending when the status shows the package (`syncRequestOlderCommit` is the older package the status showed when the sync was taken), and neither does `--prune-guarded` alone. A status written before `lastAppliedObject` was kept compares the pair of the applied revision; another package published as that very pair is older too, unless the status has no `lastAppliedDigest` either to tell it from the applied one.
- The servers apply the stack as a federation run of their region, with the values of `regions/<region>.vars.hcl`, or without values when the package has no file of the region.

**The first package is only planned.** While the binding has applied no package, a run plans the package and does not apply it, under the mode `apply` too: the Binding is `OutOfSync`, and its status names what the apply would change. When a release of the package would take over resources of the region that no release owns (resources made before the federation, by hand or by `apply`), the status shows them in `takesOver`, for example `norca-system/base: an apply takes over resources no release owns: namespace/team`, and the `Ready` condition repeats it. Review it, then apply the package:

```sh
norca-deployer gitops sync --object norca-system/federation
```

A run without `adopt` refuses a plan that takes over resources: set `adopt = true` in the `federation` block of the Binding before the sync (or `federation.adopt = true` in the plan, then `apply`), or remove the resources the package would take. After the first apply each new package of the pointer applies by itself. A run that may apply and whose package plans no change, or only the changes it holds, sends no apply and is `InSync`; the region is as that package makes it, so the package becomes the applied one: `lastAppliedCommit`, `lastAppliedDigest` and `lastAppliedObject` name it, `Applied:` of `norca-federation status` shows it, and the next packages are compared with it. A sync of the first package that finds nothing to change counts so too, and the next package applies by itself. A run that only plans (the first package before its sync, the mode `plan-only` without a sync, a package older than the applied one) records nothing. With the policy `mode = "plan-only"` (`federation.apply_mode = "plan-only"` in the plan) every package stops at its plan, and each `norca-deployer gitops sync --object norca-system/federation` applies the package of the pointer. A Binding written with a `sync_request` already applies its first package at once: the request is a person's, as the sync is.

**A region holds the changes that would stop work.** A federation run does not delete a node pool or a namespace, does not delete or change a resource whose deletion stops running work, and does not lower the bounds of a NodeGroup below its size: the release keeps the resource as it is and the run goes on. The status of the binding lists what is held in `held`, one entry per resource, `<kind>/<namespace>/<name>: <reason>` (`<kind>/<name>: <reason>` for a node pool or a namespace). While a release holds resources and its plan has nothing else to do, the binding is `InSync`, with the held resources in its status and in the `Ready` condition. After a run that only planned (the first package, or the mode `plan-only`), `held` lists the holds the apply of the plan would make. When the work has moved, a person makes the changes:

```sh
norca-deployer gitops sync --object norca-system/federation --prune-guarded
```

The command gives the Binding a new `prune_guarded_request`, and the operator runs the binding once with prune-guarded: the servers delete and change what the release held, and `held` empties. The next runs hold again. Only the Binding `norca-system/federation` takes `--prune-guarded`. A sync or prune-guarded request stays pending in the status (`syncRequestPending`, `pruneGuardedRequestPending`) until a run ended it: a run that failed and is retried (the package has not reached the region yet, the servers could not be reached), a new leader and a restarted operator carry it, so the retry still applies the first package and still makes the held changes. It is served (`syncRequestServed`, `pruneGuardedRequestServed`) when a run succeeded, and also when a run failed and is not retried: ask again once the cause is gone. A paused Binding takes a request without running, and a pause ends the pending ones: ask again after the pause (see the [operator's commands](gitops-operator.md)). **A sync is for the pointer the status showed when you asked** (`lastSeenCommit` then; with no pointer seen yet, the first pointer a poll or a run reads after it): when the pointer names another package before the sync was served, the run of that package goes on as the policy says and the sync ends. **`--prune-guarded` is for the package whose plan the status shows**: `plannedObject` (the `Planned:` row) names the package `held` is of, and the request is taken for that object. A run prunes only when the package of its pointer is exactly that object; a promotion, the same object under a higher epoch, is the same package. While the status shows no plan of the package of the pointer (a new Binding, or a pointer whose package no run has planned yet) the request ends as it is taken, without a run and without a prune, and when the pointer names another package before the run, the run prunes nothing and the request ends. In both cases `requestEnded` (the message of `Ready`, the `Request:` row of `gitops status` and of `norca-federation status`) says to ask again after the plan. A request you remove from the spec while it is pending is dropped and not served.

> [!IMPORTANT]
> **Reading the secrets of the namespace `norca-system` is full management of the region.** The secret `norca-system/gitops/federation/token` holds a management token, so whoever can read it can do anything in that region. Grant secret read on `norca-system` to no one who should not have management.

> [!NOTE]
> `join` addresses and the CA are as in the [replica regions](#replica-regions): the regions share one CA, so keep it in a directory all plans reach.

> [!NOTE]
> **In this mode a region decides the delete of a namespace or a node pool from its own jobs and nodes.** It asks no other region, as each region accepts only its own tokens: a namespace or a node pool still in use in another region is that region's to keep.

### The `norca-federation` program

`norca-federation` publishes the configuration package to the origin and shows the state of the federation. It reads the Norca API from the environment as the `norca` command does (`NORCA_ADDR`, `NORCA_TOKEN`, `NORCA_REGION` and the TLS variables). **Every command needs the token of the region it asks**, because no token is valid in another region:

- `publish` sends the package to the origin: use a token of the origin, such as its management token. It signs the package for the next version and for the lineage of the config the origin reports (`Lineage:` of `status`); the servers refuse a signature made for another lineage or for none. `-lineage <id>` signs nothing unless the origin reports that lineage: use it when the key must not sign for a config that was made again without your knowing.
- `status -region <r>` and `history` ask one region: use that region's token in `NORCA_TOKEN`, for example `NORCA_TOKEN=$(cat .norca-deployer/management-token-us-east)` (the file is encrypted when a master key exists).
- `origin check -to <r>` asks every region it has a token for: give one `-region-token <region>=<file>` per region, each with that region's token. Each file is read as plain text: when the deployer has a master key its token files are encrypted, and each region's token has to be put into a file of its own first. A region whose answer is an error (it is down, or it refused the token) is printed as `error:` with the error. The check takes the regions of the federation from the regions it asks (each one's list counts), and prints a region that got no token as `<region>: not asked`. It warns, with the exit code 1, when `-to` does not hold the highest pointer of the answers, holds none or answered with an error, and also for **every region of the federation that was not asked or answered with an error**, which it names: the pointer of such a region may be the highest, so the check cannot say that the move loses nothing. Give every region a token, and run it again when a region was down.

**The stack of the package is the stack `federation` of the namespace `norca-system`**, and it names no region: each region applies the package with a federation run of its own region, and that run applies only this stack. The `rigger` block of its `stack.hcl` is:

```hcl
rigger {
  name      = "federation"
  namespace = "norca-system"
}
```

`publish` refuses another name or namespace before it sends anything, for example `the stack of the package is "federation-config" in the namespace "default": a federation stack is "federation" in the namespace "norca-system", as each region's federation run refuses another`. The origin refuses such a package too, and one whose stack names a region. A `rigger` block without a `namespace` is of `default`, so write the namespace out.

`status` also shows the configuration binding of the region, the Binding `norca-system/federation`: its phase, the revision it applied last, its last error, a `Waiting:` line while its runs wait for a package the region does not hold yet, an `Older:` line when it only planned the package of the pointer because that one was published below the applied one or in a config of another lineage, a `Request:` line when a sync or prune-guarded request ended without what it asked for, a `Planned:` line with the object of the package the held resources are of, and one `Held:` line per resource it holds. A region without the Binding prints `Binding: not written yet`. A Binding that cannot be read does not fail the command: its one line says why, for example `Binding: this token may not read gitops.norca.io/Binding objects in norca-system (the Binding norca-system/federation)`, and the state of the federation is printed as always:

```
Region:  us (mirror)
Origin:  eu
Regions: ap, eu, us
Lineage: 6f1c0c1e-5a0b-4d0e-9d3a-0a1b2c3d4e5f
Pointer: 1.3
  digest sha256:3f9a0c21b7d4...
  object 1.3-sha256:3f9a0c21b7d4...
Next:    1.4
Binding: OutOfSync
Applied: e1.v2-8be41f07c2a9
Error:   ...
Held:    namespace/team: namespace
```
