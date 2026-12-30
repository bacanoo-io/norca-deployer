# Server Roles: Voters, Standbys and Observers

<!-- description: The role of each server in the Raft cluster (voter, standby, observer) and the autopilot section that lets a standby take the vote of a failed voter. -->

Every server of a region has a role in the Raft cluster of the region. You set it in `server_settings.role` of each entry of `inventory.masters`:

- `voter` is the default. It votes and can become the leader.
- `standby` replicates the state without a vote. If you tell autopilot how many voters to keep (`autopilot.target_voters`), a standby takes the vote of a failed voter.
- `observer` replicates the state, answers stale reads, runs scheduler workers and can take the backups, but it never votes.

[Observers and hot standby servers](https://bacanoo-io.github.io/norca-doc/docs/features/server-roles/) describes what the roles do in Norca. This page describes the plan.

## The roles in the plan

At least one master must be a voter. `bootstrap_expect` counts only the masters with the role `voter`. If the plan does not set it, the deployer sets it to that number.

Only the voters get `bootstrap_expect` in their configuration, because Norca refuses a server without a vote that expects to bootstrap alone. A standby or an observer joins the cluster that the voters elect. So a plan with one voter and a standby or an observer works too.

A standby can get a vote only when the cluster has a target number of voters. Set the target in the `autopilot` section of the plan:

| Key | Norca's default | Description |
| --- | --- | --- |
| `target_voters` | (none) | The number of voters that autopilot keeps: `1`, `3`, `5` or `7`. To keep it, autopilot promotes a standby. The number is usually the number of masters with the role `voter`. If the cluster has no target, a standby never gets a vote |
| `standby_failover_after` | `1m` | How long a voter is unhealthy before a standby takes its vote |
| `standby_cooldown` | `5m` | The shortest time between two changes of the vote of a standby |

The deployer writes the section to two places:

1. The `autopilot` block of `norca.hcl` on every server. A new cluster reads it at the bootstrap, and only then. If you change the section, the servers restart one by one, as they do for every change of their configuration.
2. The autopilot configuration of the running cluster, which is the one that counts after the bootstrap. When the cluster is up, `apply` reads this configuration and writes the keys of the section that differ, with a check-and-set. A field that the section does not set keeps its value. If nothing differs, `apply` writes nothing.

Each region has its own autopilot configuration, so in a [multi-region](multi-region.md) setup the plan of each region sets its own.

The deployer checks these rules:

- `target_voters` must be `1`, `3`, `5` or `7`, and it must not be more than the number of masters with the role `voter` or `standby`.
- The durations must be positive Go durations, for example `90s`, `2m` or `1h`.
- If a master has the role `standby` and the plan has no `target_voters`, the deployer prints a warning. It also prints a warning if `target_voters` is less than the number of voters, because then no standby gets a vote while the voters are healthy. The target can also come from another place, so these warnings do not stop the apply.
- The autopilot configuration has one owner. If a [workbook](workbook.md) has an autopilot file (`operator/<name>.autopilot.hcl`), a release owns the fields that this file sets. The deployer refuses a plan that has an `autopilot` section and also such a file in its `workbook`, because each of the two overwrites the fields of the other.

The deployer does not see a [GitOps](gitops.md) binding or a release in another place that owns the autopilot configuration. If there is one, leave the section out of the plan.

If you leave the key out of the plan, the cluster does not change. To remove the target from a running cluster, so that no standby is promoted anymore, run `norca operator autopilot set-config -target-voters 0`.

## Example: three voters, a standby and an observer

This plan has three voters in three datacenters, and a standby and an observer in a fourth site. The observer takes the backups (`prefer_observer`) and runs no scheduler workers.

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

On each of the three voters, `bootstrap_expect` is 3.

If a voter is unhealthy for a minute, autopilot promotes the standby and removes the failed voter. Autopilot takes a standby in the datacenter of the failed voter first, but here there is only one. When the failed server comes back and is stable, it gets its vote again, and the standby gives its vote back after the cooldown.

To do the failover by hand without the wait, run `norca operator raft promote-standby -id <standby> -replace <failed voter>`.

## Removing a server

A standby and an observer have no vote, so their decommission does not change the quorum. See [Adding and removing nodes](adding-and-removing-nodes.md).
