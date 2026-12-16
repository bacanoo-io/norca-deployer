# Workbook example

A small workbook for `norca-deployer workbook` ([doc/workbook.md](../../doc/workbook.md)):

- `cluster-config/shared/`: the namespaces `apps` and `web`, an ACL policy, an ACL role, an OIDC auth method and
  a binding rule, a quota, a node pool, an admin network policy, an admission policy, an object kind and the
  scheduler and autopilot configuration of the region (in part: the fields the files set), applied as the stack
  `workbook-shared`,
- `cluster-config/kv/`: keys of the built-in Consul KV (a `sync` prefix with a JSON file, a `create-only` prefix
  with an inline entry), applied with `workbook-shared`,
- `cluster-config/namespaces/apps/`: a job, a Variable, a secret, an object of the kind, an external service, a
  network policy and an intention, applied as the stack `workbook-ns-apps`,
- `cluster-config/stacks/web-settings/`: a Rigger stack written by hand, which uses the module
  `cluster-config/modules/settings/` of the workbook's `modules/` and takes `replicas` from the startup configuration,
- `norca-workbook.hcl`: the startup configuration, outside the workbook,
- `watch/`: the watcher of the workbook as a Norca job ([doc/workbook-watch.md](../../doc/workbook-watch.md)): its startup
  configuration with the `watch` block, the job, and the ACL policy bound to its workload identity.

Against a development agent with ACLs (the workbook has ACL kinds, which need ACLs and a management token):

```sh
norca agent -dev -acl-enabled &
export NORCA_TOKEN=$(norca acl bootstrap -json | jq -r .SecretID)
export APP_DB_PASSWORD=example APP_OIDC_CLIENT_SECRET=example-client-secret
cd examples/workbook
norca-deployer workbook validate -d cluster-config
norca-deployer workbook plan -d cluster-config --detailed-exitcode   # 2: changes pending
norca-deployer workbook apply -d cluster-config
norca-deployer workbook plan -d cluster-config --detailed-exitcode   # 0: in sync
norca-deployer workbook status -d cluster-config
```

The job uses the Docker driver, an image of a private registry and bridge networking: replace the image, and
give the agent the CNI plugins of bridge mode, or expect the release `workbook-apps` to wait for a deployment that
never becomes healthy. The job needs bridge mode because the network policies of `apps` select it: a policy is
enforced only on allocations with a network namespace of their own, and with the default enforcement `required`
the scheduler places no selected task group in host mode. For the same reason the admin policy `no-metadata`
selects `apps` only; with `namespaces = ["*"]` no host-mode job of the cluster could be placed. Without ACLs the
servers refuse the ACL kinds (`ACL support disabled`) and `workbook-shared` is rolled back.
