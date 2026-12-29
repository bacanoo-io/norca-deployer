# Status of a Cluster

<!-- description: One command that shows how the nodes, the servers, the clients, the certificates and the last backup of a cluster are, for a person and for a monitoring system. -->

`norca-deployer status` shows how a cluster is. It connects to the nodes of the plan over SSH, asks the servers, and prints one line for each thing that it looked at. It changes nothing.

```sh
norca-deployer status -c cluster-deploy.yaml
```

In this example Norca does not run on one client, a server waits for a restart, and the certificate of another client ends soon:

```text
Cluster prod, region eu, datacenter dc1

Nodes (5):
  ok        norca-server-01   running, v0.3.0
  ok        norca-server-02   running, v0.3.0
  warn      norca-server-03   an apply left the restart of the agent open; running, v0.3.0
  error     norca-worker-01   the service does not run; v0.3.0
  ok        norca-worker-02   running, v0.3.0

Servers (6):
  ok        leader            norca-server-01
  ok        peers             3, as in the plan
  ok        autopilot         healthy, 1 server can fail
  ok        norca-server-01   leader, voter, not sealed
  ok        norca-server-02   voter, not sealed
  ok        norca-server-03   voter, not sealed

Clients (2):
  error     norca-worker-01   down, eligible
  ok        norca-worker-02   ready, eligible

Certificates (6):
  ok        cluster CA             ends on 2036-12-29
  ok        node norca-server-01   ends on 2029-12-29
  ok        node norca-server-02   ends on 2029-12-29
  ok        node norca-server-03   ends on 2029-12-29; the running agent may still use an older one, as its restart is open
  ok        node norca-worker-01   ends on 2029-12-29
  warn      node norca-worker-02   ends on 2027-01-19, in 21 days

Backup (1):
  ok        last backup   complete, 5 hours ago

Status: 2 errors, 2 warnings.
```

