# Platform workbook: the watcher

`norca-deployer workbook watch` keeps a platform on a workbook in Git. It is the GitOps daemon of
[GitOps](gitops.md) with one [workbook binding](workbook.md#a-workbook-binding-of-the-gitops-daemon), configured in the
`watch` block of the startup configuration of the workbook commands: each new commit is fetched into memory,
verified, built into its stacks, planned whole and applied in order as the policy of the binding allows; the
drift of the workbook's releases is checked and healed for the kinds the policy names. It runs in the foreground;
how it is kept running is the operator's choice ([below](#keeping-it-running)).

`gitops daemon --workbook-config FILE` runs workbook bindings next to stack bindings; `workbook watch` is the form for one
workbook with its own API and its own protection against changing itself.

## The watch block

```hcl
region "global" {
  address   = "https://10.0.0.11:4646"
  token_env = "NORCA_TOKEN"
}

watch {
  listen        = ":9096"                # the API (also --listen)
  api_token_env = "NORCA_WORKBOOK_API_TOKEN" # the token of the API; without one it answers on loopback only
  debounce      = "10s"                  # pushes within this window make one run (default 5s)

  self {                                 # the watcher's own job (below)
    namespace = "platform"
    job       = "norca-platform"
  }

  binding "platform" {
    forgejo {
      url     = "https://git.example.com/acme/platform.git"
      branch  = "main"
      subpath = "cluster-config"         # the root of the workbook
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
      window        = "Mon-Fri 07:00-19:00 Europe/Budapest"
    }
  }

  notification "ops" {
    url    = "!file:chat-webhook"
    format = "slack"
    events = ["failed", "degraded", "drifted"]
  }
}
```

- **One `binding` block**, with the keys of a binding of `rigger.gitops` ([GitOps](gitops.md)); its `workbook {}`
  block may be left out. It has no `namespace` and no `source`: a workbook is watched in a repository. Its region is
  the binding's `region`, else `--region`, else the only `region` block; the endpoint and the tokens are those of
  the region block, with its `scoped_token` blocks per stack ([tokens](workbook.md#the-startup-configuration)). A
  `--region` other than the binding's `region` is refused: every region is its own cluster.
- `!file:` paths and `tls_cert`/`tls_key` are relative to the startup configuration; `!enc:` values are
  decrypted with the master key (`--secret-key-file`). The generated forms (`!generate:`, `!nkey-seed:`,
  `!nkey-public:`) are refused in the binding's `values` and its secrets: they are kept in the state directory of a plan, which the
  watch block has none of.
- `values` and `limits` of the same file hold for the runs, as for `workbook apply`.
- Without a `verify` block the watcher sends the stacks of a commit, to apply them or to plan what a push or the poll
  brought, only to servers that evaluate stacks in a process of their own: it asks them before the first stack of a
  run ([unsigned stacks](gitops.md#unsigned-stacks)), and the startup configuration warns of the rule. A
  `workbook sync` of a `plan-only` binding is a run by hand and asks nothing.
- `notification` blocks are those of the GitOps daemon.

## Running it

```sh
norca-deployer workbook watch --config norca-workbook.hcl --mode plan-only
```

`--mode plan-only` wins over the policy: the first run of a new watcher should only plan, with a token that can
only read (release `read` and read on what the plans compare). `--no-poll` runs on webhooks only. The sources of
the stacks are fetched with the credentials of the binding and `RIGGER_GIT_*`, `RIGGER_OCI_*` only;
`--use-login-credentials` adds those of `rigger login` and the ssh agent, with the risk that a run a webhook starts
may then read every repository the person who runs the watcher may read. A source that is a `file://` URL, a
local path or `dir://` is refused unless `--allow-local-sources` lets everyone who can push read that machine's
repositories. The watcher
stops on `SIGINT`/`SIGTERM` (Ctrl+C), letting a running operation of the servers go on unless the policy says
`cancel_on_shutdown`.

What it does, all from the GitOps daemon: polls the head of the branch and takes pushes; runs one run at a time
and merges the pushes of a run into the next; retries transient failures from 1 to 30 minutes and does not retry a
rejected or invalid commit; after `max_failures` failed runs is `Degraded` until a new commit, `workbook resume` or
`workbook sync`; checks drift every `drift_interval`; keeps its status in the cluster (the Variable
`gitops/<binding>/status` of the namespace `default`), so a restarted watcher does not apply an unchanged commit
again.

**Stopping the applies.** Three ways, all keep the watcher watching and reporting: `workbook pause` (through the API,
or the status in the cluster); a **change window** (`policy.window`): outside it a run only plans, and a run when it
opens applies, also after a restart; and a **`freeze` file** at the root of the workbook, committed during an incident:
while the head has it, every run only plans, `workbook sync` included, and no drift is healed; its first line is the
reason ([GitOps](gitops.md#status-retries-and-pause) has the details). A person's `workbook apply` stops for none of
them; it warns about a `freeze` file.

**Reloading the configuration.** `SIGHUP` (Linux, macOS) reads the startup configuration again without a restart:
the binding and its policy (mode, window, `auto_apply`, `heal`, prune, `max_failures`, verify keys, webhook
secret), the notifications, the tokens of the region (a rotated token file), and the `values` and `limits` blocks
and `self`. A run under way ends with what it started with. A configuration that can't be read, or whose binding
has another name, changes nothing and is logged (`FAILED`, trigger `reload`); a good one is logged as `RELOAD`,
naming the keys that changed but only a restart applies: `listen`, `api_token_env`, `tls_cert`, `tls_key`,
`debounce`, `log_buffer_size`, `poll_interval`, `drift_interval`, and the `git` and `proxy` blocks.

## The watcher's own job

A watcher that runs as a Norca job may find its own job in the workbook. It **never applies, heals or prunes its own
job**: a stack whose plan changes it (an update, a delete, an install of a release that holds it, or a release of
its namespace that is removed) is **held** for a `workbook apply` by a person, and the stacks after it are held too.
A drift of the job is reported, never healed. Otherwise a bad commit could stop the only thing able to repair it.

The job is the `self` block, else the job of the task environment (`NORCA_JOB_ID`, `NORCA_NAMESPACE`) when the
watcher runs as a Norca job.

## The API

| Endpoint | What it does |
| --- | --- |
| `POST /v1/workbook/webhook` | a push (the HMAC providers of the GitOps daemon); `/v1/gitops/webhook` works too |
| `GET /healthz` | liveness, for a service check or a systemd watchdog; no token |
| `GET /v1/workbook/status` | `idle`, `running`, `paused`, `degraded`, `frozen` (the commit has a `freeze` file), `waiting` (for the change window) or `awaiting-approval` (the deployments of the last apply wait for an operator's [approval](gitops.md#status-retries-and-pause)), the binding status: commits, the outcome of each stack, held stacks and why, the releases that wait for approval, drift |
| `GET /v1/workbook/runs?tail=N` | the outcomes of the last runs |
| `GET /v1/workbook/logs?tail=N` | the log of the last runs |
| `GET /v1/workbook/drift` | the drifted releases of the last drift check |
| `GET /v1/workbook/graph?format=text\|dot\|mermaid\|json` | the order of the stacks and the dependencies of their releases in the workbook of the last run (its commit in the header `X-Norca-Workbook-Commit`), as `workbook graph` shows them |
| `POST /v1/workbook/sync` | a run now, as a push would (also of a `Degraded` watcher, not of a paused one) |
| `POST /v1/workbook/pause?reason=…`, `POST /v1/workbook/resume` | stop and start the applies; the watcher keeps watching and reporting |
| `GET /metrics` | the Prometheus metrics of the GitOps daemon |

All but the webhook and `/healthz` need the token of `api_token_env` (`Authorization: Bearer …`); without a
token they answer on the loopback interface only.

The commands that talk to it:

| Command | What it does |
| --- | --- |
| `workbook status --addr :9096` | the state of the running watcher (`--format json`: the answer of `/v1/workbook/status`) |
| `workbook sync [--addr :9096]` | a run now |
| `workbook pause [--addr A] [--reason R]`, `workbook resume [--addr A]` | through the running watcher; without `--addr`, in the binding status in the cluster (`--config` names the startup configuration), for a watcher that is down |

## Keeping it running

`workbook watch` is a foreground process; keeping it running is the operator's part, with the tool of the place it
runs in: a systemd unit, a Windows service wrapper, a container, or a Norca job (below). What the watcher gives
such a supervisor:

- it stops gracefully on `SIGINT` and `SIGTERM` (a running operation of the servers goes on unless the policy
  says `cancel_on_shutdown`) and exits non-zero when it fails to start;
- `GET /healthz` answers without a token, for a health check or a watchdog;
- it keeps no state on disk: the binding status is in the cluster, so a restarted or moved watcher goes on from it
  without applying an unchanged commit again; `placement.json` (the remembered probes, [placement](workbook.md#placement-and-proxies))
  is a cache in the user's cache directory;
- it needs the master key (`--secret-key-file`) only when the startup configuration holds `!enc:` values.

A watcher outside the cluster it manages is the **break-glass path**: it still runs when Norca is down. A workbook
that is kept from inside the cluster, with a high availability of its own, is a workbook Binding of
[the GitOps operator](gitops-operator.md).

## As a Norca job

The watcher as a service job of the cluster it manages: scheduled, restarted and updated by Norca, visible in its
service catalog with the health check. [`examples/workbook/watch`](../examples/workbook/watch) has the job, the startup
configuration and the ACL policy:

- **Workload identity**: `identity { env = true }` gives the task its token (`NORCA_TOKEN`); the ACL policy is bound
  to the job with `job_acl`, so no long-lived management token exists. Give it what the kinds of `auto_apply`
  need in the namespaces it writes: object `write` on `rigger.norca.io/*` and the rights of the resources
  ([tokens](workbook.md#tokens-on-the-servers)); a `plan-only` watcher needs only read.
- **Secrets** (the startup configuration, the Git token, the webhook secret, the token of the API) come from a
  Variable of the job through templates, never from the job file.
- **One instance.** Two would both apply; high availability with a leader is a later operator form.
- **Failure domain.** A watcher in Norca cannot repair Norca. Keep a watcher outside the cluster as the
  break-glass path. Both may run at once only if one of them is `plan-only`.

## Not yet

high availability (the operator form), and the chaos tests
in the lab.
