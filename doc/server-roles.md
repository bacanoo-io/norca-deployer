# Server Roles: Voters, Standbys and Observers

<!-- description: The role of each server in the Raft cluster (voter, standby, observer) and the autopilot section that lets a standby take the vote of a failed voter. -->

Every server of a region has a **role** in its Raft cluster, set per master in `server_settings.role`:

- **`voter`** (the default) votes and can become the leader.
- **`standby`** replicates the state without a vote, and **takes the vote of a failed voter** when autopilot is told how many voters to keep (`autopilot.target_voters`).
- **`observer`** replicates the state, answers stale reads, runs scheduler workers and can take the backups, but **never votes**.

What the roles do in Norca is described in [Observers and hot standby servers](https://bacanoo-io.github.io/norca-doc/docs/features/server-roles/). This page is about the plan.

## The roles in the plan

`bootstrap_expect` counts only the masters with the role `voter`, and the deployer sets it to that number when the plan leaves it out. Only the voters get it in their configuration: a standby or an observer joins the cluster the voters elect (Norca refuses a non-voter that expects to bootstrap alone), so one voter with a standby or an observer works too. At least one master must be a voter.

A standby is promoted only when the cluster has a target number of voters. **The plan sets it in the `autopilot` section:**

| Key | Norca's default | Description |
| --- | --- | --- |
| `target_voters` | (none) | The number of voters autopilot keeps by promoting a standby: `1`, `3`, `5` or `7`, usually the number of masters with the role `voter`. Without it a standby never gets a vote |
| `standby_failover_after` | `1m` | How long a voter is unhealthy before a standby takes its vote |
| `standby_cooldown` | `5m` | The least time between two changes of a standby's vote |

The section goes to two places:

1. **The `autopilot` block of `norca.hcl` on every server.** A new cluster bootstraps with it. A change of it restarts the servers one by one, like every change of their configuration.
2. **The autopilot configuration of the running cluster**, which is what counts once the cluster is up (the block of `norca.hcl` is read only at the bootstrap). After the cluster is up, `apply` reads it and writes the keys of the section that differ, with a check-and-set; the fields the section does not set keep their values. A configuration that matches is not written. It is the region's own: in a [multi-region](multi-region.md) setup every region's plan sets its own.

The checks of the plan:

- `target_voters` must be `1`, `3`, `5` or `7`, and not more than the masters with the role `voter` or `standby`.
- The durations must be Go durations (`90s`, `2m`, `1h`) and positive.
- A master with the role `standby` and no `target_voters` in the plan gives a warning, as does a `target_voters` below the number of voters (no standby is promoted while they are healthy). The target can also come from elsewhere, so neither stops the apply.
- **The autopilot configuration has one owner.** A [workbook](workbook.md) with an autopilot file (`operator/<name>.autopilot.hcl`) makes a release own the fields that file sets; a plan with both an `autopilot` section and such a file in its `workbook` is refused, since the two would write the fields back and forth. A [GitOps](gitops.md) binding or a release elsewhere that owns the autopilot configuration is not seen by the deployer: leave the section out of the plan then.

To remove the target from a running cluster (stop promoting standbys), run `norca operator autopilot set-config -target-voters 0`; leaving the key out of the plan does not change the cluster.

## Example: three voters, a standby and an observer

Three voters in three datacenters, a standby and an observer in a fourth site. The observer takes the backups (`prefer_observer`) and runs no scheduler workers.

```hcl
autopilot {
  target_voters          = 3                  # The three voter-role masters.
  standby_failover_after = "1m"
  standby_cooldown       = "5m"
}

backup {
  enabled         = true
  schedule        = "0 */6 * * *"
  prefer_observer = true                      # The observer takes the backups; the leader when it cannot.
  destination {
    name   = "s3"
    bucket = "norca-backups"
  }
  encryption {
    recipients = ["age1..."]
  }
}

inventory {
  masters {
    host       = "10.0.1.10"
    hostname   = "server-a"
    datacenter = "dc-a"
  }
  masters {
    host       = "10.0.2.10"
    hostname   = "server-b"
    datacenter = "dc-b"
  }
  masters {
    host       = "10.0.3.10"
    hostname   = "server-c"
    datacenter = "dc-c"
  }
  masters {
    host       = "10.0.4.10"
    hostname   = "server-standby"
    datacenter = "dc-d"
    server_settings {
      role = "standby"                        # Takes the vote of a failed voter after standby_failover_after.
    }
  }
  masters {
    host       = "10.0.4.11"
    hostname   = "server-observer"
    datacenter = "dc-d"
    server_settings {
      role = "observer"                       # Never votes.
      extra {
        num_schedulers = 0                    # Reads and backups only.
      }
    }
  }
}
```

The same in YAML:

```yaml
autopilot:
  target_voters: 3
  standby_failover_after: 1m
  standby_cooldown: 5m

backup:
  enabled: true
  schedule: "0 */6 * * *"
  prefer_observer: true
  destination: {name: s3, bucket: norca-backups}
  encryption: {recipients: ["age1..."]}

inventory:
  masters:
    - {host: 10.0.1.10, hostname: server-a, datacenter: dc-a}
    - {host: 10.0.2.10, hostname: server-b, datacenter: dc-b}
    - {host: 10.0.3.10, hostname: server-c, datacenter: dc-c}
    - host: 10.0.4.10
      hostname: server-standby
      datacenter: dc-d
      server_settings: {role: standby}
    - host: 10.0.4.11
      hostname: server-observer
      datacenter: dc-d
      server_settings:
        role: observer
        extra: |
          num_schedulers = 0
```

`bootstrap_expect` is 3 on every server, the voters. When a voter is unhealthy for a minute, autopilot promotes the standby (one in the datacenter of the failed voter first, here the only one) and removes the failed voter; when that server comes back it gets its vote again once it is stable, and the standby steps back after the cooldown. `norca operator raft promote-standby -id <standby> -replace <failed voter>` does the failover by hand without the wait.

## Removing a server

The decommission of a standby or an observer does not touch the quorum: it has no vote. See [Adding and removing nodes](adding-and-removing-nodes.md).
