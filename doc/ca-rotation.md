# Rotation of the Cluster CA

<!-- description: How to replace the CA of a running cluster with the next one in three steps: the commands, the machines outside the plan, backups and the way back, a CA of your own, and a key that was stolen or lost. -->

The cluster CA signs the certificates of all agents, and every agent trusts only the certificates of this CA. So you cannot replace the CA in one go: an agent with a certificate of a new CA has no connection to the agents that know only the old one. A rotation replaces the CA in three steps. The agents trust both CAs in between, so the cluster stays up.

`norca-deployer pki rotate-ca` prepares the rotation, and each `apply` after it does one step. Each step restarts every agent, the servers one after the other and the clients in batches, as for any other change. An agent that restarts does not stop its tasks.

This page is only about the CA of the cluster. The [libvirt CA](security.md#the-libvirt-ca-per-region) has no rotation. The link root of region links [has a rotation of its own](multi-region.md#rotating-the-link-root).

## When you need a rotation

- The CA ends soon. A CA that the deployer made is valid for 10 years, and the certificates of all nodes end with it. If it has less than 180 days left, `apply` and `status` warn. Begin the rotation while the CA has at least 60 days left, because the steps can wait for machines that are not in the plan. If the CA ended already, a rotation is not possible, because no agent trusts its certificates anymore.
- Somebody else has the key of the CA. Read [A stolen key](#a-stolen-key).
- Nobody has the key of the CA anymore. Read [A lost key](#a-lost-key).

The deployer never begins a rotation by itself.

### How long it takes

If all machines of the cluster are in the plan, you can run the three applies directly one after the other. For other machines, the steps `issue` and `drop` both wait until each machine followed the step before:

| Machine | How long each of the two steps waits |
| --- | --- |
| Made by node scaling, with `norca-join` | Until the machine renews its certificate. A certificate of `norca-join` usually lives 7 days, and then this is about 5 days |
| Made by node scaling, without `norca-join` | Until its node group replaces it. This can take as long as its certificate is valid, 60 days by default (`node_scaling.validity`). You can [have it replaced at once](#replace-the-machines-at-once) |
| Joined by hand | Until it has its files. `pki send-ca` [gives them to it](#machines-outside-the-plan), or you do it and tell the deployer so |

## Before you begin

- Use only one directory for the whole rotation: the one of the plan in which you run `pki rotate-ca`. The next CA, its key and the state of the rotation are only there.
- The directory must be on a file system with locks. Some network drives have none, and then `pki rotate-ca` stops with an error.
- If the servers use ACLs, the deployer needs the management token in its file. It asks the servers with it for the machines that are not in the plan.
- If you have a [master key](security.md#the-master-key), the deployer stores the key of the next CA encrypted with it. Without one, the key is in plain text, and the command warns.
- Run `norca-deployer status`. A node of the plan that does not answer holds up the next step.
- With `keyring.seal = "shares"`, tell the people who have the shares. Each step restarts each server once, and the server is sealed after that. `apply` waits until it is unsealed before it restarts the next one, for as long as the people need.
- If the CA of today is in `security.pki.distrusted_ca_files`, take it out. Otherwise, the deployer refuses the rotation.
- Make a list of everything outside the plan that connects to the cluster with a CA file, such as the computers of the operators, CI jobs, monitoring and `gitops daemon`. Put the machines that the deployer can reach over SSH into the plan, in [`security.pki.ca_copies`](#machines-outside-the-plan). Then one command gives them the CA in each step.

## The normal way

These are the steps for a cluster whose CA the deployer made. For your own CA there are [two differences](#a-ca-of-your-own).

<!-- steps -->

1. **Prepare the rotation.** The command makes the next CA in `certs/` next to the plan. It changes no node.

   ```sh
   norca-deployer pki rotate-ca -c cluster-deploy.yaml
   ```

   Make a new backup of the directory of the plan.

2. **Do the step trust.** After it, all nodes trust both CAs.

   ```sh
   norca-deployer plan -c cluster-deploy.yaml     # shows what the step changes
   norca-deployer apply -c cluster-deploy.yaml
   ```

   At its end, `apply` says whether every node finished the step and for what the next step waits. Make a new backup.

3. **Give both CAs to everything outside the plan.** The command does this for the [machines in `security.pki.ca_copies`](#machines-outside-the-plan):

   ```sh
   norca-deployer pki send-ca -c cluster-deploy.yaml
   ```

   `certs/norca-ca.pem` has both CAs now. Copy it to each other place that has a copy of the CA, before you go on. A program that has only the old CA cannot connect from the next step on. If a program reads the file only at its start, as `gitops daemon` does, restart it. If the plan writes the file into a secret or a Variable with `@certs/norca-ca.pem`, the entry needs [`overwrite: true`](secrets-and-policies.md#secrets-and-variables) to follow the rotation.

4. **See what is missing.** The command names the nodes and the regions for which the next step waits. `plan` also names the machines outside the plan.

   ```sh
   norca-deployer pki rotate-ca --show -c cluster-deploy.yaml
   ```

5. **Do the step issue.** The next CA signs all certificates again. From here on there is no way back to the old CA.

   ```sh
   norca-deployer apply -c cluster-deploy.yaml
   ```

   Make a new backup.

6. **Replace the other certificates.** Do this before the next step, for everything in [Certificates that you gave away](#certificates-that-you-gave-away). If a client is in `security.pki.ca_copies`, run `pki send-ca` again. It gives the client its new certificate, and a machine with `cli: true` the new certificate of the operator.

7. **Do the step drop.** After it, the nodes trust only the next CA. When every node has the step, the same `apply` ends the rotation.

   ```sh
   norca-deployer apply -c cluster-deploy.yaml
   ```

   Make a new backup. Then run `pki send-ca` once more, and copy `certs/norca-ca.pem` to the other places of step 3. The file has only the next CA now.

<!-- /steps -->

An `apply` that comes too early does no harm. It does its normal work, gives the files of the present step to the nodes that lack them, and says for what the next step waits. So you can also change the plan during a rotation, for example to add a node.

An `apply` with `--limit` never begins a step. It brings only its own nodes to the present one.

## What each step does

| Step | The nodes trust | The CA that signs | What happens |
| --- | --- | --- | --- |
| `prepared` | The old CA | The old one | The next CA exists only in `certs/`. No node knows it |
| `trust` | Both CAs | The old one | Each node gets a CA file with both CAs |
| `issue` | Both CAs | The next one | Each node gets a new certificate. The deployer also issues the client certificates next to the plan and the node CA of the region again |
| `drop` | The next CA | The next one | Each node gets a CA file with only the next CA. The old CA and its key go to `certs/retired/` |

Two steps that follow each other work together, so a rolling restart cuts nothing off. A node at `trust` and a node at `drop` do not. For this reason, a step begins only after every machine of the cluster finished the one before.

`plan` and `status` show at which step the rotation is. `status` has it in the section [Certificates](status.md#certificates).

### The files of a rotation

All of them are in `certs/` next to the plan:

| File | Content |
| --- | --- |
| `norca-ca.pem` | The CAs that the nodes trust, with the one that signs first. The path stays the same, so `NORCA_CACERT` can point to this file all the time |
| `norca-ca-key.pem` | The key of the old CA, and from the step `drop` on the key of the next one |
| `norca-ca-next.pem`, `norca-ca-next-key.pem` | The next CA and its key, until the step `drop` |
| `ca-rotation.json`, `ca-rotation-<region>.json` | The step, and how far each region is. The deployer removes them at the end |
| `ca-rotation.lock` | A lock that every `apply` with TLS takes, also without a rotation. `pki send-ca` takes it too. It has no content that you need |
| `norca-ca-sent.pem` | The CAs that `pki send-ca` has given to machines so far. With it, the command knows an old CA of this cluster and takes it out later. The file has no key |
| `retired/` | After the step `drop` the old CA with its key, and after a cancel the next CA with its key. A [restore](restore.md#without-the-local-state) that makes a new CA puts the certificate of the old one here, without a key. The names have a part of the fingerprint of the CA |

The deployer never deletes a file in `certs/retired/`. When nothing needs the old CA anymore, delete its key yourself.

While an `apply` runs, `pki rotate-ca` ends with an error, because nobody can begin a rotation then. Wait for the end of the `apply` and run the command again.

## When the next step waits

`apply`, `plan` and `pki rotate-ca --show` say for what the next step waits. These are the reasons:

- A node did not finish the step, because it was not reached or its agent is not healthy. Repair the node and run `apply` again. If the machine is gone for good, put the node into `inventory.decommission` with `unreachable: true` (see [A machine that is gone for good](adding-and-removing-nodes.md#a-machine-that-is-gone-for-good)).
- Another region with the same CA did not finish the step (see [Several regions with one CA](#several-regions-with-one-ca)).
- A machine that is not in the plan did not follow the step (see [Machines of node scaling](#machines-of-node-scaling) and [Clients that somebody joined by hand](#clients-that-somebody-joined-by-hand)).
- The servers could not tell the deployer which machines are outside the plan.
- The bootstrap Variable of node scaling was not written, because the last stage of the `apply` failed or was not reached.
- The next CA has less than 30 days left. This counts only before the step `issue`.
- With your own CA, the plan does not name the next CA yet. This counts only before the step `drop`.

A machine of the plan can come back with older CA files, for example from an older copy of its disk. The next `apply` gives it the files of the present step. If most nodes are behind, or too few servers are left for a leader, `apply` stops before it changes anything. Then the directory of the plan is probably the wrong one, and the error says what you can do.

## Machines outside the plan

Monitoring, the computer of an operator or a CI runner has a copy of the CA file, and no `apply` reaches it. Put such machines into the plan, and `pki send-ca` keeps their copies right:

```yaml
security:
  pki:
    ca_copies:
      - name: monitoring              # needs only the CA file
        address: 10.0.0.50
        path: /etc/prometheus/norca-ca.pem
        restart: prometheus
      - name: edge-7                  # a client that somebody joined by hand
        address: 10.0.0.77
        client: true
```

```sh
norca-deployer pki send-ca --show -c cluster-deploy.yaml     # who has which CA
norca-deployer pki send-ca -c cluster-deploy.yaml            # gives it to everyone who is behind
```

A machine gets the CAs that the nodes trust at that moment, so run the command after each step of a rotation. It leaves out who has them already, and you can run it again at any time. It never sends the key of the CA. The command also works without a rotation, for example for a new monitoring machine.

`--show` changes nothing. In a script, its exit code 2 says that a machine is behind or did not answer.

For a place that is not in the plan, give it on the command line:

```sh
norca-deployer pki send-ca --to anna@10.0.0.61:/home/anna/norca-ca.pem -c cluster-deploy.yaml
```

The connection of an entry has the [same keys as that of a node](configuration.md#connection). If the entry has no login, the deployer uses the user and the SSH key that the nodes have in common. It never gives a password of the nodes to another machine. `--to` can only name the user and the port. So in the example, the SSH key of the nodes must open the account of `anna`. A machine with another login needs an entry in the plan.

While the command runs, an `apply` with one of the plans of this directory waits up to 30 seconds and then ends with an error. A client that comes back slowly can take longer than that. Run the `apply` again afterwards.

While a [restore](restore.md) of the region is not over, the command sends nothing, also from another directory. A client must not come to a server that does not have its state yet. `--show` shows the list all the same, with a warning.

While a rotation is open, `apply`, `plan` and `status` name the machines of the list that are behind. They change nothing there. At other times they do not ask these machines.

### What happens to the file

- The file can have CAs of others too. They stay, and the output names them. The command adds and takes out only CAs of this cluster.
- If the deployer does not know an old CA of the cluster anymore, it cannot tell it from a CA of others. It stays too. The output has its name and fingerprint, so you can take it out by hand.
- Text between the certificates, such as a comment with the name of a CA, stays as it is.
- If the file has a private key, a certificate that is not one of a CA or a block that nobody can read, the command leaves it alone and says so. It does the same with a file that has no certificate.
- If there is no file and its directory exists, the command makes the file with the rights 0644. An existing file keeps its owner and its rights.
- If the path is a link, or a directory in it is one, the file behind the link changes, and the output names it. Everything that reads this file then trusts the cluster CA. With a link into the certificate store of the system, that is the whole machine.
- The command writes with the rights of an administrator. So it follows a link only if nobody else than an administrator, the login or the owner of the file behind it can change where it leads. In all other cases, the file stays as it is, and the output names the link. Write the path without the link into the plan then. An access list that lets others write to a directory counts too. The command cannot see one on a machine with BusyBox. So use no link in such a directory there.
- If somebody changes the file or a link while the command works, the command ends with an error for this machine. Run it again. On Windows, the last look at the key of a client and its exchange are two steps. Somebody who can change the directory can use the time between them to get the new key. So let only administrators change the directory of this key. The key of the operator does not have this gap.
- If one CA file serves clusters of two directories that have the same CA, run the command from both directories in each step. After the rotation in the first directory, the command takes the old CA out of the file, although the cluster of the second one still needs it. The command in the second directory puts it back.
- One copy of the old file stays beside it, with `.before-send-ca` at the end of its name.
- The service in `restart` restarts after a change, and only if it runs. Until that is done, a file with `.send-ca-restart` at the end of its name is there, so that a later run does the restart if this one breaks off.
- If a run breaks off, it can leave files of its own beside the file or in `/tmp`, and one of them can be a private key. On Windows, the temporary directory of the login takes the place of `/tmp`, and a run with another login does not see it. These files have `.norca-` and 16 characters at the end of their names, or `norca-send-ca.` at the start. The output names them, and the machine counts as behind until they are gone. The next run removes them if they are older than one hour. Younger ones can belong to a run that still works.

If a machine cannot be reached, the others still get their files. The end names who is missing, and the exit code is 1.

### Clients in the list

With `client: true`, the machine is a client of the cluster that is not in the inventory. The command reads the configuration that the service `norca` gives its agent, with all its files, and finds the paths of the CA file, the certificate and the key there.

The command changes nothing on a client in these cases, and it says why:

- The agent uses other files than `path`, `cert_path` and `key_path` of the entry.
- The agent is in another region than the plan, or the machine also runs a server.
- The agent does not run, or it runs with another configuration than the service would give it now. Restart it first.
- The CA file of the client has no CA of this cluster that the directory of the plan knows. The machine can belong to another cluster.
- The client sees a leader that is no server of the region of the plan. It is a client of another cluster then, also when both clusters have the same CA. To compare, the command asks the servers of the plan. If none of them names a leader, the command changes no client.
- The client has no connection to the servers, although its CA file has a CA that the nodes trust. Then something else is wrong there, and new files would hide it. Find the cause first.

A client can also lose the servers because its CA file has only an old CA of this cluster. This is so after `pki rotate-ca --immediately`, and after a [restore that made a new CA](restore.md#without-the-local-state). The command says that this client has lost the servers and why, and gives it its new files. For this, the directory of the plan must know the old CA, for example from `certs/retired/`. Another cluster can have the same old CA, so the configuration of the client must also name a server of the plan. The command looks at `servers`, at `server_join` and at the flag `-servers`. It compares them with the addresses and names of the servers in the inventory and with `security.pki.server_additional_dns_sans` and `server_additional_ip_sans`. If the directory does not know the old CA, or no name fits, or the command cannot read the configuration, nothing changes there. Then give the client [its files by hand](#clients-that-somebody-joined-by-hand).

If no such case stops the command, the client gets the CAs and, if it needs one, a new certificate and key, as a client of the inventory does. Then its agent restarts. The command waits until the agent is healthy and sees the leader of its cluster. The clients follow one after the other. If one does not come back, the command changes no other client, and it prints the commands that bring back the old files. The next run restarts this client again, also if it still has no connection to the servers. If the client saw the leader of this cluster before the change, the file with `.send-ca-restart` says so. The configuration of the client then need not name a server of the plan.

The rotation then knows that this client followed the step, and you need no `--ca-rotation-confirm` for it. For this, each client restarts once in each step. Before the next step begins, `apply` looks at these clients once more. If one has older files again, for example from a copy of its disk, the rotation waits for it.

In two cases the command gives the client its files but cannot tell whether the agent uses them. Each run then warns that the step needs `--ca-rotation-confirm`:

- The command cannot read the configuration of the agent, and the entry has `path`, `cert_path` and `key_path`. Without these three keys, the command changes nothing.
- The command cannot read the ID of the client, which is in the data directory of its agent.

Only `client: true` does all this. So `restart: norca` without it is an error.

A machine of node scaling does not belong in the list, because its node group replaces it. A protected one that nobody replaces can be in it.

### The certificate of the operator

With `security.verify_https_client`, a program needs a client certificate for the HTTP API. If a machine uses the one of the operator, set `cli: true`:

```yaml
security:
  verify_https_client: true
  pki:
    ca_copies:
      - name: ci-runner
        address: 10.0.0.60
        path: /home/ci/norca/ca.pem
        cli: true                     # also cli.pem and cli-key.pem, in /home/ci/norca
```

The machine then also gets `certs/cli.pem` and `certs/cli-key.pem`, in the directory of the CA file. With `client: true`, this is the directory of the CA file that the agent uses.

Whoever can read `cli-key.pem` can connect to the API as an operator. So give the field only to a machine that you trust as much as your own computer. No other machine gets the key, and `--to` never sends it.

The key belongs to the user that owns the CA file there. If there is no CA file yet, the command makes one that belongs to the login, or to `root` with sudo. The key then belongs to `root` too, and `ci` cannot read it. So copy the CA file there first, as the user that needs the key:

```sh
cp norca-ca.pem /home/ci/norca/ca.pem     # as ci on the machine
```

If the files already belong to `root`, a new owner of the CA file alone does not help, because the command leaves a current pair alone. Give all three files to the user:

```sh
sudo chown ci: /home/ci/norca/ca.pem /home/ci/norca/cli.pem /home/ci/norca/cli-key.pem
```

These are the rules for the pair:

- The key has the rights 0600. On Windows, only the owner of the CA file, the administrators and the system can open it. If others can read it later, the output has a warning, and the command does not change the rights. Take them away yourself.
- The certificate and the key change together. When the new pair is in its place, no copy of the old key stays.
- The command leaves both files alone if one of them is not from this cluster, is a link, or has more in it than the certificate or the key. It names the file and ends with the exit code 1. The machine still gets the CA. Move the file away, and run the command again.
- The service in `restart` restarts after a change of the pair too. The agent of a client does not, because it does not use the pair.
- `--show` says for each machine with the field if its pair is the current one.

In a rotation, the pair is new after the step `issue`. Until then the old one works, and it works until the step `drop` begins. So run `pki send-ca` between these two steps. `apply` names the machines without the new pair, but it does not wait for them. A machine that you forget cannot use the API after the step `drop`, until you run the command.

Plans of several regions in one directory share `certs/cli.pem`. It has the name of one region, but every region with this CA accepts it. An `apply` for another region than the last one makes a new pair with the name of its region. The copies on the machines still work then, but they are not the current ones, and `pki send-ca` sends the new pair.

If you take `cli: true` or the whole entry out of the plan, the pair stays on the machine and works until its CA is gone. The command does not remove it. Delete both files there yourself:

```sh
rm /home/ci/norca/cli.pem /home/ci/norca/cli-key.pem
```

If somebody has a copy of the key who must not have it, deleting it on the machine does not help. The servers accept the certificate as long as they trust its CA. Make a new CA as in [The normal way](#the-normal-way), and the servers refuse the old pair after the step `drop`.

### What the command cannot reach

The deployer cannot write into the secret store of a CI system. Put `certs/norca-ca.pem` there yourself in each step, and the new `certs/cli.pem` with its key after the step `issue`.

## Several regions with one CA

Plans of several regions in one directory [share the CA](multi-region.md#one-plan-per-region), so they share the rotation too. Run `pki rotate-ca` once, with one of the plans. Then run `apply` for the plan of every region, once for each step:

```sh
norca-deployer apply -c eu-central.yaml     # trust in eu-central
norca-deployer apply -c us-east.yaml        # trust in us-east
norca-deployer apply -c eu-central.yaml     # issue in eu-central
norca-deployer apply -c us-east.yaml        # issue in us-east
norca-deployer apply -c eu-central.yaml     # drop in eu-central
norca-deployer apply -c us-east.yaml        # drop in us-east, the rotation ends
```

The deployer finds the regions by their [lists of installed nodes](adding-and-removing-nodes.md#the-list-of-installed-nodes) (`.norca-deployer/nodes-<region>.json`). Two special cases follow from that:

- A region is gone. Move its list out of the directory, and no step waits for the region anymore. If nodes of the region still run, do not do this, because the rotation does not reach them then.
- A plan in another directory names the same CA. The rotation does not know this region and does not reach its nodes. Rotate it by itself after the first rotation: let its plan name the files of the old CA, and follow [A CA of your own](#a-ca-of-your-own). If the deployer made the CA, the files of the old one are in `certs/retired/` then.

## Certificates that you gave away

The nodes and the certificates next to the plan get new certificates from `apply` in the step `issue`. The deployer cannot reach the copies in other places. The servers refuse certificates of the old CA after the step `drop`, so replace these before:

- With `security.verify_https_client`, the copies of `certs/cli.pem` and its key. The new files are in `certs/` after the step `issue`. A machine with [`cli: true`](#the-certificate-of-the-operator) gets them from `pki send-ca`.
- The copies of `certs/client-pool.pem` and its key on machines that joined with them. A machine with `client: true` in [`security.pki.ca_copies`](#machines-outside-the-plan) gets a certificate of its own from `pki send-ca`.
- The intermediates of `pki issue-intermediate`. Issue each of them again with `--force`, and give it to the system that uses it.
- A node CA of `pki issue-node-ca` that an operator has outside of the bootstrap Variable. The step `issue` renews the files `certs/node-ca-<region>*.pem` of the region.

What `pki issue-intermediate` and `pki issue-node-ca` issue before the step `issue` still comes from the old CA, and it is of no use after the rotation. The commands warn about this.

## Machines of node scaling

The machines of the [node scaling operator](node-scaling-machines.md) get their first CA file from the bootstrap Variable. In each step, `apply` writes the CAs of the step into this Variable. New machines then have them from the start. The machines from before the step follow in different ways:

- A machine with `norca-join` gets the CAs of the step with its next certificate, which it renews by itself.
- A machine without `norca-join` keeps its first files. It has to be replaced by a new one.

`apply` and `plan` name the machines that are behind, and the time at which the next step can begin.

A machine that boots when a step begins still has the CAs from before. So the next step also waits until no such machine can join anymore. This takes the longest `join.deadline` of the node groups (15 minutes by default) and five minutes more.

A machine that is down counts too, because it can come back. It counts until the servers forget it.

### Replace the machines at once

If you do not want to wait until the node groups replace their machines, run the `apply` of the step like this:

```sh
norca-deployer apply -c cluster-deploy.yaml --replace-machines
```

Each node group that has a machine from before the step then replaces all of its machines, and their tasks move. The deployer does this by raising `rolling.generation` of the node group, once in each step. So give the flag in the step `trust` and again in the step `issue`.

If a Rigger release owns the node group, set the same generation in the stack of the release. Otherwise, the next run of the stack sets the old generation again, and the machines that were not replaced by then stay. The `apply` names the release and the generation.

A node group with `rolling.mode = "paused"` replaces nothing until you change that.

### Machines that nobody replaces

The operator never replaces a machine with the meta `norca.scale.protect = "true"`, and it replaces none in a node group with `enforce = false`. Without `norca-join`, such a machine never follows, and the next step does not begin. Do one of these:

- Drain the machine and remove it.
- Take the mark off, or set `enforce = true` in the node group.
- Put the machine into [`security.pki.ca_copies`](#machines-outside-the-plan) with `client: true`, and run `pki send-ca` in each step.

### If you turn node scaling off

Do not turn `node_scaling` off in the plan during a rotation. The bootstrap Variable then keeps the CAs of an earlier step, and an operator that still runs makes machines that cannot join after the rotation. To go on, turn it on again and run `apply`.

### If a renewal was lost

The deployer sees that `norca-join` got a new certificate. It does not see whether the agent of the machine uses it. In rare cases the answer of the join endpoint is lost on the way, or the endpoint could not read the Variable and gave the CAs from before. Such a machine loses the cluster later. So after a step, look for machines of node scaling that are down, and have them replaced.

## Clients that somebody joined by hand

No `apply` gives files to a client that is not in the plan and that node scaling did not make. The deployer also cannot tell what it has. So `apply` names it and waits.

The easy way is to put the client into [`security.pki.ca_copies`](#machines-outside-the-plan) with `client: true`. Then run `norca-deployer pki send-ca` after the step `trust` and after the step `issue`. It does everything that this section describes for the client, and the next `apply` goes on.

Without that, give the client its files by hand, and tell the deployer that it followed the step.

At the step `trust`:

1. Copy `certs/norca-ca.pem`, which has both CAs, over the CA file of the client.
2. Restart its agent.
3. Run `norca-deployer apply -c cluster-deploy.yaml --ca-rotation-confirm trust`.

At the step `issue`:

1. Give the client a new certificate and its key, for example the new `certs/client-pool.pem` and `certs/client-pool-key.pem` (`pki.generate_worker_pool_cert`).
2. Restart its agent.
3. Run `norca-deployer apply -c cluster-deploy.yaml --ca-rotation-confirm issue`.

If nothing else is missing, the `apply` with this flag also does the next step. So do everything else for the step before you run it.

After the rotation, you can give the client `certs/norca-ca.pem` once more. The file has only the next CA then.

The flag counts for this step and for the machines that the cluster has at this time. It does not count for a machine that is down, because nobody can restart its agent.

## Backups and the way back

Make a new backup of the directory of the plan after each step. An older backup does not fit the nodes anymore.

### If you used an older copy

If the nodes are at a later step than the directory, `apply` stops before it changes anything. Use the directory of the last `apply`.

If the copy is from before `pki rotate-ca`, it knows nothing of the rotation. While the nodes are at the step `trust`, `apply` then only warns: `Nodes trust a CA that this directory does not know, and an apply takes it from them`. `plan` gives the same warning, so stop there and look for the right directory.

### If an older backup is all that is left

Take the step from the nodes:

```sh
norca-deployer pki rotate-ca --step-from-nodes -c cluster-deploy.yaml
```

The command reads the CA files of the nodes, shows what it found, asks, and writes the step into `certs/ca-rotation.json`. Then apply the plan of each region. If the nodes are in the middle of a step, the command takes that step, and the next `apply` brings it to the others.

It needs these things:

- The key of the next CA in the directory. So the backup must be from after `pki rotate-ca`.
- An answer of every server, and of more than half of all nodes of the region. If a server is gone for good, put it into `inventory.decommission` with `unreachable: true`.
- Nodes with a later step than the directory.

If the key of the next CA is lost before the step `issue`, cancel the rotation and begin again. After that step, only a backup has the key.

### Cancel a rotation

Until the step `issue` begins, you can give the rotation up:

```sh
norca-deployer pki rotate-ca --cancel -c cluster-deploy.yaml
```

If no `apply` ran since `pki rotate-ca`, the rotation ends at once. Otherwise, the next `apply` of each region that took part takes the next CA from the nodes again, with one more rolling restart.

The machines outside the plan still have both CAs then. After the last of these `apply` runs, run `pki send-ca` for those in [`security.pki.ca_copies`](#machines-outside-the-plan), and copy `certs/norca-ca.pem` to the other places again.

The command looks at the nodes first:

- If an agent uses the next CA already, it refuses. The directory is an older copy then.
- If no node answers, if a server does not answer, or if there are other regions, it asks you. In a script, `--yes` answers the question.

The next CA and its key stay in `certs/retired/`.

### A file of a run that was killed

A file `certs/norca-ca-new-<fingerprint>-key.pem` that is there while no rotation runs comes from a `pki rotate-ca` that was killed. No node knows its CA, so you can delete it.

## A CA of your own

If the plan names the CA with `security.pki.ca_cert_path` and `ca_key_path`, the next CA is yours too. Give its files to the command:

```sh
norca-deployer pki rotate-ca -c cluster-deploy.yaml --ca-cert next-ca.pem --ca-key next-ca-key.pem
```

The deployer copies them into `certs/` for the time of the rotation. It never changes the files that the plan names.

The next CA must have a key of its own and must be able to sign the certificates of the plan. The certificate file must have one certificate and no private key. The deployer checks all of this before it begins. It also refuses a CA with less than 30 days left. Take one that is valid for longer than the CA of today.

There are two differences from [the normal way](#the-normal-way):

- There is no single file with both CAs, because `certs/norca-ca.pem` is not in use. At the step `trust`, make one for everything outside the plan:

  ```sh
  cat ca.pem certs/norca-ca-next.pem > both-cas.pem
  ```

  `pki send-ca` needs no such file. It gives both CAs to its machines here too.

- You have to change the plan between the steps `issue` and `drop`. Set `ca_cert_path` and `ca_key_path` to your files of the next CA, not to the copies in `certs/`. At the step `trust` and before, the plan has to name the old CA. At the step `issue` it can name either one. The step `drop` does not begin before the plan names the next one.

After the rotation, the deployer removes its copies. The files of the old CA stay where you have them.

## A stolen key

Whoever has the key of the CA can make a certificate for a server, until the step `drop` is done on all nodes. So with a stolen key, one `apply` does all steps, and it waits for no machine outside the plan.

1. Close the ports of the cluster to strangers.
2. Prepare the rotation:

   ```sh
   norca-deployer pki rotate-ca --immediately -c cluster-deploy.yaml
   ```

   The command shows which machines outside the plan lose the cluster, and how many unseals the servers need. Then it asks. In a script, `--yes` answers the question.
3. Run `norca-deployer apply -c cluster-deploy.yaml`. It does the steps `trust`, `issue` and `drop`, with a rolling restart of all agents for each.
4. Put the old CA into the plan and apply once more. The servers then refuse its certificates also later. The command and the `apply` name the file:

   ```yaml
   security:
     pki:
       distrusted_ca_files: [certs/retired/norca-ca-3f9a1c5e7b20d486.pem]
   ```

5. Run `norca-deployer pki send-ca -c cluster-deploy.yaml` for the [machines in `security.pki.ca_copies`](#machines-outside-the-plan). The clients among them get the cluster back with it. Give `certs/norca-ca.pem` to everything else outside the plan, and replace the [certificates that you gave away](#certificates-that-you-gave-away). Open the ports again.

If a rotation runs already, the same command makes it an immediate one, from its present step on. There is no way back to one step for each `apply`. `--cancel` works until the step `issue` begins.

What else can happen:

- An `apply` stops in the middle, for example because a client does not answer. Repair the cause and run `apply` again. It goes on in the same way.
- Several regions share the CA. One `apply` then goes as far as it can. The command and each `apply` say in which order to apply the plans.
- The CA is your own. The `apply` stops after the step `issue`, because the plan has to name the next CA before the last step. Put the next CA into the plan and apply again.
- `--limit` is refused, because each step needs all nodes.

### The machines that lose the cluster

- Machines of node scaling: their node groups make new ones in their place. But nobody replaces a protected machine, or one in a node group with `enforce = false`. Drain and remove these yourself.
- Clients that somebody joined by hand: give each one the new CA file and a certificate of the next CA, and restart its agent. `pki send-ca` does this for those in `security.pki.ca_copies`.

## A lost key

If you have the key in a backup, put the file back. You need no rotation then. If nobody has the key anymore, or nobody can decrypt its file, replace the CA without it:

```sh
norca-deployer pki rotate-ca --lost-key -c cluster-deploy.yaml
```

After that, run one `apply` for each step as usual. If the key is there and works, the command refuses. If the key file is encrypted and you give no master key, the command stops too, because the key can still be good.

If the CA is your own, also give `--ca-cert` and `--ca-key`. If the key was stolen and you do not have it either, add `--immediately`.

### What does not work until the step issue

Nobody can issue a certificate until the next CA signs. So until the step `issue`, do not add a node, and do not change an address or a name of a server. If a node of the plan needs a new certificate, `apply` stops before its first change and says which node it is.

### The deadline

The nodes keep the certificates that they have, also when these have only a few days left. The step `issue` has to be done before the first of them ends. The command, `plan`, `apply` and `status` name this certificate and the time.

If the machines outside the plan need longer than that, run `norca-deployer pki rotate-ca --immediately`. The rotation then goes on without them, and they lose the cluster.

If the certificate of a node ended before the step `issue`, the node can leave the cluster and come back:

1. Take the node out of the inventory and put it into `inventory.decommission` with `unreachable: true`. If it is a server, enough other servers have to stay for a leader.
2. Run `apply` until the rotation is at the step `issue`.
3. Put the node back into the inventory and run `apply` again.

If the certificates of most servers end, the cluster stops. Then only the key of the old CA helps, or a new cluster.

## The flags

These are the flags of `norca-deployer pki rotate-ca`:

| Flag | Meaning |
| --- | --- |
| (none) | Prepare a rotation. The next `apply` begins it |
| `--show` | Show the step, both CAs, the regions, the files and what the next step waits for. It changes nothing and goes with none of the other flags in this table |
| `--ca-cert <file>`, `--ca-key <file>` | The files of the next CA, for a plan that names its own CA. Give both |
| `--lost-key` | Nobody has the key of the CA of today |
| `--immediately` | One `apply` does all steps, for a stolen key. It also works while a rotation runs |
| `--cancel` | Give the rotation up. This works until the step `issue` begins |
| `--step-from-nodes` | For an older copy of the directory that is all you have left: take the step from the nodes |
| `--yes` | Do not ask. It goes with `--immediately`, `--cancel` and `--step-from-nodes` |

These are the flags of `norca-deployer apply` for a rotation. Neither of them goes with `--limit`:

| Flag | Meaning |
| --- | --- |
| `--ca-rotation-confirm <step>` | You say that the clients that somebody joined by hand followed the step, `trust` or `issue` |
| `--replace-machines` | The node groups replace their machines from before the step now |
