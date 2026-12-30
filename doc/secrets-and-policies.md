# Bootstrap Secrets and ACL Policies

After the cluster is up, `apply` can create the ACL policies, the namespaces, the secrets and the Variables that the jobs of the cluster need. It does this before it applies the Rigger stack, the GitOps bindings and the workbook, because their releases read them.

The post-cluster stage has this order:

1. ACL bootstrap
2. Decommission
3. Autopilot configuration
4. The link CA of region links
5. ACL policies
6. Node pools
7. Namespaces
8. Secrets
9. Node scaling Variables
10. The Rigger stack
11. GitOps bindings
12. The workbook

## Namespaces

```yaml
namespaces:
  - name: apps
    description: Applications of the teams
    meta:
      owner: platform
```

`apply` always creates the namespace `norca-system` (description `Norca operators`). The operator modules of the global registry (`loadbalancer-operator`, `nodescaler-operator`, `norca-acme`, `norca-dns`, `norca-provider`) run their jobs there by default. They also keep their token Variables and their secrets there. The modules expect the namespace to exist and do not create it, so `apply` makes sure that it is there before the secrets and the Rigger stack.

Give rights in `norca-system` only to the people who operate the cluster, because the jobs run with ACL policies that are bound to them, and the Variables hold provider tokens and the key of the node CA.

The `namespaces` section adds more namespaces:

| Key | Default | Description |
| --- | --- | --- |
| `namespaces[].name` | | Letters, digits and `-`, up to 128 characters. Use each name only once |
| `namespaces[].description` | | Up to 256 characters |
| `namespaces[].meta` | | Pairs of a key and a value |

What `apply` does with a namespace depends on its state:

- If the namespace is missing, `apply` creates it.
- If the namespace exists and its description and meta are those of the plan, `apply` leaves it as it is. Otherwise `apply` sets them to those of the plan and keeps the other fields of the namespace (quota, task driver capabilities, node pool settings). You manage these other fields with `norca namespace apply`.
- If `norca-system` is not in the plan, `apply` only creates it and never changes it, so a description or meta that somebody set in the cluster stays. To manage its description and meta from the plan, list it under `namespaces`.
- If you remove a namespace from the plan, nothing happens. The deployer never deletes a namespace.
- If somebody else creates or changes the namespace between the read and the write of `apply`, `apply` does not overwrite it, because the write is a check-and-set against the namespace that `apply` read. `apply` reads the namespace again and decides again, and it keeps what the other writer set. After three conflicting attempts in a row, the step fails.

The deployer keeps a digest of each entry in `.norca-deployer/namespaces/`. It looks a namespace up only if the entry in the plan changed since the last `apply`. With ACLs, the calls use the management token. Without a token, `apply` skips the namespaces with a warning. `apply` writes the namespaces in the region of the plan, because each region has its own.

## Secrets and Variables

```yaml
secrets:
  store: builtin                 # builtin (default) | external
  bootstrap:
    - path: nats/users/app       # a secret of the built-in secret store
      items:
        password: "!generate:nats-app"
    - type: variable             # a Variable
      path: nomad/jobs/nats
      namespace: default
      items:
        tls_ca: "@certs/nats-ca.pem"
        tls_cert: "@certs/nats.pem"
        tls_key: "@certs/nats-key.pem"
      overwrite: true
```

| Key | Default | Description |
| --- | --- | --- |
| `store` | `builtin` | With `builtin`, the secrets go into the built-in secret store of Norca. With `external`, the jobs read their secrets from an external store (for example Vault), which you must set up before. `apply` then skips the entries of type `secret`, but it still writes the Variables |
| `bootstrap[].type` | `secret` | `secret` for a secret in the built-in secret store (`/v1/secret/<path>`), or `variable` for a Variable (`/v1/var/<path>`) |
| `bootstrap[].path` | | The path of the secret or of the Variable. It has segments of letters, digits, `_`, `~` and `-`, which are joined by `/`. It cannot have a `.`. As Norca requires, the path of a secret has at most 256 characters and the path of a Variable at most 128 |
| `bootstrap[].namespace` | `default` | The namespace. The tokens and secrets that the operator modules read belong to `norca-system` |
| `bootstrap[].items` | | The names and the values of the items (see below) |
| `bootstrap[].overwrite` | `false` | See below |

