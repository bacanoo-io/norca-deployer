# Taking Over a Running Cluster

<!-- description: Write the plan and the local state for a cluster that somebody set up by hand, or whose plan is lost. -->

`norca-deployer import` writes a plan for a cluster that runs already. Use it in two cases:

- Somebody set up the cluster without the deployer.
- The deployer set up the cluster, and its plan or its [local state](getting-started.md#keep-the-local-state) is lost.

If you have a backup of the plan with `certs/` and `.norca-deployer/`, restore it. That is always better than an import, because an import cannot bring everything back.

`import` changes nothing on a node or in the cluster. It reads the configuration of each agent, writes a new directory, and shows what an `apply` would change. The cluster changes only when you run `apply` with the new plan.

## Before you begin

You need:

- A login to all machines with the same user and the same key, over SSH on the same port. A user other than `root` needs `sudo` or `doas` without a password.
- A management token, if the cluster has ACLs.
- The private key of the cluster CA, if you still have it. It is on no node. The deployer can use only an ECDSA key.
- A [master key](security.md#the-master-key). `import` writes the gossip key, the token, the key of the CA and the login of the backups encrypted, and does not run without a master key.

These clusters are refused, with a message that says why:

- The service of an agent has another name than `norca`, or no service runs the agent. An `apply` would start a second agent beside it. Rename the service first.
- A drop-in of systemd (`norca.service.d/*.conf`) of a server sets `ExecStart`. It wins over the service that an `apply` writes. A client with such a file is left out of the plan. All other drop-ins stay as they are, and `IMPORT.md` names them.
- Two nodes have one name. Give each agent a name of its own.
- A server cannot be read. A plan needs all servers.
- The cluster runs without TLS, and you give a CA. An `apply` cannot turn on TLS on one node after the other.
- TLS is not the same for all nodes, or a node has only one of `tls.http` and `tls.rpc`. Turn on both on all nodes by hand first. Set `tls.rpc_upgrade_mode` on all nodes until the last one has TLS. You can also turn off TLS on all nodes.
- A [rotation of the CA](ca-rotation.md) is in progress: a node trusts several CAs, or the nodes have different ones. End the rotation in the directory of the plan that began it. If that directory is lost, the message says what to do by hand. A CA file with a chain, for example a root and an intermediate CA, is refused too, because the deployer can use only one CA.
- The cluster has ACLs, and the token is not a management token.
- The region has a name that no plan can have, for example one with a space.
- The servers that you give are from several regions. Import each region alone.
- A [restore](restore.md) of the region is not over. End it first: the message says how. See [A restore that is not over](#a-restore-that-is-not-over).

### A restore that is not over

During a restore, one server has the state of a backup or no state yet, and the other nodes are not there. A plan of such a cluster would lack nodes. `import` sees a restore in these cases:

- In the steps 4 to 9 of the restore, the first server keeps a note of it. `import` sees the note if you name the first server with `--server`. The other servers do not run in these steps. If you name only one of them, `import` fails because no agent runs there, and does not name the restore.
- The note can also stay after the end of the restore, until the next `apply` in the directory of the restore opens the port. `import` refuses then too.
- From step 10 on, the servers have no note. `import` sees the restore only if you run it in the directory in which the restore ran. If the restore ran in another directory, end it before you import.

If the directory of the restore is lost, the message shows the commands that end the restore by hand.

## The import

<!-- steps -->

1. **Make a master key, if you have none.**

   ```sh
   norca-deployer secret create-key      # writes .norca-deployer.key (keep it safe)
   ```

2. **Run the import.** The address of one server is enough, because the server knows the others:

   ```sh
   norca-deployer import --server 10.0.0.11 --ssh-user root --ssh-key ~/.ssh/ops \
     --token-file mgmt.token --ca-cert ca.pem --ca-key ca-key.pem --out ./prod
   ```

   The directory `./prod` must be new or empty, and it cannot be the current directory. If the import fails or you interrupt it, it leaves no directory. If something kills the process, a directory with a name such as `prod.tmp-123` stays beside it. That one has the encrypted secrets of the cluster, so delete it.

3. **Read `prod/IMPORT.md`.** It says what cannot be done, what an `apply` would change, and which settings have no place in the plan.

4. **Complete the plan.** Change `prod/cluster.hcl` and the files in `prod/inventory/`, and look at the result, until `plan` shows only what you expect:

   ```sh
   norca-deployer plan -c prod/cluster.hcl
   ```

5. **Take over one client first.**

   ```sh
   norca-deployer apply -c prod/cluster.hcl --limit client-1
   ```

6. **Take over the rest,** when this client is healthy and its jobs run:

   ```sh
   norca-deployer apply -c prod/cluster.hcl
   ```

<!-- /steps -->

The deployer looks for `.norca-deployer.key` in the directory in which you run it. So run these commands where you ran the import, or name the key with `--secret-key-file`.

All flags are in the [command reference](commands.md#import).

### Nodes with other addresses

`import` connects to each node at the address that the node has in the cluster. If you reach a node at another address, name it with `--node`. If the machines are behind a machine with SSH, name that one with `--bastion`:

```sh
norca-deployer import --server 10.0.0.11 --bastion ops@gate.example.com \
  --node client-7=192.0.2.27 --ssh-key ~/.ssh/ops --out ./prod
```

If SSH is on another port than 22, give it with `--ssh-port`. It is the port of all machines, also behind a bastion, and the plan gets it as `ssh_port` in `defaults.hcl`. The bastion itself can have another one, which is a part of its address: `--bastion ops@gate.example.com:2222`. If some machines have a port of their own, `import` cannot read them. A client among them is left out of the plan, and a missing server ends the import.

A client that `import` cannot read is not in the plan. The file `clients.hcl` has it as a comment, with the reason. The cluster keeps this client, and no `apply` changes it. To take it over, repair what is wrong and run the import again with another directory. You can also remove the comment signs, but then the client gets only the settings that you write into its entry.

## What the import writes

| File | Content |
| --- | --- |
| `cluster.hcl` | The plan, with what all nodes have together |
| `inventory/<region>/defaults.hcl` | The login to the machines, and the bastion |
| `inventory/<region>/servers.hcl`, `clients.hcl` | The nodes, each with the settings that only it has (see [Inventory directory](inventory.md)) |
| `IMPORT.md` | The report |
| `certs/` | The certificate of the CA, and its key if you gave it, and the CA of each backup store with a `ca_file`. If there is none of them, the directory is missing |
| `.norca-deployer/` | The list of installed nodes, the gossip key, the management token and the host keys. The key and the token are encrypted |

The plan has the values that `import` found, not the defaults of the deployer. For example, it has the drivers of each client and the limit of open files. It has `cni.install: false`, because an `apply` would otherwise install the CNI plugins of the deployer on all nodes. So a new node gets no CNI plugins either, until you change this key.

If the servers do not agree about ACLs or about the checks of the certificates, the plan has the stricter value. If they run several versions, the plan has the newest one. `IMPORT.md` says so in both cases. The gossip key is the one that the servers use now, which can be another one than that of their configuration.

### The login of the backups

The plan gets the login of each S3 destination of the backups, as an [`auth`](configuration.md#the-login-of-a-destination) block of the type `keys`. All its values are encrypted with the master key. `import` finds the login in one of these places on the servers:

- `access_key`, `secret_key` and `session_token` of the destination.
- The `credentials_file` of the destination, with its `profile`.
- The variables `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY` and `AWS_SESSION_TOKEN` of the service.

If the servers have different logins, or if one of them cannot be read, the plan gets no login. What happens then depends on where the login is:

- If the login is in the configuration or in the variables of a server, the first `apply` removes it. `IMPORT.md` names the destination and the reason, and `plan` and `apply` warn. Give the destination an `auth` block before the first `apply`, because the backups can stop without it.
- If the login is in a `credentials_file` on all servers, `import` keeps the block `backup` as it is in [`extra`](configuration.md#server_settings). The servers use the same file as before, and the backups go on.

If a login comes from a drop-in of systemd or from the role of the machine, the plan gets none and nothing changes: an `apply` leaves both as they are.

## The report

### What an apply would change

At the end, `import` compares the nodes with the new plan, as [`plan`](how-apply-works.md#see-the-changes-first-with-plan) does. For that it downloads the release of the cluster. If the machine of the operator cannot download it, `IMPORT.md` says that the nodes were not compared. Then set `source: local-path` and `local_binary_path` in the section [`release`](configuration.md#release), and run `plan`.

For a cluster that the deployer set up, the comparison usually finds nothing. For a cluster that somebody set up by hand, it finds much, and you must read each line before the first `apply`:

- A new unit file, and another `norca.hcl` with other names of files.
- New certificates, if the files do not have the names or the subjects that the deployer gives them.
- New directories, and other rights on the directories that stay.

Each agent whose files change restarts, the servers one after the other and the clients in batches. So usually all agents of such a cluster restart.

If an `apply` refuses the plan as it is, `import` writes the directory all the same. `IMPORT.md` says what to complete, and the nodes are not compared.

### Directories that change

An `apply` sets the rights of the directories in the plan, so the plan has only directories of Norca alone. The name of a directory says nothing about that. `import` asks each node what is in the directory, and takes it only if everything there is known:

- The files that the agent and the deployer write, such as `server`, `client`, `alloc` and `plugins` in `data_dir`, and the log files.
- The configuration files and the files that the configuration names, such as the certificates. If the configuration does not name a certificate, `import` knows it only in the default directory of the deployer.
- The directories that the configuration gives to the agent alone, such as `plugin_dir` and `alloc_dir`. `import` does not look into them.
- What [`pki send-ca`](ca-rotation.md#what-happens-to-the-file) left beside a certificate.
- The [file systems of the deployer](#file-systems-of-the-deployer) that are mounted there. `import` does not look into them either. The directory `lost+found` of any file system is known too.

`import` does not take a directory of the system, the home of a user or a directory that it cannot read. It also does not take a directory with a host volume, with the backups of the cluster, or with a file that the `consul` or `vault` block names. Consul or Vault can need such a file too. If a path leads over a link, the directory at its end decides. In place of the others, the plan has the default of the deployer. The report has a line for each with the old directory, the new one and the reason. The directories of programs that all users can read, such as `/usr/local/bin` or `/opt/cni/bin`, stay as they are.

If the directory is the default of the deployer and has other files too, it stays in the plan, and the report names a few of the files. If others need them, move them before the first `apply`. If the default is a link to a directory of others, the node is not taken over.

An `apply` moves and deletes no files. Copy what the nodes still need to the new directory before the first `apply`, for example the network files of CNI. After it, delete the old files of Norca, because some of them have secrets.

The data cannot go to another directory in this way, because the agent would start there without its state. So if `data_dir` itself has other files, the node is not taken over, and the message names a few of them. Move them to another place and run the import again. If `data_dir` is the home of the user of the service, it can have files such as `.bashrc` and `.profile`, which count too. If it has the backups of the cluster, give the backups another directory first. Or stop the agent, move its data into a directory of its own, set `data_dir` and start the agent. Then run the import again.

### File systems of the deployer

If an earlier plan had the [`storage`](storage.md) block, its file systems are still on the nodes. `import` reads three things on each node: the record of the deployer, its lines in `/etc/fstab`, and what is mounted. If all of them say the same, the plan gets the entry, with the names of its nodes in `hosts`. If the earlier plan selected them with `node_pools`, write that key again in place of the names. If the disks of these nodes have different names, each node has its own in `storage_devices`. So the first `apply` finds the file systems as its own and changes nothing on the disks.

If they do not say the same, for example because a file system is not mounted, `import` does not guess. The node is not taken over, and the message says what does not fit and what you can do. If the node is a server, the import ends.

The plan has one directory and one type for all nodes of an entry. If some nodes have another one, they are not taken over either. The directory and the type of most servers count, and those of most clients only if no server has the entry.

A file system that the deployer did not make is never an entry of the plan. If the data of an agent is on one, for example on a disk that somebody mounted by hand, the report names it under "What nobody looked at". No `apply` changes it. If you want the deployer to take care of it, write the entry [with `adopt: true`](storage.md#take-over-a-file-system) yourself.

If a file system of the record is not mounted and has no line in `/etc/fstab`, somebody ended the care of the deployer for it. It is not in the plan, and a note in the report names it.

### Names in the certificates

`import` reads the certificate of each agent. The names and addresses of the servers that the deployer does not add by itself go into [`security.pki`](security.md#node-certificates) as `server_additional_dns_sans` and `server_additional_ip_sans`. SPIFFE IDs turn on `spiffe` with their trust domain. The report names what the plan cannot have, for example another name in the certificate of a client. Such a name goes when the deployer issues the next certificate.

Without the key of the CA, the plan has only the names that all servers have, and `spiffe` only when each node has its ID. The report names the others.

### Settings without a place in the plan

The agent has settings that no key of the plan has. If a setting is in the `server` or `client` block, `import` keeps it in [`extra`](configuration.md#server_settings). The report lists the others, each with its file and line. The first `apply` removes them from the nodes.

The report never shows a secret. If a value is a secret, or its key has a name like one, the report has only the key, and the plan does not have the value. The first `apply` removes it from the node. The report names the key of the plan for it, if there is one. If a node needs the value, write it there before the first `apply`. The deployer can keep the Consul token encrypted, in the file of `consul.token_file`, and the login of a backup destination, in its `auth` block. All other keys of the report have the value in clear text.

The variables of the service have no key in the plan, and what needs them stops after the first `apply`. If an agent needs them, set them in a drop-in of systemd, for example `/etc/systemd/system/norca.service.d/variables.conf`. No `apply` changes a drop-in. Name a file that only `root` can read there with `EnvironmentFile=`, because every user can read the variables that are in the unit itself.

### What a lost state takes with it

Some secrets are on no node, or only as copies that the deployer cannot use. An import cannot bring them back:

- The link root of [region links](multi-region.md#region-links). Without it, nobody can renew the link CA of the region.
- The [libvirt CA](security.md#the-libvirt-ca-per-region) of VM hosts that migrate machines over TLS.
- The certificates of earlier CAs of the cluster in `certs/retired/` and `certs/norca-ca-sent.pem`. Without them, [`pki send-ca`](ca-rotation.md#machines-outside-the-plan) leaves an earlier CA in the file of a machine and names it.
- The private key that signs the backups. Bring it to the new directory and name it in `backup.signing.key_file` before the first `apply`. An `apply` of a plan without this key deletes it from the servers.
- The values that `!generate:` and `!nkey-seed:` made.

### What import does not look at

`import` does not look at libvirt on the hosts, at the VM driver, at programs that are no part of Norca, or at the rights on the directories of Windows nodes. It also reads no packages, scripts, kernel settings, firewall rules or `/etc/hosts`. If the deployer has to manage them, add them to the plan.

It reads only the names of the drop-ins of systemd and of their variables, and no certificates that are not on an agent, such as those of the operators and of monitoring. Before you replace the CA, make a list of them.

The cluster also does not know which machines have a copy of the CA and are no node. Write them into [`security.pki.ca_copies`](ca-rotation.md#machines-outside-the-plan), and `pki send-ca` gives them a new CA. A client that somebody joined by hand does not belong there after the import, because the inventory has it.

## An import without the key of the CA

Without `--ca-key`, the plan has only the certificate of the CA. `plan` works, and `apply` can change a node whose certificate stays. Nobody can add a node, and nobody can change the address of a server. If the deployer did not set up the cluster, usually no certificate stays: the deployer looks for the files `server.pem` and `client.pem` in the directory `tls_dir` of the plan. Then each `apply` stops before it changes something. Before you do any of this, replace the CA with `pki rotate-ca --lost-key` (see [A lost key](ca-rotation.md#a-lost-key)).

The same is true if the key is not an ECDSA key, for example an RSA key, or if it belongs to another certificate. If you find the key later, write it to `certs/norca-ca-key.pem`.

If the plan has `security.verify_https_client: true`, begin the rotation before the first `apply`. The machine of the operator needs a client certificate then, and nobody can issue it.

## The objects of the cluster

The plan has no namespaces, policies, node pools, Variables or jobs, and an `apply` changes none of them. It only creates the namespace `norca-system` if the cluster does not have it. To write these objects as files, use [`workbook import`](workbook.md#taking-over-an-existing-platform).

The report also lists:

- The releases of Rigger with their owners. The plan has no `rigger` section, because the source of a release is not in the cluster.
- The bindings of a GitOps daemon, by their names. They were in the plan of that daemon, so write them again. The `Binding` objects of `norca-gitops` are in the cluster and go on working.
- The machines of [node scaling](node-scaling-machines.md). They are not in the inventory. `cluster.hcl` has a `node_scaling` section as a comment, with the values that the cluster knows.
- What waits since a [restore](restore.md#after-the-restore): the workbook, the Rigger stack or both. A restore holds them back in the cluster, for every plan of the region, also months later. The new plan has neither of them, so nothing else would tell you. The report names the command that ends each wait: `norca-deployer gitops resume --workbook` for the workbook, and `norca-deployer apply --after-restore` for the stack. First write the block into the plan and look at the output of `plan`. The workbook can also wait because somebody paused it, and the report then has the reason of that person.
