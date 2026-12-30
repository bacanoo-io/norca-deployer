# Platform workbook: the watcher

The watcher, `norca-deployer workbook watch`, keeps a platform on a workbook in Git. A workbook is a directory of files that describe the objects of the platform. The watcher is the GitOps daemon of [GitOps](gitops.md) with one [workbook binding](workbook.md#a-workbook-binding-of-the-gitops-daemon). Its configuration is the `watch` block of the startup configuration of the workbook commands.

For each new commit, the watcher does this:

1. It fetches the commit into memory and checks its signature.
2. It builds the stacks of the workbook.
3. It plans all of the stacks.
4. It applies the stacks in order, as the policy of the binding allows.

The watcher also checks the drift of the releases of the workbook, that is, the resources that are missing or modified in the cluster. It heals the drift for the kinds that the policy names. It runs in the foreground, and you choose [how it is kept running](#keeping-it-running).

`gitops daemon --workbook-config FILE` runs workbook bindings next to stack bindings. `workbook watch` is the form for one workbook. It has its own API and its own protection against a change of itself.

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

These rules hold for the block:

- The `watch` block has one `binding` block, with the keys of a binding of `rigger.gitops` ([GitOps](gitops.md)). You can leave out its `workbook {}` block. It has no `namespace` and no `source`, because a workbook is watched in a repository.
- The region of the binding is its `region`, or else `--region`, or else the only `region` block. The endpoint and the tokens are those of the region block, with its `scoped_token` blocks per stack ([tokens](workbook.md#the-startup-configuration)). The watcher refuses a `--region` that is not the `region` of the binding, because every region is its own cluster.
- `!file:` paths, `tls_cert` and `tls_key` are relative to the startup configuration. `!enc:` values are decrypted with the master key (`--secret-key-file`).
- The watcher refuses the generated forms (`!generate:`, `!nkey-seed:`, `!nkey-public:`) in the `values` of the binding and in its secrets. These forms are kept in the state directory of a plan, and the watch block has no such directory.
- The `values` and `limits` of the same file hold for the runs, as they do for `workbook apply`.
- If there is no `verify` block, the watcher sends the stacks of a commit only to servers that evaluate stacks in a process of their own ([unsigned stacks](gitops.md#unsigned-stacks)). This holds for an apply, and for the plan of what a push or the poll brought. The watcher asks the servers before the first stack of a run, and the startup configuration gives a warning about this rule. A `workbook sync` of a `plan-only` binding is a run by hand and asks nothing.
- The `notification` blocks are those of the GitOps daemon.

## Running it

Let the first run of a new watcher only plan, with a token that can change nothing in the workbook. The token needs `read` on the releases and on what the plans compare, `read-secret` for the generated values of the stacks, and `read` and `write` on the Variable `gitops/<binding>/status` of the namespace `default`, where the watcher keeps its status. For this run, give `--mode plan-only`, which wins over the policy:

```sh
norca-deployer workbook watch --config norca-workbook.hcl --mode plan-only
```

With `--no-poll`, the watcher runs on webhooks only.

The watcher fetches the sources of the stacks only with the credentials of the binding, `RIGGER_GIT_*` and `RIGGER_OCI_*`. The flag `--use-login-credentials` adds the credentials of `rigger login` and of the ssh agent. The risk is that a run that a webhook starts can then read every repository that the person who runs the watcher may read.

The watcher refuses a source that is a `file://` URL, a local path or `dir://`, unless you give `--allow-local-sources`. With this flag, everyone who can push can read the repositories of the machine on which the watcher runs.

The watcher stops on `SIGINT` or `SIGTERM` (Ctrl+C). A running operation of the servers goes on, unless the policy says `cancel_on_shutdown`.

The watcher does the following, and all of it comes from the GitOps daemon:

- It polls the head of the branch and takes pushes. If the `webhook` block lets in tags or other branches, the watcher then [follows the one that was pushed](gitops.md#the-tag-or-branch-that-a-binding-follows), and `workbook status --addr` shows it (`Follows:`).
- It runs one run at a time, and merges the pushes that arrive during a run into the next run.
- It retries transient failures, with waits from 1 to 30 minutes. It does not retry a rejected or invalid commit.
- After `max_failures` failed runs of a commit it is `Degraded`, until a new commit, `workbook resume` or `workbook sync`. `workbook resume` runs the failed commit again, and `workbook sync` runs the branch or `ref` of the binding.
- It checks the drift every `drift_interval`.
- It keeps its status in the cluster, in the Variable `gitops/<binding>/status` of the namespace `default`. So a restarted watcher does not apply an unchanged commit again.

### Stop the applies

You can stop the applies in three ways. In each of them, the watcher keeps watching and reporting:

- `workbook pause` stops the applies through the API, or through the status in the cluster.
- With a change window (`policy.window`), a run outside the window only plans, unless a person starts it. A `workbook sync` applies outside the window too. When the window opens, a run applies, also after a restart.
- A `freeze` file at the root of the workbook, committed during an incident, stops the applies while the head has it. Every run then only plans, also a run of `workbook sync`, and no drift is healed. The first line of the file is the reason.

[GitOps](gitops.md#status-retries-and-pause) has the details. None of the three stops a `workbook apply` that a person runs, but this command warns about a `freeze` file.

### Reload the configuration

On `SIGHUP` (Linux, macOS), the watcher reads the startup configuration again without a restart. It takes these parts from it:

- the binding and its policy: mode, window, `auto_apply`, `heal`, prune, `max_failures`, the keys of `verify` and the secret of the webhook
- the notifications
- the tokens of the region, for example from a rotated token file
- the `values` and `limits` blocks, and `self`

A run that is under way ends with what it started with.

If the watcher cannot read the configuration, or if the binding in it has another name, nothing changes, and the log has an entry `FAILED` with the trigger `reload`. If the configuration is good, the log has an entry `RELOAD`. This entry names the keys that changed but that only a restart applies: `listen`, `api_token_env`, `tls_cert`, `tls_key`, `debounce`, `log_buffer_size`, `poll_interval`, `drift_interval`, and the `git` and `proxy` blocks.

## The watcher's own job

A watcher that runs as a Norca job may find its own job in the workbook. The watcher never applies, heals or prunes this job. Otherwise a bad commit could stop the only thing that can repair it.

If the plan of a stack changes the job, the watcher holds the stack until a person runs `workbook apply`, and it holds the stacks after it too. The change can be an update, a delete, an install of a release that holds the job, or a release of the namespace of the job that is removed. The watcher reports a drift of the job and never heals it.

The `self` block names the job. If there is no `self` block and the watcher runs as a Norca job, the job is the one of the task environment (`NORCA_JOB_ID`, `NORCA_NAMESPACE`).

## The API

| Endpoint | What it does |
| --- | --- |
| `POST /v1/workbook/webhook` | Takes a push, with the HMAC providers of the GitOps daemon. `/v1/gitops/webhook` works too |
| `GET /healthz` | Says that the watcher is alive, for a service check or a systemd watchdog. It needs no token |
| `GET /v1/workbook/status` | Gives the state and the status of the binding. The state is `idle`, `running`, `paused`, `degraded`, `frozen` (the commit has a `freeze` file), `waiting` (for the change window) or `awaiting-approval` (the deployments of the last apply wait until a person [approves](gitops.md#status-retries-and-pause) them). The status has the commits, the outcome of each stack, the held stacks and why, the releases that wait for approval, and the drift |
| `GET /v1/workbook/runs?tail=N` | Gives the outcomes of the last runs |
| `GET /v1/workbook/logs?tail=N` | Gives the log of the last runs |
| `GET /v1/workbook/drift` | Gives the drifted releases of the last drift check |
| `GET /v1/workbook/graph?format=text\|dot\|mermaid\|json` | Gives the order of the stacks and the dependencies of their releases, as `workbook graph` shows them. They are from the workbook of the last run, and the header `X-Norca-Workbook-Commit` has its commit |
| `POST /v1/workbook/sync` | Starts a run now, as a push does. It also runs a `Degraded` watcher, but not a paused one |
| `POST /v1/workbook/pause?reason=…`, `POST /v1/workbook/resume` | Stop and start the applies. The watcher keeps watching and reporting |
| `GET /metrics` | Gives the Prometheus metrics of the GitOps daemon |

All endpoints except the webhook and `/healthz` need the token of `api_token_env` (`Authorization: Bearer …`). Without a token, they answer on the loopback interface only.

These commands talk to the watcher:

| Command | What it does |
| --- | --- |
| `workbook status --addr :9096` | Shows the state of the running watcher. With `--format json`, it prints the answer of `/v1/workbook/status` |
| `workbook sync [--addr :9096]` | Starts a run of the branch or `ref` of the binding now |
| `workbook pause [--addr A] [--reason R]`, `workbook resume [--addr A]` | Go through the running watcher. Without `--addr`, they change the status of the binding in the cluster, for a watcher that is down (`--config` names the startup configuration) |

## Keeping it running

`workbook watch` is a foreground process. To keep it running, use the tool of the place in which it runs: a systemd unit, a Windows service wrapper, a container, or a Norca job, which the next section describes. For such a tool, the watcher has these properties:

- It stops cleanly on `SIGINT` and `SIGTERM`. A running operation of the servers goes on, unless the policy says `cancel_on_shutdown`. If the watcher fails to start, it exits with a code that is not zero.
- `GET /healthz` answers without a token, for a health check or a watchdog.
- It keeps no state on disk. The status of the binding is in the cluster, so a watcher that was restarted or moved goes on from it and does not apply an unchanged commit again. `placement.json` holds the remembered probes ([placement](workbook.md#placement-and-proxies)), and is only a cache in the cache directory of the user.
- It needs the master key (`--secret-key-file`) only for a startup configuration that holds `!enc:` values.

A watcher outside the cluster that it manages is the way to repair the cluster in an emergency. Even if Norca is down, this watcher still runs. If you want to keep a workbook from inside the cluster, with high availability, use a workbook Binding of [the GitOps operator](gitops-operator.md).

## As a Norca job

The watcher can run as a service job of the cluster that it manages. Norca then schedules, restarts and updates it, and shows it in its service catalog with the health check. [`examples/workbook/watch`](../examples/workbook/watch) has the job, the startup configuration and the ACL policy. The following holds for such a job:

- `identity { env = true }` gives the task its token (`NORCA_TOKEN`), which is the workload identity of the job. The ACL policy is bound to the job with `job_acl`, so there is no long-lived management token.
- In the namespaces to which the watcher writes, give the policy what the kinds of `auto_apply` need: object `write` on `rigger.norca.io/*`, and the rights of the resources ([tokens](workbook.md#tokens-on-the-servers)). A `plan-only` watcher needs only the read rights, with `read-secret` for the generated values of the stacks. Every watcher also needs `read` and `write` on the Variable `gitops/<binding>/status` of the namespace `default`.
- The secrets are the startup configuration, the Git token, the secret of the webhook and the token of the API. They come from a Variable of the job through templates, and never from the job file.
- Run only one instance, because two instances both apply. If you need high availability with a leader, use a workbook Binding of [the GitOps operator](gitops-operator.md).
- A watcher in Norca cannot repair Norca, so keep a watcher outside the cluster for an emergency. If both run at the same time, one of them must be `plan-only`.
