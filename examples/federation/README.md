# Federation example

Three regions in the regional mode: `eu` is the origin, which publishes the configuration package, and `us` and `ap` mirror it. Every region is its own cluster with its own Raft quorum, its own ACLs and its own token.

- `eu.hcl`, `us.hcl`, `ap.hcl`: the plan of each region. They differ in the region, the name and datacenter, the addresses, the `labels` and the `join` list. Keep them in one directory: `validate` and `apply` compare each plan with the others there. Each trusts the signing key `federation.pub` (`federation.trusted_keys`) and installs the operator `norca-gitops` with a `rigger` stack in `norca-system`, so that `apply` writes the region's configuration binding.
- `package/`: the configuration package, a Rigger stack with one local module that makes the namespace `team` and an ACL policy. Its `stack.hcl` names the stack `federation` of the namespace `norca-system` (`name = "federation"` and `namespace = "norca-system"` in its `rigger` block), the only stack a region's federation run applies. `regions/us.vars.hcl` holds the values of region `us`; a region without a file takes the defaults when it applies the package.

The addresses are from the documentation ranges (192.0.2.0/24, 198.51.100.0/24, 203.0.113.0/24); replace them with yours. The keys are described in [the regional mode of the multi-region guide](../../doc/multi-region.md#regional-mode).

## Before the first setup

The regions must trust each other, so they share one CA. The example ships none: you supply it.

1. Create the CA certificate and its key, for example `certs/ca.pem` and `certs/ca.key`, in this directory (`certs/` is ignored by git).
2. Use the same `security.pki.spiffe.trust_domain` in every plan. It is written out, not derived from the name of the plan.
3. Create the signing key of the packages in this directory: `RIGGER_KEY_PASSWORD=<password> rigger key generate --out federation` writes the encrypted private key `federation.key` (the format of cosign) and the public key `federation.pub`, which the plans trust. The password goes in `NORCA_FEDERATION_KEY_PASSWORD` when you publish. Keep `federation.key` away from the repository (`*.key` is ignored by git); `federation.pub` is public.
4. Put the `norca-gitops` binary on the nodes (`/usr/local/bin/norca-gitops`, see [the operator's install](../../doc/gitops-operator.md#install)): the release of `norca/norca-gitops` runs it.

> [!IMPORTANT]
> `validate` refuses a plan whose CA certificate differs in content from the CA of another plan in the directory. Never commit `ca.key`.

## First setup, in order

1. Validate each plan:

   ```
   norca-deployer validate -c examples/federation/eu.hcl
   norca-deployer validate -c examples/federation/us.hcl
   norca-deployer validate -c examples/federation/ap.hcl
   ```

2. Apply the origin first, then the mirrors, one region after the other:

   ```
   norca-deployer apply -c examples/federation/eu.hcl
   norca-deployer apply -c examples/federation/us.hcl
   norca-deployer apply -c examples/federation/ap.hcl
   ```

   Each `apply` bootstraps the ACLs of its own region, writes its policies, node pools and namespaces, and opens the Serf WAN, RPC and bus leaf ports to `federation.cidrs`. The `us` and `ap` plans join the server of `eu`. **Each region's management token is in a file of its own:** `.norca-deployer/management-token-eu`, `-us` and `-ap` (encrypted when a master key exists). Then it installs `norca-gitops` (the release `norca-gitops` of the stack `operators` in `norca-system`) and writes the region's configuration binding, the Binding `norca-system/federation`, which trusts `federation.pub`.

3. Publish the package to the origin, with the management token of `eu` (`NORCA_ADDR`, `NORCA_TOKEN` and `NORCA_REGION=eu` in the environment):

   ```
   norca-federation publish examples/federation/package -key examples/federation/federation.key -message "first package"
   ```

   The command checks the package for every region (once without values and once with each `regions/<region>.vars.hcl`), signs it for the next version and for the lineage of the config `eu` reports (`Lineage:` of `norca-federation status`), and sends it to `eu`; the other regions mirror it.

4. **The first package is only planned.** The configuration binding of each region reads the pointer, verifies the package and plans it without applying it: the Binding is `OutOfSync`, and its status names what the apply would change and what it would take over. Review it, then apply it in each region, with that region's token (`NORCA_ADDR` and `NORCA_TOKEN` of the region):

   ```
   norca-deployer gitops sync --object norca-system/federation
   ```

   The namespace `team` and the policy of the package then appear in the region. The next packages apply by themselves (with `apply_mode = "plan-only"` each one waits for a sync).

5. Look at the state of the federation:

   ```
   norca-federation status
   norca-federation history
   ```

   `status` shows the region and its role (origin or mirror), the origin, the regions, the pointer, the version the next publish takes and the configuration binding: its phase, the revision it applied last, its last error and the resources it holds. Each command asks one region with the token in `NORCA_TOKEN`, and a token is valid in its own region only: to see region `us`, run `norca-federation status -region us` with the management token of `us`. `norca-federation origin check -to <r>` takes one `-region-token <region>=<file>` per region, each with that region's token.

> [!NOTE]
> The configuration binding of each region, the Binding `federation` of `norca-gitops` in `norca-system`, is what applies the package, with a management token. `apply` makes that token once and stores it in the secret `norca-system/gitops/federation/token`, in its item `token`. Each region has its own token, because each region bootstraps its own ACLs; no token leaves its region. `apply` sets only the trusted keys, the policy mode, `policy.prune = true` and the token of the Binding; a `sync_request`, a `prune_guarded_request` or an `adopt = true` set on the object stays.

> [!NOTE]
> A package renders configuration only: no job, no secret, no generated value. A region file changes values; it cannot make something exist in one region and not in the others.
