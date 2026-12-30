# Restore a Cluster from a Backup

<!-- description: How to build a region again from a backup after the loss of all its servers: what you need, the steps of norca-deployer restore, bindings and stacks after it, a run that failed, and a drill. -->

`norca-deployer restore` builds a region again from a backup of its servers. Use it when all servers are lost. The command starts one server alone, puts the state of the backup into it, and then lets the other servers and the clients in.

Do not use it for a cluster that still runs. The command refuses a server that runs an agent or has the state of a cluster. To go back in time in a running cluster, use `norca operator backup restore -full`. If only some servers are lost, set their machines up again and run [`apply`](how-apply-works.md).

## What you lose

- What changed in the cluster after the backup is lost.
- Every task on a client that survived stops, and the scheduler starts it again. The data in `ephemeral_disk` is lost, also with `sticky` or `migrate`. The command names the jobs that keep data there. Data in a host volume or a CSI volume stays.
- Deployments that waited for an approval at the time of the backup wait again.
- What you stopped or purged after the backup runs again. This is also true for a batch job that ended after the backup, so its work is done twice. Stop such a job as soon as the cluster runs, or make sure that its work can be done twice.
- [Node scaling](node-scaling-machines.md) takes its node groups from the restored state. If a group is newer than the backup, the operator deletes the machines of this group that have no node in the cluster. If a group had fewer machines at the time of the backup, the operator can remove the others. If the restore makes a new CA, the operator replaces the machines of every group.

> [!WARNING]
> Look at the node groups before the clients come back, because the node scaling operator is a job and starts again on the first client. Compare the machines at the provider with the groups that you had at the time of the backup. If the operator would remove a machine whose data you need, protect this machine at the provider before you run the restore.

## What you need