`status` does not compare the files of the nodes with the plan. [`norca-deployer plan`](how-apply-works.md#see-the-changes-first-with-plan) does that. So `status` also works while the plan file has changes that no `apply` made yet.

If more than 20 lines of a section are `ok`, one line gives their number, and `-o json` names each of them. The same is true for more than 20 lines with the same problem.

## Only some nodes

With `--limit` the sections `Nodes` and `Certificates` have only the lines of the nodes that you select. The values of the flag are those of [`apply --limit`](how-apply-works.md#change-only-some-nodes).

```sh
norca-deployer status -c cluster-deploy.yaml --limit norca-worker-01 --limit norca-worker-02
```

The output begins with the selected nodes and says that the lines of the others are left out. All other sections are about the whole cluster, and so are the certificates of the CAs, of clients beside the plan file and of machines that joined by themselves. These lines count for the exit code too.

`status` then connects only to the selected nodes and to the servers. The state of the other clients comes from the servers. If the plan has neither a `hostname` nor an IP address for such a client, and no `apply` read one on its network card, only the machine knows its name, and its line under `Clients` is `unknown`.

## The levels

Each line begins with one of four levels:

| Level | Meaning | In a monitoring system |
| --- | --- | --- |
| `ok` | All is well | Good |
| `unknown` | Nobody gave `status` the means to look, for example no token, or it cannot be known. The line gives the reason | No alert. Give `status` the token or the file that the line names |
| `warn` | Something needs attention soon, or is not as the plan says | A warning for working hours |
| `error` | Something does not work, or does not answer | An alert |

A server or a node that does not answer is an `error` and not `unknown`. So a cluster that nobody can ask never looks like a cluster that is well.

One `error` does not mean that the cluster is down. In a cluster of three servers, one that does not answer is an `error`, and the other two go on with the work. The line `autopilot` says how many more servers can fail.

## What each section shows

### Nodes

This section has one line for each node of the plan. It says whether the service of Norca runs and which version is installed. These things change the level:

- `error`: the node was not reached or could not be read, or the service does not run.
- `warn`: the installed version is not the one of the plan, the running agent has another version than the installed program, an `apply` left a restart open, the clock of the node differs from the one of this machine by more than 5 minutes, or no `apply` installed Norca there yet.

If a login with an [SSH agent or a certificate](configuration.md#ssh-agent-and-certificates) cannot work, for example because the certificate ended, `status` does not connect the node. The line says `not reached` and gives the reason. If this is the login to a bastion, each node behind the bastion gets the reason. The other nodes are read as usual. If a token waits for a touch and nobody touches it, the line says that the SSH agent did not answer, or that it still had the questions of other logins.

A node that an earlier `apply` installed and that is no longer in the plan is a `warn` too. A node under `inventory.decommission` is not read and is `unknown`. If its login with an agent or a certificate cannot work, it is an `error`, because the next `apply` cannot decommission it. If the deployer does not download the release (`release.source` is neither `official` nor `custom-url`), `status` does not compare the version with the plan, because a local file or a package can have any version.

If the address of a node is on a network card, `status` reads it there. A card that is not there or has no IPv4 address is a `warn`, and so are two nodes with the same address, at which an `apply` stops (see [The address of a node](networking-and-tuning.md#the-address-of-a-node)).

### Servers

The line `leader` names the server that leads the cluster. The line `peers` compares the number of servers in the cluster with the plan. The line `autopilot` gives the opinion of the servers about their own health. Then one line for each server says whether it is the leader, whether it votes, and whether it is sealed. A sealed server cannot decrypt its secrets until somebody unseals it (see [operator seal-status](https://bacanoo-io.github.io/norca-doc/docs/commands/operator/seal-status/)).

- `error`: there is no leader, no server answers, or one server does not run, does not answer, answers with an error of its own (HTTP status 500 or more), sees no leader, is sealed, or is unknown to the others.
- `warn`: the servers do not agree who the leader is, their number or one of them is not as the plan says, or a server is not healthy.

### Clients and other nodes

`Clients` has the clients of the plan with their state in the cluster. A client that is down, or that the servers do not know, is an `error`. A client that takes no new work, because it is draining or not eligible, is a `warn`.

`status` finds a client by its `hostname` in the plan. If the plan has no `hostname` for it, its address in the cluster counts, also when that is on a network card. If nobody knows an IP address for it either, for example because `host` is a DNS name, the name that the machine gives itself counts.

`Other nodes` has the clients that the plan does not have: the machines of the [node scaling operator](node-scaling-machines.md) and the machines that joined in another way. Here a machine that is down is only a `warn`, because nobody promised that it stays. A machine of the node scaling operator that starts or drains is `ok`.

### Certificates

This section gives the end of each certificate. These are the certificates of the CAs and of clients beside the plan file, the one of each node, and those of the machines of the node scaling operator. `status` opens no key.

| Certificate | `warn` from |
| --- | --- |
| Of a node, or a client certificate beside the plan | 30 days before its end. From then on the next `apply` issues it again |
| Of a CA | 180 days before its end. A CA that lives less than a year has it from half of its life on |
| Of a machine of the node scaling operator | 30 days before its end, or a twelfth of `node_scaling.validity`. The shorter time counts |

The node scaling operator replaces a machine in time. So a `warn` for such a machine says that this did not happen. A machine with `norca-join` renews its certificate by itself, and only the time of the last renewal is known. A renewal more than 7 days ago is `unknown`. If the certificate of such a machine ended, its client is down.

A certificate that ended, that is not valid yet or that nobody can parse is an `error`, and so is a node without one. A certificate file that does not exist on this machine is `unknown`. The days are counted with the clock of this machine.

### Backup

If the plan has a `backup` block, this section shows the last backup and how the schedule goes.

- `error`: the last backup failed.
- `warn`: there is no backup yet, the last one is only partial or lacks keys, the next one is overdue, the last one of the schedule was not good, the servers have the schedule off, or they no longer have the key that signs the backups.

## The token

`status` asks the servers through the `norca` program on one of them. The requests use the first token that it finds:

1. the token in the file of `--token-file`,
2. the token in the environment variable `NORCA_TOKEN`,
3. the management token that `apply` stored in `.norca-deployer/`.

The file can hold the token as it is, or a value that `norca-deployer secret encrypt` made with the master key. For the moment of a request, the token is in a private file on the server that `status` asks. If the connection breaks at that moment, the file can stay there. After an hour, the next request through the same server removes such a file, and copies of the deployer in its `/tmp` that are as old.

A monitoring system does not need the management token. A token with this ACL policy is enough:

```hcl
node {
  policy = "read"
}

operator {
  policy = "read"
}

# When the plan has a backup block.
backup {
  policy = "read"
}

# When machines renew their certificates with norca-join.
namespace "norca-system" {
  variables {
    path "nodescaler/join/*" {
      capabilities = ["list"]
    }
  }
}
```

`norca-system` is the default of `node_scaling.namespace`. What the token may not read is `unknown`, and the line names the missing right.

Without a token, `status` still shows the nodes, their certificates, the leader and the number of servers. The rest is `unknown`. If the cluster does not accept the token, the line `ACL token` is a `warn`.

## Exit codes

| Exit code | Meaning |
| --- | --- |
| `0` | Each line is `ok` or `unknown` |
| `1` | The command failed, for example because the plan file has an error |
| `2` | A line has the level `warn` or `error`. A wrong command line has this code too, and prints an error |
| `130` | The command was interrupted, by Ctrl-C, by `SIGTERM` or because its terminal was closed. It prints what it read until then |

To tell `warn` from `error`, read the key `level` of the JSON document.

## JSON output

`norca-deployer status -o json` prints one document:

| Key | Content |
| --- | --- |
| `cluster`, `region`, `datacenter` | The names in the plan |
| `limited_to` | The names of the selected nodes. The key is there only with `--limit` |
| `level` | The worst level of all lines |
| `nodes`, `servers`, `clients`, `other_nodes`, `certificates`, `backup` | The lines of each section. A section without a line is an empty list |
| `new_host_keys` | The SSH host keys that this machine sees for the first time, with `host` and `fingerprint`. `status` does not record them |
| `summary` | The number of lines with each level (`ok`, `unknown`, `warn`, `error`). `complete` says whether the command came to its end |
| `error` | Why the command failed or ended early. The key is there only then |

If the command fails before it reads anything, `level` is `unknown` and `error` gives the reason.

Each line has the keys `level`, `kind`, `name` and `detail`. The text in `detail` is for people and can change, so a program uses the other keys:

| Key | Content |
| --- | --- |
| `host`, `role` | The address of the node, and `master` or `client` |
| `reached`, `running`, `restart_pending` | Of a node: it answered, its service runs, a restart is open |
| `version_plan`, `version_file`, `version_agent` | Of a node: the version in the plan, of the installed program and of the running agent |
| `leader`, `voter`, `healthy`, `sealed` | Of a server |
| `status`, `eligibility`, `id` | Of a client. `status` and `id` are also there for a backup |
| `end` | The end of a certificate |
| `time` | The time of the last backup, or of the last renewal with `norca-join` |

If `status` does not know a value, its key is missing. `kind` says what the line is about:

| Section | Values of `kind` |
| --- | --- |
| `nodes` | `node`, `addresses` for an address that two nodes have, and `installed_nodes` for a problem with the list of installed nodes |
| `servers` | `acl_token`, `leader`, `peers`, `autopilot`, `server` |
| `clients` | `client` |
| `other_nodes` | `scaled_node`, `joined_node`, and `other_node` for a machine that can be either of them |
| `certificates` | `cluster_ca`, `node_ca`, `libvirt_ca`, `link_root`, `node_certificate`, `local_certificate`, `scaled_certificate`, `join_record` |
| `backup` | `backup` |

For example, this is the line of a certificate that ends soon:

```json
{
  "level": "warn",
  "kind": "node_certificate",
  "name": "node norca-worker-02",
  "detail": "ends on 2027-01-19, in 21 days",
  "host": "10.8.0.21",
  "end": "2027-01-19T10:38:21Z"
}
```

## How long it takes

`status` waits at most 10 seconds for the login to a node and 10 seconds for each answer, and it asks 20 nodes at a time. When an answer does not come, `status` does not ask that node again. If the node was a server, `status` asks another one. If a server answers with an error of its own, `status` also asks another one, and the line of the first server gives the error.

The whole run has no time limit. At the end, `status` waits at most 8 seconds for connections that hang. A node that does not answer costs 10 seconds, so 100 of them take about 50 seconds. The 10 seconds of a login do not run while it waits for an SSH agent. If the agent itself gives no answer for 10 seconds, all logins that wait for it end, so 100 nodes with such an agent take about 50 seconds too. A node that is slow but answers each question can take longer. Give a check that runs by itself a limit of its own, as in the next example.

## A check for a monitoring system

Many monitoring systems run a program and read its exit code: 0 is good, 1 is a warning, 2 is critical and 3 is unknown. This script translates the levels. It needs `jq`, a program that reads JSON.

```sh
#!/bin/sh
out=$(timeout 300 norca-deployer status -c /srv/norca/cluster-deploy.yaml --token-file /srv/norca/monitoring-token -o json)

# One line of text for each warning and error, and for a command that failed.
printf '%s' "$out" | jq -r '
  .error // empty,
  (.nodes[], .servers[], .clients[], .other_nodes[], .certificates[], .backup[]
    | select(.level == "warn" or .level == "error")
    | "\(.level): \(.name // .kind): \(.detail)")'

case $(printf '%s' "$out" | jq -r 'if .error then "failed" else .level end') in
  ok | unknown) exit 0 ;;
  warn) exit 1 ;;
  error) exit 2 ;;
  *) exit 3 ;;
esac
```

The machine that runs the check needs less than the one where you run `apply`:

- the plan file with the files that it names, and the master key if the plan has encrypted values,
- an SSH key for the nodes,
- the token,
- the certificates of the CAs in `certs/`, without their keys,
- `.norca-deployer/known_hosts`, so that a node with another host key is an error.

An SSH key that opens each node is still a strong key, so protect this machine too.

The [GitOps daemon](gitops.md#check-the-nodes) can serve the ends of the certificates as metrics, and it finds nodes that differ from the plan.

## What it does not show

- The certificates of the region link gateway and of the libvirt hosts.
- The jobs of the cluster, and the disks and the load of the nodes.
- Differences between the configuration of a node and the plan. `norca-deployer plan` shows them.
