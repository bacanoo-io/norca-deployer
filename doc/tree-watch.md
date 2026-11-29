# Platform tree: the watcher (experimental)

`norca-deployer tree watch` keeps a platform on a tree in Git. It is the GitOps daemon of
[GitOps](gitops.md) with one [tree binding](tree.md#a-tree-binding-of-the-gitops-daemon), configured in the
`watch` block of the startup configuration of the tree commands: each new commit is fetched into memory,
verified, built into its stacks, planned whole and applied in order as the policy of the binding allows; the
drift of the tree's releases is checked and healed for the kinds the policy names. It runs in the foreground,
as a service of the operating system (`tree service install`) or as a Norca job.

`gitops daemon --tree-config FILE` runs tree bindings next to stack bindings; `tree watch` is the form for one
tree with its own API, its own protection against changing itself, and the service installers.

## The watch block

```hcl
region "global" {
  address   = "https://10.0.0.11:4646"
  token_env = "NORCA_TOKEN"
}

watch {
  listen        = ":9096"                # the API (also --listen)
  api_token_env = "NORCA_TREE_API_TOKEN" # the token of the API; without one it answers on loopback only
  debounce      = "10s"                  # pushes within this window make one run (default 5s)

  self {                                 # the watcher's own job (below)
    namespace = "platform"
    job       = "norca-platform"
  }

  binding "platform" {
    forgejo {
      url     = "https://git.example.com/acme/platform.git"
      branch  = "main"
      subpath = "cluster-config"         # the root of the tree
    }

    verify {
      public_keys = ["!file:keys/ops.asc"]
    }

    webhook {
      secret_key      = "!file:webhook-secret"
      filter_branches = ["main"]
    }

    policy {
      mode          = "plan-only"
      poll_interval = "60s"
      auto_apply    = ["job", "data", "external-service", "custom-object"]
      heal          = ["admission-policy"]
    }
  }

  notification "ops" {
    url    = "!file:chat-webhook"
    format = "slack"
    events = ["failed", "degraded", "drifted"]
  }
}
```

- **One `binding` block**, with the keys of a binding of `rigger.gitops` ([GitOps](gitops.md)); its `tree {}`
  block may be left out. It has no `namespace` and no `source`: a tree is watched in a repository. Its region is
  the binding's `region`, else `--region`, else the only `region` block; the endpoint and the tokens are those of
  the region block, with its `scoped_token` blocks per stack ([tokens](tree.md#the-startup-configuration)).
- `!file:` paths and `tls_cert`/`tls_key` are relative to the startup configuration; `!enc:` values are
  decrypted with the master key (`--secret-key-file`).
- `values` and `limits` of the same file hold for the runs, as for `tree apply`.
- `notification` blocks are those of the GitOps daemon.

## Running it

```sh
NORCA_DEPLOYER_EXPERIMENTAL=tree norca-deployer tree watch --config norca-tree.hcl --mode plan-only
```

`--mode plan-only` wins over the policy: the first run of a new watcher should only plan, with a token that can
only read (release `read` and read on what the plans compare). `--no-poll` runs on webhooks only. The watcher
stops on `SIGINT`/`SIGTERM` (Ctrl+C), letting a running operation of the servers go on unless the policy says
`cancel_on_shutdown`.

What it does, all from the GitOps daemon: polls the head of the branch and takes pushes; runs one run at a time
and merges the pushes of a run into the next; retries transient failures from 1 to 30 minutes and does not retry a
rejected or invalid commit; after `max_failures` failed runs is `Degraded` until a new commit, `tree resume` or
`tree sync`; checks drift every `drift_interval`; keeps its status in the cluster (the Variable
`gitops/<binding>/status` of the namespace `default`), so a restarted watcher does not apply an unchanged commit
again.

## The watcher's own job

A watcher that runs as a Norca job may find its own job in the tree. It **never applies, heals or prunes its own
job**: a stack whose plan changes it (an update, a delete, an install of a release that holds it, or a release of
its namespace that is removed) is **held** for a `tree apply` by a person, and the stacks after it are held too.
A drift of the job is reported, never healed. Otherwise a bad commit could stop the only thing able to repair it.

The job is the `self` block, else the job of the task environment (`NORCA_JOB_ID`, `NORCA_NAMESPACE`) when the
watcher runs as a Norca job.

## The API

| Endpoint | What it does |
| --- | --- |
| `POST /v1/tree/webhook` | a push (the HMAC providers of the GitOps daemon); `/v1/gitops/webhook` works too |
| `GET /healthz` | liveness, for a service check or a systemd watchdog; no token |
| `GET /v1/tree/status` | `idle`, `running`, `paused` or `degraded`, the binding status: commits, the outcome of each stack, held stacks and why, drift |
| `GET /v1/tree/runs?tail=N` | the outcomes of the last runs |
| `GET /v1/tree/logs?tail=N` | the log of the last runs |
| `GET /v1/tree/drift` | the drifted releases of the last drift check |
| `POST /v1/tree/sync` | a run now, as a push would (also of a `Degraded` watcher, not of a paused one) |
| `POST /v1/tree/pause?reason=…`, `POST /v1/tree/resume` | stop and start the applies; the watcher keeps watching and reporting |
| `GET /metrics` | the Prometheus metrics of the GitOps daemon |

All but the webhook and `/healthz` need the token of `api_token_env` (`Authorization: Bearer …`); without a
token they answer on the loopback interface only.

The commands that talk to it:

| Command | What it does |
| --- | --- |
| `tree status --addr :9096` | the state of the running watcher (`--format json`: the answer of `/v1/tree/status`) |
| `tree sync [--addr :9096]` | a run now |
| `tree pause [--addr A] [--reason R]`, `tree resume [--addr A]` | through the running watcher; without `--addr`, in the binding status in the cluster (`--config` names the startup configuration), for a watcher that is down |

## As a service of the operating system

The simplest form, and the right one for the **break-glass watcher**: outside the cluster it manages, it still
runs when Norca is down.

```sh
norca-deployer tree service install --name norca-platform --config /etc/norca-deployer/norca-tree.hcl \
  --user norca-deployer --env-file /etc/norca-deployer/tree.env
norca-deployer tree watch --config /etc/norca-deployer/norca-tree.hcl --mode plan-only   # see what it would do
systemctl start norca-platform
norca-deployer tree service status --name norca-platform
norca-deployer tree service uninstall --name norca-platform
```

- **Linux (systemd):** writes `/etc/systemd/system/<name>.service` and enables it, without starting it. The unit
  runs `tree watch --config …` as `--user` (an existing system user; root without it), with
  `NORCA_DEPLOYER_EXPERIMENTAL=tree`, the environment file of `--env-file` (`0600`: the master key and the tokens
  the configuration names by environment variable), a cache directory for `placement.json`, a restart on failure,
  and the usual hardening (`NoNewPrivileges`, `ProtectSystem=strict`, writes only to the cache directory).
  `--print` prints the unit and changes nothing, on any system.
- **Windows:** registers a native service (automatic, delayed start; not started), restarted after a failure,
  with `NORCA_DEPLOYER_EXPERIMENTAL=tree` in its environment; `--user` is an account (LocalSystem without it).
  There is no environment file: the startup configuration names its tokens with `token_file`, and
  `--service-secret-key-file` the master key for its `!enc:` values. Run it from an administrator shell.
- `--mode plan-only` passes the mode to the service; `--binary` names another binary than the running one.

## As a Norca job

The watcher as a service job of the cluster it manages: scheduled, restarted and updated by Norca, visible in its
service catalog with the health check. [`examples/tree/watch`](../examples/tree/watch) has the job, the startup
configuration and the ACL policy:

- **Workload identity**: `identity { env = true }` gives the task its token (`NORCA_TOKEN`); the ACL policy is bound
  to the job with `job_acl`, so no long-lived management token exists. Give it what the kinds of `auto_apply`
  need in the namespaces it writes: object `write` on `rigger.norca.io/*` and the rights of the resources
  ([tokens](tree.md#tokens-on-the-servers)); a `plan-only` watcher needs only read.
- **Secrets** (the startup configuration, the Git token, the webhook secret, the token of the API) come from a
  Variable of the job through templates, never from the job file.
- **One instance.** Two would both apply; high availability with a leader is a later operator form.
- **Failure domain.** A watcher in Norca cannot repair Norca. Keep an OS-service watcher outside the cluster as
  the break-glass path. Both may run at once only if one of them is `plan-only`.

## Not yet

the change window and the `freeze` file of the design, the graph endpoint, the federation-forwarding probe,
`SIGHUP` reload of the configuration, high availability (the operator form), and the chaos tests in the lab.