By default, `apply` creates an entry only once. It writes the entry with check-and-set index 0. So it creates the secret or the Variable if it does not exist, and it never touches an existing one. The next `apply` does not reset a password that somebody rotated in the cluster.

With `overwrite: true`, `apply` writes a new version of the secret or the Variable whenever the items in the plan changed since the last `apply`. The deployer keeps a digest of the written items in `.norca-deployer/secrets/`. Use this for values that the plan owns, such as certificates. For example, an entry with `@certs/norca-ca.pem` then follows a [rotation of the cluster CA](ca-rotation.md).

Secrets and Variables are regional, so the plan of each region writes its own. With ACLs, the writes use the management token. Without a token, `apply` skips the entries with a warning.

### Item values

| Form | Value |
| --- | --- |
| `plain text` | As written. Avoid this form for real secrets, because the plan is a file |
| `!enc:v1:aes-gcm:...` | Encrypted with the master key (`norca-deployer secret encrypt`). In YAML, put every `!` form in quotes (`"!enc:..."`), because the deployer refuses a form without quotes |
| `@path` | The content of a file on the machine of the operator. The path is relative to the plan |
| `@@text` | The literal text with one `@` less, so `@@dm1n` is the value `@dm1n`. Otherwise a value that starts with `@` is a file |
| `!generate:<name>` | 32 random bytes, base64url (43 characters) |
| `!generate:<name>:<bytes>` | The same with 16 to 512 random bytes |
| `!nkey-seed:<name>` | The seed of a NATS user NKey pair (`SU...`) |
| `!nkey-public:<name>` | The public key of that pair (`U...`) |

The deployer creates a generated value on its first use and keeps it in `.norca-deployer/generated/<name>` or `.norca-deployer/nkeys/<name>`, encrypted if a master key exists. Every `apply` and every entry with the same `<name>` get the same value. So you can use one value in several places, for example for a server token and for the client that presents it. You can also read the value from the state directory to give it to a client.

You can use the generated and NKey forms also in the `values` of a GitOps binding of the plan. The deployer refuses them in the secrets of the binding (`auth_secret`, `webhook.secret_key`, ...). In a plan, `@path` works only in `bootstrap[].items`.

Only `apply` makes generated values and NKeys. `gitops run` and `gitops daemon` read the values that `apply` made from the state directory of the plan, and decrypt them with the master key if they are encrypted. They never make a value, so a value that `apply` did not make yet is an error that says to run `apply` first.

The watch block of a workbook (`norca-workbook.hcl`) has no plan and no state directory, so it refuses these forms. Give such a value with `!enc:` or `!file:` there.

## ACL policies

```yaml
security:
  acl:
    enabled: true
    auto_bootstrap: true
    policies:
      - name: events-reader
        description: Reads the event stream from the system bus
        rules_file: policies/events-reader.hcl  # or rules: | with the policy itself
        job:                                    # optional: bind to a job
          namespace: default
          job_id: audit
          # group: archive
          # task: archive
```

An ACL policy with `job` is bound to the workload identity of that job (as with `norca acl policy apply -job`), so the job needs no static token. The operator modules bind their ACL policies to their jobs themselves. An ACL policy for another job in `norca-system` names `namespace: norca-system`.

The deployer writes an ACL policy again only if its name, description, rules or binding changed. It writes the ACL policies in the region of the plan, because each region has its own.

## Example: NATS for the applications

The cluster example ([cluster.yaml](../examples/nodes/cluster.yaml)) installs the `nats` module of the global registry with user/password authentication, in the stack of its `rigger` section:

1. The secrets `nats/users/app` and `nats/users/ops` get generated passwords.
2. The values of the module name the users, and the module reads their passwords from the secrets.

The passwords of `app` and `ops` are in `.norca-deployer/generated/nats-app` and `nats-ops` for the clients that connect.

The event stream of the region is not on this NATS but on the system bus of the servers. The ACL policy `events-reader` ([policies/events-reader.hcl](../examples/nodes/policies/events-reader.hcl)) lets a token read it.