- The plan, and a machine for each server of the plan. The machines must have no agent that runs and no state of a cluster. Step 1 also looks in the data directory that a configuration on the machine names. If the data of a server is on a disk of its own, make sure that the disk is mounted: a server with a configuration and without a state is only a warning. Step 1 reads only the file `norca.hcl` of a configuration directory. It does not see a `-data-dir` in the command line of the service. The deployer installs no agent like that. If somebody else installed an agent on the machine, look for its data yourself. They can have the same addresses as before.
- For a server with a file system of the [`storage`](storage.md) block, the disk. See [Disks of the servers](#disks-of-the-servers).
- The directory of the plan with `certs/` and `.norca-deployer/`, and the [master key](security.md#the-master-key) if you use one. A restore works without these two directories too, but it costs more: see [Without the local state](#without-the-local-state).
- The backup. See [Where the backup comes from](#where-the-backup-comes-from).
- The login to the S3 store, if the plan does not have it.
- The age identity that opens the backup, in a file.
- The management token from the time of the backup. It is in the state directory if the deployer bootstrapped the ACLs. Otherwise, give it in a file with `--token-file`.
- With `keyring.seal = "shares"`, a person who can make new unseal shares. If the backup has no keyring, you also need the holders of the old shares.

The age identity never goes to a node. A login to the S3 store that you give for the restore does not go to a node either. The login in the plan goes to the servers, as in an `apply`. The management token goes to the first server, because this server gets it at the bootstrap of the ACLs and in later requests. It goes over SSH in a temporary file that only the login user can read, and never as an argument of a program. The command shows none of these.

The command runs a `norca` program on your machine. It takes the one of `--norca-binary`, then the one on the `PATH` if it has the version of the plan, and then the release of the plan. With `release.source` `local-path` or `host-package`, the plan does not say the version, so you must give `--norca-binary`.

SSH must allow a forwarded port on the servers, because the backup goes into the first server from your machine. In `sshd_config`, `AllowTcpForwarding local` is enough. If SSH forbids it, the first step says so.

### Where the backup comes from

Without `--from`, the command reads the first destination of the [`backup`](configuration.md#backup) section. For another destination, or if the plan has no such section, name the place with `--from s3://BUCKET/PREFIX` or `--from file:///DIRECTORY`.

If the command cannot read this destination, or if it has no backup of the region, the command stops and changes nothing. It does not take another destination by itself, because the newest backup there can be another one. The error names the other destinations of the plan, each with the command that restores from it. Choose one, and run its command.

For an S3 store, the `norca` program of your machine reads the backup:

- If the bucket is one of the plan, the command uses the endpoint, the region, the CA (`ca_file`) and the [login](configuration.md#the-login-of-a-destination) of this destination. It reads the login before the first change, so a wrong file or a missing master key changes nothing.
- `--credentials-file` or `--profile` takes the place of the login of the plan. Use it if the login of the plan has expired. `--s3-region` and `--ca-file` take the place of the region and the CA.
- If the plan has no login for the bucket, the login comes from the environment: `AWS_ACCESS_KEY_ID` and `AWS_SECRET_ACCESS_KEY`, or `MINIO_ACCESS_KEY` and `MINIO_SECRET_KEY`. This is also so with `auth: {type: node}`.
- A bucket that is not in the plan never gets the login of the plan.

For a destination of the type `directory`, the command reads this directory on your machine, for example on a share that your machine mounts too. If your machine does not have it, copy the backups to your machine and give `--from file:///DIRECTORY`.

A directory whose file system is not mounted looks like a store without a backup. So the command stops before it reads the directory in these cases, and changes nothing:

- `/etc/fstab` of your machine has a mount for the directory, and it is not mounted now.
- Your machine is a server of the plan (`connection.mode: local`), the directory is on a disk of the [`storage`](storage.md) block, and this disk is not mounted.

Mount the file system, and run the command again. If the directory is on the disk of another server, the command cannot see it. If it finds no backup then, the error names the servers with such a disk that is not mounted.

Step 1 also asks the stores of the plan from each new server, as an `apply` does (see [The check of a destination](configuration.md#the-check-of-a-destination)). A fault is only a warning here, because the restore does not need the store after the copy. Repair it after the restore, or the new cluster has no backups.

## Restore the region

<!-- steps -->

1. **Leave the clients alone.** Do not restart or empty a client that survived. It keeps its tasks until the restored servers are there.

2. **Stop every GitOps daemon of the region.** The deployer cannot see them, and Git is newer than the backup.

3. **Prepare the machines of the servers.** Install the operating system and the SSH login that the plan names. Do not run `apply`.

4. **Run the restore.**

   ```sh
   norca-deployer restore -c cluster.hcl --backup latest --age-identity ~/backup-identity.txt
   ```

   For an older backup, give its ID in place of `latest`. The first step copies the backup to your machine and checks all of it. Nothing is changed on a machine before that.

5. **Compare the host keys.** A machine that was built again has another SSH host key, so the command stops and lists the fingerprint of each one. Compare it with the one on the console of the machine (`ssh-keygen -lf /etc/ssh/ssh_host_ed25519_key.pub`). If it is the same, run the command again with `--accept-new-host-key` and the name of the node, once for each node.

6. **Read what the command shows, and answer.** It shows the ID and the time of the backup, how old it is, who signed it, the servers, and what follows. It also names each server that nobody could ask. Make sure that this is the backup that you want. The name `latest` comes from a file that nobody signs.

7. **Wait for the end.** With `keyring.seal = "shares"`, the command stops at the seal of the first server. It shows the whole command that makes new shares, and it waits. Run the command on a machine that reaches the API of the first server and has the CA file, and put the management token into `NORCA_TOKEN` there. The holders must keep the new shares, because the old ones do not open the new servers. In step 10, they open each server that starts.

8. **Look at the report and at the cluster.** Continue with [After the restore](#after-the-restore).

<!-- /steps -->

## What the command does

| Step | What happens |
| --- | --- |
| 1 | Connects to all nodes, looks for a cluster that lives, and copies and checks the backup. A client that gives no answer is left out |
| 2 | Shows the backup and what follows, and asks |
| 3 | Prepares the servers as `apply` does, and starts none |
| 4 | Closes the RPC port of the first server, and starts this server alone. It is the first server of the plan with the role `voter` |
| 5 | Bootstraps the ACLs with the management token of the old cluster |
| 6 | Waits until the keyring is open, with `keyring.seal = "shares"` |
| 7 | Restores the backup into the first server |
| 8 | Makes sure that the server knows the token, that its secret store is open, and that a secret can be read |
| 9 | Makes a new root key if the backup lacks the active one, and pauses the GitOps bindings, the workbook and the Rigger stack |
| 10 | Opens the RPC port, starts the other servers, and restarts the first one with its normal configuration |
| 11 | Prepares the clients, and waits until they are back |
| 12 | Shows the report |

The first server gets no `backup` section before step 10. Otherwise, it makes a backup of its empty state and replaces `latest.json`.

No agent of a server starts with its machine before step 10. If a machine restarts during the restore, its server stays down until you run the command again.

### Disks of the servers

If the plan has a [`storage`](storage.md) block, step 1 decides about each disk, as an `apply` does. Step 3 formats the empty disks of the servers and mounts them before an agent starts. Step 11 does the same for the clients. A client that survived keeps its file system.

The restore stops in step 1 in these cases. If the look at a disk needs a package that the server lacks, it stops in step 3, before a server starts:

- A file system for the data of a server is not mounted. Nobody can tell whether it has the state of a cluster. The error names the disk and the directory. Mount the file system by hand, and run the restore again.
- A disk is not empty. See [When an apply refuses a disk](storage.md#when-an-apply-refuses-a-disk). Run the restore again after that, and not an `apply`, because an `apply` makes an empty cluster.
- The list of installed nodes names the file system of a machine that is gone. This is usual when a server was built again with an empty disk. Give the servers an entry of their own in `storage`, with a new name and the same `mount`. Change the name in `storage_devices` of the servers too. The entry of the clients keeps its name.
- A client does not answer, and no `apply` has noted its disks. Bring the client back, or take it out of the plan.

### The closed RPC port

Clients that survived try the addresses of the servers all the time. If a client reached the empty server, it would drop its tasks, also when the restore fails after that. So no other machine can reach the RPC port of the first server in the steps 4 to 9.

On Linux, the rule is a table of its own for `nft` (`inet norca_restore`), or the first rule of `INPUT` for `iptables` and `ip6tables` (the chain `NORCA-RESTORE`). On Windows, it is a rule of the Windows firewall. The deployer sets it whether or not the plan has a `firewall` section, and step 10 removes it.

> [!WARNING]
> With `iptables`, the first rule that fits decides. If a person or a program puts a rule for this port above that of the deployer during the restore, the port is open again. Change nothing in the firewall of this server until the restore is over. With `nft`, a later rule opens nothing.

If the server has none of these programs, the command stops before it starts a server. Close the port for every other machine in another way, for example in the firewall of the network, and run the command again with `--rpc-port-closed`. Give this flag in each run until the restore is over. In step 10 the command tells you to open the port. Do it at once, because the other servers wait for it.

### The clients

A client that reaches the restored servers notices that their state is another one. It stops its tasks, drops its old state, and takes work again. The servers mark a client as down that does not come back within `failover_heartbeat_ttl` (5 minutes by default), and give its tasks to other clients.

Step 11 waits up to `upgrade.health_timeout` seconds after the last client that came back. A client that is not back then is no error. The command names it and goes on.

With `auto_resync = false`, which is also the default without `security.tls_enabled`, a client does not drop its state by itself. The command names these clients and what you must do on each of them.

## After the restore

The report shows how many clients are ready, the jobs, the paused bindings, the deployments that wait for an approval, and the operations that the backup interrupted. It also names the secrets with `overwrite`, because the next `apply` writes the values of the plan over them.

Git and the plan are newer than the backup. So nothing puts their state over the restored one until you say so:

- The GitOps bindings are paused with the reason `restored from backup <id>`. These are the bindings of the plan, all others with a status in the cluster, and the Binding objects of the [GitOps operator](gitops-operator.md). A binding that was paused before keeps its reason.
- The [workbook](workbook.md) of the plan is [paused](gitops.md#pause-the-workbook-of-the-plan) in the same way. The pause is in the cluster, and the restore always writes it. So it also holds an `apply` from another directory.
- Every `apply` for this region leaves out the [Rigger stack](rigger.md) of its plan until one runs with `--after-restore`. The mark for this is in the cluster, in the Variable `gitops/_rigger/after-restore` of the namespace `default`. So it also holds an `apply` from another directory, for example in CI. `plan` and `status` show it. It does not hold back `norca rigger stack apply` when a person runs it.

If nobody can read this mark, for example because its root key is lost, every `apply` with a stack stops, also with `--after-restore`. Remove the mark with the command that the error shows:

```sh
norca var purge -region=eu -namespace=default gitops/_rigger/after-restore
```

The next `apply` from any directory then puts the stack of its plan over the restored releases. So stop every other `apply` for the region first, for example in CI. After you removed the mark, look at `norca-deployer plan`, and then run `apply`.

Do these steps when the cluster runs as you expect:

<!-- steps -->

1. **Look at the difference.** `plan` shows what an `apply` changes, also in the Rigger stack that it leaves out.

   ```sh
   norca-deployer status
   norca-deployer plan
   ```

2. **Apply the plan.** This writes the ACL policies, the namespaces and the secrets of the plan again. A secret without `overwrite` that the backup brought back stays as it is.

   ```sh
   norca-deployer apply
   ```

3. **Give the CA to the machines outside the plan.** Do this if the restore made a new CA (see [Without the local state](#without-the-local-state)). Until the restore is over, the command sends nothing.

   ```sh
   norca-deployer pki send-ca --show                     # who has which CA
   norca-deployer pki send-ca
   ```

4. **Apply the Rigger stack of the plan.** You can do this in any directory with a plan of this region. After the stack is applied, every later `apply` includes its stack again. If the run fails, run the same command again.

   ```sh
   norca-deployer apply --after-restore
   ```

5. **End the pauses.** Do it for one binding after the other.

   ```sh
   norca-deployer gitops resume platform
   norca-deployer gitops resume --workbook               # the workbook of the plan
   norca-deployer gitops resume --object apps/shop       # a Binding object
   ```

6. **Start the GitOps daemons again.**

7. **Make sure that backups run.** `norca operator backup list` shows them.

<!-- /steps -->

If a Rigger stack owns a Binding object, the next run of the stack writes the object again and ends its pause. The report names the owner.

An operation that ran during the backup does not go on, and its releases can be half applied. The report names its stack. Apply this stack again.

### Why the workbook waits: an example

A shop runs in the region `eu`. A CI job runs `norca-deployer apply` each night at 03:00, and the plan has a `workbook` block with `prune` and `prune_jobs`. This is what happens:

| Time | Event |
| --- | --- |
| Monday 02:00 | The backup is taken. The job `shop` uses the database `shop-db` |
| Monday 14:00 | A commit moves the shop to a new database. In the workbook, the job `shop` now uses `shop-db-2`, and the job `shop-db` is gone. An `apply` runs it |
| Monday 16:00 | The region is lost |
| Monday 18:00 | An operator restores the backup of 02:00. The shop runs again, with `shop-db` |
| Tuesday 03:00 | The CI job runs `apply` from its own checkout, which has the commit of 14:00 |

Without the pause, the last run moves the shop to `shop-db-2` and stops `shop-db`. Nobody looked yet if the data of `shop-db-2` is still there. With the pause, the run leaves the workbook out and says why:

```text
    The workbook cluster-config is left out: it is paused (restored from backup <id>); gitops resume --workbook ends the pause
```

This is no error, so the CI job ends as a normal run. If changes of the workbook do not arrive after a restore, look for this line first.

In the morning, the operator compares the workbook with the cluster and decides: bring the data of `shop-db-2` back, or take the commit back in Git. After that, the workbook runs again:

```sh
norca-deployer workbook plan -d cluster-config --prune --prune-jobs
norca-deployer gitops resume --workbook
norca-deployer apply
```

### A region that gets its first workbook later

The restore writes the pause of the workbook also when the plan has no `workbook` block, because another plan of the region can have one. The pause has no end of its own. For example, a region is restored in March without a workbook, and in June you add a `workbook` block to its plan. The first `apply` then leaves the new workbook out, with the line above and the ID of the backup of March. Run this once, and apply again:

```sh
norca-deployer gitops resume --workbook
```

You can run the command only after you added the block, because it needs the block in the plan.

The [Rigger stack](rigger.md) waits in the same way: if a region gets its first `rigger` stack months after a restore, `apply` leaves the stack out until you run `norca-deployer apply --after-restore` once.

If you write a new plan for the region with [`import`](import.md#the-objects-of-the-cluster), its report names what waits, with these commands.

## When a run fails

Run the same command again. It goes on with the same backup from the step that did not end, and it asks again. You can press Ctrl-C at any time. The command ends the change in progress and stops. Only the restore of the backup itself (step 7) runs to its end, unless you press Ctrl-C a second time.

Until the restore is over, no `apply` changes a server of the region:

- An `apply` in the directory of the restore stops and names the step.
- An `apply` from another directory finds the note of the restore on the first server. It stops before its first change. It shows since when the restore runs, and the commands that end it by hand. Run them in their order. The first two stop the agent and move its data directory away. Leave these two out only if the restore had reached step 10, because the server then has the state of the backup and other servers have joined it.
- An `import` of the region stops too, if it can see the restore (see [A restore that is not over](import.md#a-restore-that-is-not-over)).

The `norca` program goes on when it cannot restore the values of the Consul KV or the key of the secret store. The restore then stops once in step 7 and names the reason. The next run restores the backup once more. If the same part fails again, the restore goes on without it, and the report says how you restore the Consul KV by hand. All other warnings of this program are in the output and in the report, and do not stop the restore.

If a webhook refuses the pause of a Binding object, the command stops in step 9 and names the object. This happens when the webhook is a job, because no client runs a job yet. Take the webhook out of the kind `gitops.norca.io/Binding` with `norca object-kind apply`, and run the restore again. Put the webhook back after the restore.

If an admission webhook or an admission policy refuses a write of a Variable, the command also stops in step 9. Every restore writes at least the pause of the workbook and the mark of the Rigger stack there. Do one of these:

- If it is a webhook, take it out of `admission.webhooks` in the plan, and run the restore again. The first server then gets a configuration without it. After the restore, put the webhook back into the plan and run `apply`.
- If it is an admission policy that came back with the backup, delete the policy with the command that the error shows, and run the restore again. After the restore, write the policy again.

If the backup has no keyring, the secret store stays closed after step 7. The command stops and shows the command with which the holders of the old shares open it. Run the restore again after that. For the rest, see [A backup without its root keys](#a-backup-without-its-root-keys).

### A server that does not come back

A restore needs an answer from every server of the plan. If the machine of a server is gone for good, build it again. You can also take the server out: move it from `inventory.masters` to `inventory.decommission` and set `unreachable: true` there. Then run the restore again. The first server must stay in the plan when the restore has begun.

### A backup without its root keys

The servers encrypt some data with root keys, and a backup has these keys in its keyring. A backup can have no keyring, or lack single keys. Step 2 shows both cases as a warning. Nobody can read what a lost key encrypted: the Variables, the values of the Consul KV, and the private keys of the CAs that the servers keep. The secret store has a key of its own, so its secrets can be read when step 8 succeeds.

If the active root key is lost, the restored servers refuse to write a Variable. So step 9 makes one new root key. The bindings whose status cannot be read get a new status, which is paused. After the restore, write the lost Variables and the lost values again. The report names what is lost.

### Give a restore up

To begin with another backup, end the restore that is not over:

1. Stop the agents of the servers that the restore started, and move their data directories away. If the data directory is a disk of its own, move its content away. Do this before the next step: when the port is open, the clients reach this server at once, and with an empty state they drop their tasks.
2. Open the port of the first server. The file `/var/lib/norca-deployer/closed-port` (on Windows `C:\ProgramData\norca-deployer\closed-port`) names the program that closed it:

   ```sh
   # nft
   nft delete table inet norca_restore
   # iptables, and the same with ip6tables
   iptables -D INPUT -j NORCA-RESTORE
   iptables -F NORCA-RESTORE
   iptables -X NORCA-RESTORE
   ```

   On Windows, this is `Remove-NetFirewallRule -Name norca-restore`. Then remove the file.

3. Remove `.norca-deployer/restore-<region>.json`.

If you give the ID of another backup while a restore is not over, the error shows these steps with the names of your servers.

## Without the local state

A backup has no CA key. If `certs/` is lost, the restore makes a new CA:

- The clients do not trust the new servers. Step 11 gives the new CA to the clients of the inventory. Until then, they cannot come back.
- Machines of [node scaling](node-scaling-machines.md) are not in the inventory. Replace them.
- Clients that somebody joined by hand, monitoring and all other machines outside the plan need the new CA too.

If the restore made a new cluster CA, run [`norca-deployer pki send-ca`](ca-rotation.md#machines-outside-the-plan) after the `apply`:

```sh
norca-deployer pki send-ca -c cluster.hcl
```

It gives the new CA to the machines in `security.pki.ca_copies`, and the clients among them get their servers back. For a client, the certificate of the old CA has to be in `certs/retired/`, and the configuration of the client has to name a server of the plan. Otherwise the command refuses it, and it needs `certs/norca-ca.pem`, a new certificate and a restart by hand. Copy `certs/norca-ca.pem` by hand to every other place outside the plan.

The restore keeps the certificate of each old CA that a client of the inventory still has. It is in `certs/retired/`, under the name that a [rotation](ca-rotation.md#the-files-of-a-rotation) uses.

If `certs/` has only one of the two files of the CA, these are the rules:

- Without the key `norca-ca-key.pem`, the restore stops before its first change. Put the key back, for example from a copy of the directory. If nobody has the key, move `norca-ca.pem` into another directory too. The restore then makes a new CA.
- Without the certificate `norca-ca.pem`, the restore makes a new CA. It keeps the old key as `norca-ca-key.pem.before-<time>`, and says so.

If `.norca-deployer/` is lost, also give the management token with `--token-file`. The restore stores it for later applies when the restored servers know it. The gossip key can be a new one.

If your CA is your own (`security.pki.ca_cert_path`), nothing of this applies.

### During a rotation of the cluster CA

A restore does not go on while a [rotation of the cluster CA](ca-rotation.md) runs. The command stops before its first change and names the step of the rotation:

- At the step `prepared`, no node knows the next CA. End the rotation with `norca-deployer pki rotate-ca --cancel`, and run the restore.
- From the step `trust` on, the rotation cannot end without the cluster. This is also true if you cancelled it after this step. The error names the files in `certs/` that belong to the rotation and to its two CAs. Move these files into another directory, and run the restore again.

These are the files:

| File | Why it moves |
| --- | --- |
| `ca-rotation.json`, `ca-rotation-<region>.json` | The state of the rotation |
| `norca-ca.pem`, `norca-ca-key.pem` | The cluster CA, unless the plan names files of its own |
| `norca-ca-next.pem`, `norca-ca-next-key.pem`, `norca-ca-new-<fingerprint>-key.pem` | The next CA |
| `cli.pem`, `client-pool.pem`, `node-ca-<region>.pem`, the files of `pki issue-intermediate`, and the keys and chains of all of them | One of the two CAs signed them |

> [!WARNING]
> Move only the files that the error names, and never delete them. `certs/` also has files that the region still needs, for example the [libvirt CA](libvirt.md#the-libvirt-ca), a link root and `retired/`. Without them, the deployer makes new ones, and the hosts and the other regions do not trust those.

The price is the one of a lost CA, as above: the restore makes a new CA, and step 11 gives it to the clients of the inventory. If the plan names its own CA files, the restore uses these instead, and the clients come back without a new CA. The deployer makes `cli.pem` and `client-pool.pem` again. If you use a node CA or an intermediate CA, make it again after the restore with `norca-deployer pki issue-node-ca` or `norca-deployer pki issue-intermediate`.

If other regions use the same directory, their clusters still need these files. The error names these regions. Make a copy of the directory, move the files only in the copy, and run the restore there.

## A drill

Do this procedure once before you need it, and again after larger changes. Use machines of their own.

> [!WARNING]
> A drill with a backup of production starts the jobs of production once more, with its secrets. Put the machines of the drill into a network that cannot reach production or its data.

<!-- steps -->

1. **Copy the plan into an empty directory.** Do not copy `certs/` and `.norca-deployer/`. The drill then has a CA of its own, so no node of production can join it.

2. **Change the copy.** Put the machines of the drill into the inventory. Keep `metadata.region`, because the backup belongs to this region. Give `backup.destination` another bucket or prefix. Otherwise, the servers of the drill write their backups among those of production. If the plan has `security.pki.ca_copies`, take this list out. It names machines of production, and `pki send-ca` would give them the CA of the drill.

3. **Restore.** `--from` names the backups of production, and `--token-file` the management token.

   ```sh
   norca-deployer restore -c drill.hcl --backup latest --from s3://norca-backups/norca/eu \
     --age-identity ~/backup-identity.txt --token-file ~/management-token
   ```

4. **Break it off once.** Press Ctrl-C in one of the later steps, and run the command again.

5. **Look at the result.** Make sure that `norca-deployer status` shows all nodes, that the jobs run, that a secret can be read, and that the bindings are paused. Write down how long the restore took.

6. **Remove the machines of the drill** and its directory, which has the management token.

<!-- /steps -->
