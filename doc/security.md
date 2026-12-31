# Security

This page describes the certificates, the keys and the secrets of a cluster: who signs them, where they are, and which of them the deployer encrypts. It also describes ACLs, SSH logins and SSH host keys.

## TLS and the internal CA

With `security.tls_enabled: true`, HTTP and RPC use TLS. RPC uses mutual TLS, so both sides need a certificate of the CA. The HTTP API asks its clients for a certificate only with `security.verify_https_client: true`, which is off by default. Without this key, everybody who can reach the API can send requests to it, and only [ACLs](#acls) and the firewall limit them.

The deployer selects the CA in this order:

1. Your own CA, which you name with `security.pki.ca_cert_path` and `ca_key_path`. Always set both, because one without the other is an error of the plan. Each key takes the path of a file, not the content of the file. If the deployer cannot load them, `apply` fails and does not create a second CA. If only the key file is missing, see "The CA key at rest" below.
2. `certs/norca-ca.pem` from an earlier `apply`.
3. A new CA, which is valid for 10 years. The deployer writes it to `certs/`, the key with mode 0600.

### The CA key at rest

If the deployer generated the CA and a master key exists (see [Secrets in the plan](#secrets-in-the-plan)), it stores the CA key encrypted with the master key. The gossip key and the management token are stored in the same way. Without a master key, it stores the CA key in plain text and `apply` warns. If a master key appears later, the next `apply` encrypts the existing CA key in place, and the CA stays the same.

A key file that you name in `security.pki.ca_key_path` is yours, and the deployer never rewrites it. If this file is encrypted, the deployer decrypts it with the master key.

An encrypted key without the master key is an error. The deployer does not generate a second CA.

If the key file is missing, `apply` warns and works with the certificate of the CA, as long as no certificate is due. If it must issue a certificate (for a new node, for other names, or because one ends soon), it stops before the first change on a node and names what needs the certificate and why. If the key file is missing and `apply` cannot read a certificate on a node, it also stops at this point, because it cannot tell whether a new one is needed.

Put the key back, for example from a backup. If nobody has it anymore, [replace the CA without its key](ca-rotation.md#a-lost-key).

### Node certificates

| Role | Common name | DNS SANs | IP SANs |
| --- | --- | --- | --- |
| Server | `server.<region>.norca` | `server.<region>.norca` (and `client.<region>.norca` on a master that runs a client), `*.server.<region>.norca`, `*.<region>.norca`, `localhost`, `*.norca.internal`, `pki.server_additional_dns_sans` | `host`, the [address in the cluster](networking-and-tuning.md#the-address-of-a-node), `127.0.0.1`, `pki.server_additional_ip_sans` |
| Client | `client.<region>.norca` | `client.<region>.norca`, `*.client.<region>.norca`, `localhost` | `127.0.0.1` |

A master with `client_settings` also runs a client. It has one certificate for both, so its server certificate also has the name `client.<region>.norca`. The listener of the direct migration of allocation data between the clients (`network.ports.alloc_migrate`) accepts only a peer certificate with that name, and the name `*.<region>.norca` does not count. The certificate of a master that is only a server does not have the name. If the certificate of a master with a client does not have the name yet, the next `apply` issues it again, and the agent restarts.

Node certificates are valid for 3 years, but never beyond the end of the CA that signs them. If the CA has less than 180 days left, `apply` warns, and it is time to [replace the CA](#replacing-the-cluster-ca).

With `pki.generate_worker_pool_cert: true`, the deployer issues `certs/client-pool.pem` once, for clients that join without the deployer.

With `security.verify_https_client: true`, the HTTP API requires a client certificate. The deployer then issues `certs/cli.pem` for operators.

### Replacing the cluster CA

You can replace the CA of a running cluster in three steps, without stopping the tasks. `norca-deployer pki rotate-ca` makes the next CA, and each `apply` after it does one step: the nodes trust both CAs, then the next CA signs, then the nodes trust only the next one. Do this in these cases:

- The CA ends soon.
- [Somebody stole its key](ca-rotation.md#a-stolen-key).
- [Nobody has its key anymore](ca-rotation.md#a-lost-key).

[Rotation of the cluster CA](ca-rotation.md) describes the steps, and what to do with machines that are not in the plan.

### The names that Norca checks

Norca checks the role names, and not the IP addresses of the peers. This is `verify_server_hostname`, which is on unless the plan sets it to `false`. A Raft connection or a server RPC needs `server.<region>.norca`, and a client RPC needs `client.<region>.norca`. So a client certificate does not depend on the address of the node, and it cannot act as the certificate of a server.

With `verify_server_hostname: false`, Norca checks only the CA. An agent that connects to a peer then takes any certificate of the cluster CA for the certificate of a server, and Raft and the server RPCs accept any certificate of the cluster CA. This includes the certificate of a client and the worker pool certificate.

### When a node certificate is issued again

The deployer keeps an existing certificate on a node while all of these conditions hold:

- The CA signed it.
- It has the expected names, and exactly the expected SPIFFE ID.
- Its key file is on the node, and it has the key of this certificate.

Otherwise, the deployer issues it again, and the agent restarts.

## SPIFFE IDs

With `security.pki.spiffe.enabled: true`, every certificate that the deployer issues from the cluster CA has a SPIFFE ID as URI SAN. The certificates of the [libvirt CA](#the-libvirt-ca-per-region) have none. SPIFFE consumers identify the nodes by this ID, and they take the trust domain from the certificate chain.

```yaml
security:
  pki:
    spiffe:
      enabled: true
      trust_domain: prod.example.com   # default "<metadata.name>.norca"
```

| Certificate | SPIFFE ID |
| --- | --- |
| Server | `spiffe://<trust_domain>/norca/<region>/server/<hostname>` |
| Client | `spiffe://<trust_domain>/norca/<region>/client/<hostname>` |
| `certs/client-pool.pem` | `spiffe://<trust_domain>/norca/<region>/client-pool` |
| `certs/cli.pem` | `spiffe://<trust_domain>/norca/<region>/operator` |
| A CA generated with SPIFFE on, and intermediates | `spiffe://<trust_domain>` |

- Every certificate has at most one SPIFFE ID, as SPIFFE requires. The `/norca/...` paths do not collide with the IDs of Norca workloads (`/ns/<namespace>/job/...`).
- If you turn SPIFFE on or change the trust domain, the deployer issues the node certificates again. The servers restart one at a time, and the clients in batches of `upgrade.max_parallel_clients` (default 1), as for any change of a certificate.
- An existing CA keeps its subject, so a CA from before SPIFFE was enabled has no SPIFFE ID. This is fine for a consumer that searches the chain from the leaf up and finds the trust domain in the leaf or intermediate certificate. If a CA has a different trust domain, the deployer warns.
- The trust domain must consist of lower case letters, digits, `.`, `-` and `_`. Node names and the region must be valid SPIFFE path segments (letters, digits, `.`, `-`, `_`). `validate` checks both.

### Intermediate CA for another PKI

If another system runs a PKI of its own with a signing CA, it can chain this CA up to the cluster CA with an intermediate:

```sh
norca-deployer pki issue-intermediate -c cluster.yaml --name mesh
```

The command writes `certs/mesh-ca.pem`, `certs/mesh-ca-key.pem` (mode 0600) and `certs/mesh-ca-chain.pem`, which holds the intermediate and the root.

The intermediate has the SPIFFE ID `spiffe://<trust_domain>`. It is valid for 5 years. You can change this with `--years`, but the command refuses an intermediate that ends after the cluster CA. The intermediate allows one more CA level below it, for a signer of the other PKI, and you can change this with `--max-path-len`. The command replaces an existing intermediate only with `--force`.

After a rotation of the cluster CA, nothing trusts an intermediate of the old CA. So [issue it again](ca-rotation.md#certificates-that-you-gave-away) during the rotation.

### Node CA for nodes that come up by themselves

An operator that creates nodes (autoscaling) must give every new node a client certificate, but the key of the cluster CA must stay with the deployer. So issue a limited intermediate CA for one region to this operator:

```sh
norca-deployer pki issue-node-ca -c cluster.yaml --region eu
```

The command writes `certs/node-ca-eu.pem`, `certs/node-ca-eu-key.pem` (mode 0600) and `certs/node-ca-eu-chain.pem`, which holds the node CA and the root. If you do not give the region, it is `metadata.region`. The command replaces an existing node CA only with `--force`.

By default, the node CA is valid for 180 days, and it is never valid longer than the cluster CA. To change the validity, use `--days`, or `--years` for whole years, but not both.

Rotate the node CA well before it expires, and give the new one to the operator. The validity is short because there is no revocation. A new node CA does not end the validity of an older one, because the servers trust the cluster CA, and the old node CA still chains up to it. So the certificates that a stolen key signs stay valid until the node CA itself expires.

The node CA signs only leaf certificates (path length 0), for server and client authentication. Name constraints limit what it can sign to what a node certificate has:

- The DNS names `client.<region>.norca` (and its subdomains) and `localhost`.
- The address `127.0.0.1`.
- With SPIFFE, the URIs of the trust domain. Without SPIFFE, no URI at all.

A certificate for a server (`server.<region>.norca`), for another region, or with a foreign name, address or trust domain does not pass the check. So nobody can use the key of a node CA to join the Raft cluster or to impersonate a server, as long as `verify_server_hostname` is on. With `verify_server_hostname: false`, every certificate that this key signs is enough for both. But the key can still make client certificates of its region, so keep it where only the operator can read it.

An agent presents the chain that it loads from its certificate file. For a node whose certificate a node CA signed, this file holds the leaf, followed by the node CA. Without the node CA in the file, the servers cannot check the certificate. The agents keep the cluster CA as their only trusted CA, and nothing changes on the servers.

After a renewal, send the agent a SIGHUP. The agent then reloads the certificate without a restart and keeps its connections.

### Shutting out a node CA

If the key of a node CA is lost, list the certificate of this node CA in the plan:

```yaml
security:
  pki:
    distrusted_ca_files: [certs/node-ca-eu.pem]
```

If the chain of a client has a certificate with the public key of the listed one, the servers then refuse this client. This includes a node CA that was issued again with the same key.

`apply` joins the files into `distrusted-ca.pem` in the TLS directory of every server and sets `distrusted_ca_file` in the `tls` block of the servers. The servers restart, which closes the connections of the nodes of that CA. Each file must hold at least one certificate.

Then issue a new node CA (`--force`) for the operator, and replace the certificates of the nodes that stay. After the listed CA expires, remove the entry.

The same key shuts out an old cluster CA after a [rotation because of a stolen key](ca-rotation.md#a-stolen-key). Add the old CA only after the rotation ended, because the agents need it until then.

## The libvirt CA per region

With `libvirt.migration`, the VM hosts of a region get certificates of a CA of their own, and not of the cluster CA or a node CA. The reason is that libvirt trusts every certificate that its CA signs, and a certificate that opens the cluster must never open a libvirt connection.

The first `apply` with migration on makes `certs/libvirt-ca-<region>.pem` and `certs/libvirt-ca-<region>-key.pem` (`<region>` is `metadata.region`). This CA is valid for 10 years. If less than 180 days are left, `apply` warns. The deployer has no rotation for it.

- If there is a master key, the deployer stores the key of this CA encrypted with it, as it does with the key of the cluster CA. The file has mode 0600. With `libvirt.migration.ca_cert_path` and `ca_key_path` you name a CA of your own instead, and the deployer never rewrites those files.
- A VM host trusts only the VM hosts of its own region. Its certificates have `OU=libvirt-<region>` and `O=<metadata.name>`, and `tls_allowed_dn_list` accepts only that. There is no migration across regions or plans.
- If the local state is lost (the `certs/` directory is gone, and the VM hosts still trust the old CA), `apply` refuses before it changes anything and says how to go on. It does not give some of the VM hosts a new CA.
- On the VM hosts, the CA is in `/etc/pki/CA/cacert.pem` and `/etc/pki/qemu/ca-cert.pem`. The keys of the VM hosts are in `/etc/pki/libvirt/private` (root only) and `/etc/pki/qemu` (root and the group of the QEMU user). So a QEMU process can read the key of its VM host, and that is why the CA is separate.
- On Alpine, QEMU runs as root unless its configuration names a user. The `libvirt` block sets the user `qemu` there, which is all that stands between a guest and its VM host (see [The user of QEMU](libvirt.md#the-user-of-qemu)).

See [libvirt on the hosts](libvirt.md#the-libvirt-ca).

## The link root of region links

With `security.region_links` (see [Region links](multi-region.md#region-links)), the regions share one link root, which signs the link intermediate of each region. The key of the link root is the one secret of region links that you must keep safe. Whoever has it can make an intermediate for any region, and so speak for that region on its links. The key never enters a cluster, because the deployer signs on the machine on which it runs.

### The files of the link root

With `ca: AUTO_GENERATE`, the root is `<ca_dir>/link-root.pem` and its key is `<ca_dir>/link-root.key`. `ca_dir` is the directory that the plans of every region share. During a rotation, the next root is `<ca_dir>/link-root-next.pem` and `.key`, which the deployer keeps in the same way.

If you keep the root in another place, name its files with `ca: "<certificate>,<key>"`.

### The link root key at rest

If there is a master key, the deployer writes the key of the link root encrypted with it, in the `!enc:` form of its other secrets and with mode 0600. You can then commit `ca_dir` to the plan repository. Every machine or CI runner that has the master key can use it, and only those.

Without a master key, the deployer writes the key in the clear. `apply` and `gitops run` then warn at every run, and `gitops daemon` warns once while it stays so. If a master key appears later, the next `apply` encrypts the key in place. `gitops run` and `gitops daemon` never rewrite it.

A key that you name with `ca: "<certificate>,<key>"` is yours, and the deployer never rewrites it. If it is encrypted, the deployer decrypts it with the master key.

### One master key for all regions

Every plan that shares `ca_dir` must use the same master key. This is the same `--secret-key`, `NORCA_DEPLOYER_SECRET_KEY` or `--secret-key-file`, or a copy of the same `.norca-deployer.key` in each directory from which you apply a plan. The deployer reads this file from the current directory. So if you run `secret create-key` once for each region, each region gets a key of its own.

A run with another master key stops with an error that says so. If an `apply` finds the key of the link root in the clear and encrypts it, it warns that from then on, every other plan that shares `ca_dir` needs the master key of this `apply`.

### When the deployer reads the link root

The deployer reads the certificate on every run, to compare its fingerprint with the root of the region. `apply` also reads the key on every run and checks that it is the key of the certificate. So if the master key is missing or is another one, `apply` stops at once, and not two years later when the intermediate is due.

`gitops run` and `gitops daemon` read the key to sign an intermediate. They do this for the first one of a region, at each renewal, and when the region switches to another root. In a rotation, they also make the next root. If the key of the root is encrypted, only a run with the same master key can do this. A run without it warns that the next root is due and goes on.

### A region with an intermediate keeps its root

A region that already has an intermediate keeps its root. The deployer stops this step with an error and changes nothing in these cases:

- `ca_dir` holds no root. The error names the fingerprint of the root of the region and the directory.
- `ca_dir` holds another root, and no rotation of `ca_dir` led to it. The error names both fingerprints and the directory.

If the servers dropped the intermediate of a region because its key was lost (`norca mtls link-ca request -force`), the region still has its root. The step then refuses in the same way. If `ca_dir` holds the root of the region, the step installs a new intermediate.

### Rotation of the link root

When a third of the lifetime of an `AUTO_GENERATE` root is left, the deployer rotates it in two steps. If somebody else may know the key of the root, replace the root at once with `pki rotate-link-root --immediately`. See [Rotating the link root](multi-region.md#rotating-the-link-root).

The deployer deletes the key of the old root at the switch. A rotation in one step cuts the links between the regions that moved and those that did not move, until every region is applied.

## Workload mTLS and the keyring of the servers

Two blocks of the server configuration that are about security are sections of the plan. The deployer writes them into `norca.hcl` of every server:

- [`mtls`](configuration.md#mtls) is the CA of native mTLS, which the leader runs. Its trust domain is `<region>.norca`. This is not `pki.spiffe.trust_domain`, which goes into the agent certificates that the deployer issues, and not `<region>.link`, which is the trust domain of region links. `leaf_cert_ttl` sets the lifetime of the workload certificates. The link certificates take it too, but they last at most 24 hours. Region links need this CA, so `mtls.enabled: false` with `security.region_links` is an error.
- [`keyring`](configuration.md#keyring) is the seal of the keyring. The deployer never holds or enters unseal shares, and its master key is not part of the seal. With `seal: shares`, each server that `apply` starts or restarts is sealed until its share holders unseal it.

The deployer reads the files of [admission webhooks](configuration.md#admission) (a CA bundle, a client certificate and its key) on the machine of the operator. If the key is encrypted, the deployer decrypts it with the master key. Then it uploads the files into the TLS directory of every server. It does the same with the private key that [signs the backups](configuration.md#signed-backups). The [registry credentials](configuration.md#registry-credentials) of the Docker driver go to the nodes that run a client in the same way.

## Gossip encryption

`security.gossip_encryption_key` accepts:

- `AUTO_GENERATE`: the deployer generates a 32-byte key once and stores it in `.norca-deployer/gossip.key`. If this file is lost and the servers have a key, `apply` stops (see [Lost state](how-apply-works.md#lost-state)). If a master key exists, the file is encrypted. Every plan in the same directory uses the same key. A plan in a directory of its own has a key of its own, which we recommend for each region ([Multi-region](multi-region.md)).
- A base64 key of 16, 24 or 32 bytes, or an `!enc:v1:...` secret.
- An empty value: no gossip encryption.

The deployer writes the key to the server block (`encrypt`).

## ACLs

With `security.acl.enabled: true`, the agents run with ACLs.

With `auto_bootstrap: true`, the first `apply` runs `norca acl bootstrap` on the first server and stores the management token in `security.acl.management_token_output`. The default is `.norca-deployer/management-token-<region>`, with the region of the plan. `norca-deployer secret show-token` prints the token, also if the file is encrypted. Later runs read the stored token. The post-cluster tasks (policies, namespaces, secrets, the Rigger stack, GitOps) run with it.

The bootstrap uses a secret that the deployer chose and kept before it (`<token file>.pending`). So if the token could not be stored after the bootstrap, for example because of a full disk or a killed run, the next run stores it, after the cluster accepts it.

### The stored management token

The deployer never sets the stored token aside and never replaces it. Each run asks the cluster whether it accepts the token. Only the answer that the token is not found or expired counts as a refusal. If the cluster cannot answer, the run stops after `upgrade.health_timeout` seconds instead.

If the ACLs of the cluster were never bootstrapped (the nodes were set up anew) and the plan has `auto_bootstrap: true`, the deployer bootstraps the cluster with the stored token, so the token stays the same.

If the cluster was bootstrapped with another token, the run stops. Put the management token of the cluster into the file (see "State of an earlier cluster" in [How apply works](how-apply-works.md)).

If the cluster was bootstrapped earlier but the token file is missing, `apply` cannot bootstrap a second time. It warns and skips the tasks that need the token: the link CA of region links, the autopilot configuration, ACL policies, node pools, namespaces, secrets, node scaling Variables, the Rigger stack, GitOps bindings and the workbook.

## Secrets in the plan

### The master key

The master key is a 256-bit AES key. Write it as 64 hex digits, as `secret create-key` does, or as the base64 of its 32 bytes. The deployer refuses 32 hex digits (a 128-bit key).

Earlier versions took a key of 32 hex digits, for example from `openssl rand -hex 16`, as its 32 characters. To keep decrypting what such a key encrypted, give the base64 of those characters instead, which is the same key: `printf '%s' "$KEY" | base64` (PowerShell: `[Convert]::ToBase64String([Text.Encoding]::ASCII.GetBytes($KEY))`).

The deployer looks for the master key in this order:

1. `--secret-key`
2. `NORCA_DEPLOYER_SECRET_KEY`
3. `--secret-key-file`
4. `.norca-deployer.key` in the current directory (created by `secret create-key`)

The first of these that is set is the key. If the deployer cannot read it, or if it is not a key, the command stops with an error. It does not try the next source, and it does not run without a key. Only if none of the four is set, the commands run without a master key.

### Encrypted values

`norca-deployer secret encrypt '<value>'` prints an `"!enc:v1:aes-gcm:..."` value (AES-256-GCM) in double quotes.

In YAML, the value must stay in quotes. Without quotes, `!enc:...` is a YAML tag, and YAML reads it as an empty value. The same is true for `!generate:...`, `!nkey-seed:...` and `!file:...`. So the deployer refuses such a value and names the path of its key.

These keys accept encrypted values:

- `connection.ssh_password`, `ssh_key_passphrase`, `ssh_private_key`, `become_password`
- `inventory.bastions[].ssh_password`, `ssh_key_passphrase`, `ssh_private_key`
- `host_packages.apt.repositories[].auth.password`
- `programs[].auth.password`
- `scripts[].env` values
- `security.gossip_encryption_key`
- `backup.destination.auth.access_key`, `secret_key`, `session_token`
- `host_packages.dnf.repositories[].auth.password`
- The items of `secrets.bootstrap[]`
- The secrets and the `values` of the GitOps bindings, and the `url` of a notification

If the deployer cannot decrypt an encrypted value, that is an error. It never sends the encrypted value as it is.

### Encrypted files

The secret files that the plan names can be encrypted as a whole. Examples are `backup.signing.key_file`, the AWS credentials file of `backup.destination.auth`, `consul.token_file`, `driver_options.docker.auth.config_file` and the keys of the [admission webhooks](configuration.md#admission).

`secret encrypt --file` prints the encrypted content of a file without quotes and without other text, so it can go straight into a file. The command does not delete the plain file:

```bash
norca-deployer secret encrypt --file webhook-key.pem > keys/webhook-key.pem.enc
```

In Windows PowerShell 5.1, write `... | Set-Content -Encoding ascii keys/webhook-key.pem.enc`, because its `>` writes UTF-16.

For a value that matters, prefer a file. A value on the command line stays in the history of the shell, and other users of the machine can see it in the list of processes. The errors of `secret encrypt` never repeat the value that they were given.

### The secrets of the deployer

If there is a master key, the deployer also stores its own secrets encrypted:

- The gossip key.
- The management token, and the bootstrap secret that it keeps before the token.
- The list of installed nodes.
- The generated values and NKey seeds.
- The key of the generated CA, and during a [rotation](ca-rotation.md) the key of the next one.
- The key of the generated [libvirt CA](#the-libvirt-ca-per-region).
- The key of the link root of region links.

The deployer never sends the key of a CA of the cluster to a machine of `security.pki.ca_copies`. A client in this list gets [the key of its own certificate](ca-rotation.md#clients-in-the-list). Only a machine with `cli: true` gets [the key of `certs/cli.pem`](ca-rotation.md#the-certificate-of-the-operator), which opens the HTTP API as an operator.

If a master key appears later, the next `apply` encrypts the secrets that are still in plain text in place, and it reports each as "encrypted with the master key". Commands that change nothing, such as `plan`, leave them as they are.

The deployer reads the files that you name in the plan (`security.pki.ca_key_path`, `consul.token_file`) and never rewrites them. If they are encrypted, it decrypts what it reads.

## SSH logins

The deployer logs in to the nodes with a private key, with a key in an SSH agent, with a user certificate or with a password. `connection` [has the keys for it](configuration.md#connection). The logins differ in what the machine of the operator holds:

| Login | What the deployer can read | When it ends |
| --- | --- | --- |
| Password, or a private key without the agent | The secret itself, from the plan or from a file | When somebody removes it from each node |
| Key in an SSH agent | Only its signatures. The agent, or a hardware token behind it, keeps the key | When somebody removes the public key from each node |
| User certificate of an SSH CA | The private key and the certificate, or only the certificate with an agent | By itself, when the certificate ends |

- The deployer does not pass the agent on to a node or a bastion. So these machines cannot use the agent of the operator.
- In its errors and warnings, the deployer names the path, the time and the principals of a certificate and the fingerprint of a key. It never prints a key, a passphrase or a password.
- The list of installed nodes keeps `ssh_agent` and `ssh_certificate_path` for a later removal, like the other keys of `connection`. They are no secrets.
- The end of a certificate does not close a connection that is open.

## SSH host keys

`connection.host_key_checking` sets how the deployer checks the host key of a node:

| Mode | Behavior |
| --- | --- |
| `tofu` (default) | The deployer stores the key that it sees on the first connection in `.norca-deployer/known_hosts`. A changed key is an error |
| `strict` | The key must already be in `known_hosts_file` or in `.norca-deployer/known_hosts`. So the keys that `tofu` recorded earlier stay trusted |
| `off` | No check. Use it only in a lab |

If the known hosts files have keys of the node, the deployer asks the node only for those key types. So a file with only the `ssh-ed25519` line of the node (from `ssh-keyscan -t ed25519` or a first OpenSSH login) works, although the node also has an ECDSA key. The deployer refuses a key marked `@revoked` as revoked.

### Host keys behind a bastion

The deployer can reach a node through a [bastion](configuration.md#bastions). It then checks two keys: the key of the bastion under the address of the bastion, and the key of the node under `host` and `ssh_port` of the node, whichever way the connection takes. It sends credentials only after the check. The bastion forwards the encrypted connection, so it cannot read what goes to a node. The private keys stay on the machine of the operator.

### Wrong forwarded ports

For nodes with a `forward_port`, use `strict`. A mistyped port leads to another machine, and on the first contact `tofu` trusts the key that it sees.

The deployer finds a part of these mistakes:

- A key that a known hosts file already has for another machine is an error for a node with a `forward_port`, also with `tofu`. A machine has keys of several types. So on the first contact, before it logs in, the deployer connects once for each type that the files have. If it sees a key marked `@revoked` there, it refuses the node too, whatever key the node shows at the login.
- The other order is found too. If a wrong port was contacted first, the deployer refuses the machine behind it when it connects to this machine for the first time under its own address.

The deployer cannot find these mistakes:

- Two ports are swapped from the beginning. The deployer knows neither machine yet.
- The port leads to a machine that no known hosts file has, or whose keys in the files are out of date.
- The files know the other machine only through a `@cert-authority` line.

With `strict` and a `known_hosts_file` that has the keys of the nodes, each of them is an error. This is not so for a key that an earlier run with `tofu` recorded. If you change a plan from `tofu` to `strict`, delete `.norca-deployer/known_hosts` first.

If two addresses do lead to one machine, add its key for the second address to the `known_hosts_file`.

### Two regions with the same addresses

The deployer stores the key of a node under its address, without the name of the bastion. So two regions with the same private addresses [need a directory for each plan](multi-region.md#one-plan-per-region), or a `known_hosts_file` of their own.

## Files

The modes in this list protect the files on Linux and macOS. On Windows they have no effect, and a file takes the rights of its directory. So keep the plan and its state in a directory that only you can open, and use a master key.

- `init` writes the plan with mode 0600. It overwrites an existing file only with `--force`.
- `secret create-key` never overwrites an existing key, because this key decrypts your existing secrets. Do not lose the key. Without it, nobody can read the encrypted CA key and the encrypted link root key.
- `ca_dir` of `security.region_links` has `link-root.pem` (mode 0644, public) and `link-root.key` (mode 0600). If there is a master key, the key file is encrypted with it. During a rotation it also has `link-root-next.pem` and `link-root-next.key` (with the same modes) and `link-rotation.json` (mode 0644). Only a rotation replaces the root. When a master key exists, `apply` encrypts a `link-root.key` or `link-root-next.key` that is in the clear. If such a key was committed to Git, it stays in the history of the repository. Then replace the root with `norca-deployer pki rotate-link-root --immediately`.
- These key files are always plain text (mode 0600), also if there is a master key, because the one who uses them needs the key itself:
  - `certs/<name>-ca-key.pem` of `pki issue-intermediate`.
  - `certs/node-ca-<region>-key.pem` of `pki issue-node-ca`.
  - `certs/client-pool-key.pem` and `certs/cli-key.pem`, the keys of the client certificates that `apply` issues.

### Files on the nodes

- On the nodes, the TLS directory has mode 0700 and keys have mode 0600. The environment files of scripts have mode 0600, and the deployer deletes them after use.
- The files of the admission webhooks are in the TLS directory of the servers: `admission-<name>-ca.pem` and `admission-<name>.pem` (mode 0644), and `admission-<name>-key.pem` (mode 0600). The key that signs the backups is also there, as `backup-signing-key.pem` (mode 0600), and so are the [logins of the backup stores](configuration.md#the-login-of-a-destination), as `backup-credentials` (mode 0600), with `backup-<name>-ca.pem` (mode 0644) for each `ca_file`.
- The [registry credentials](configuration.md#registry-credentials) of the Docker driver are in `docker-auth.json` (mode 0600) on the nodes that run a client.
- On a Windows node, only the Administrators, SYSTEM and the account of the service can open the configuration, the keys, the state and the logs of Norca. The deployer sets these rights before it writes the first secret. The files of the tasks in `data_dir\alloc` stay open to all users of the node. [The rights of the directories](windows.md#the-rights-of-the-directories) also describes what to change on nodes that an earlier version made.

### The programs of the plan on the nodes

The [programs](host-packages-and-scripts.md#programs) of the plan are in `programs_dir` on the nodes. This directory and the files in it belong to root and have mode 0755. On Windows, they belong to the Administrators and SYSTEM, and other users can read and run them.

Every directory above `programs_dir` must be as safe, because whoever can rename one of them can replace a program that a service runs as root. `apply` checks this on the node, with all links resolved, before it uploads a program. On Windows, it also tests the files that are in the directory already.

Every `url` needs a digest. The deployer compares it twice: after the download, and on the node before the program takes its place. The password of a `url` goes only to the host of the `url`, and not to a host to which it redirects. The password is in no log and no error. The query of a `url`, which can have a token, is not shown either.
