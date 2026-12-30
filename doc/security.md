# Security

## TLS and the internal CA

With `security.tls_enabled: true`, HTTP and RPC use mutual TLS.

**CA selection, in this order:**
1. `security.pki.ca_cert_path` and `ca_key_path` (your own CA), always both: one without the other is a validation error. If they cannot be loaded, `apply` fails rather than create a second CA (when only the key file is missing, see "The CA key at rest" below).
2. `certs/norca-ca.pem` from an earlier `apply`.
3. A new CA, valid for 10 years, written to `certs/` (key mode 0600).

**The CA key at rest.** The key of a CA the deployer generated is stored **encrypted with the master key** (see [Secrets in the plan](#secrets-in-the-plan)) when one exists, as the gossip key and the management token are. Without a master key it is stored in plain text and `apply` warns; a master key that appears later encrypts the existing key in place on the next `apply`, and the CA stays the same. A key file you name in `security.pki.ca_key_path` is yours and is never rewritten (an encrypted one is decrypted with the master key). An encrypted key without the master key is an error; no second CA is generated. When the key file is missing, `apply` works with the certificate of the CA while no certificate is due, and warns. When one must be issued (for a new node, for other names, or because one ends soon), it stops before the first change on a node and names what needs it and why. It also stops there when it cannot read a certificate on a node, because it cannot tell then whether a new one is needed.

**Node certificates:**

| Role | Common name | DNS SANs | IP SANs |
| --- | --- | --- | --- |
| Server | `server.<region>.norca` | `server.<region>.norca` (and `client.<region>.norca` on a master that runs a client), `*.server.<region>.norca`, `*.<region>.norca`, `localhost`, `*.norca.internal`, `pki.server_additional_dns_sans` | `host`, the [address in the cluster](networking-and-tuning.md#the-address-of-a-node), `127.0.0.1`, `pki.server_additional_ip_sans` |
| Client | `client.<region>.norca` | `client.<region>.norca`, `*.client.<region>.norca`, `localhost` | `127.0.0.1` |

A master that also runs a client (a master with `client_settings`) has one certificate for both, so its server certificate carries the name `client.<region>.norca` as well. The listener of the direct migration of allocation data between the clients (`network.ports.alloc_migrate`) accepts only a peer certificate with that name, and the `*.<region>.norca` name does not count. A server-only master does not carry it. A certificate issued before this is issued again by the next `apply`, and the agent restarts.

Node certificates are valid for 3 years, and never beyond the end of the CA that signs them. The deployer has no CA rotation: when the CA has less than 180 days left, `apply` warns.

Norca checks the role names, not the peer IP addresses (`verify_server_hostname`, on unless the plan sets it to `false`): a Raft connection or a server RPC needs `server.<region>.norca`, a client RPC `client.<region>.norca`. A client certificate is therefore independent of the node address, and it cannot act as a server's. With `verify_server_hostname: false` only the CA is checked: any certificate of the cluster CA, a client's or the worker pool certificate too, is taken for a server's by the agents that connect to it, and is accepted for Raft and the server RPCs. With `pki.generate_worker_pool_cert: true`, `certs/client-pool.pem` is issued once for clients that join outside the deployer.

An existing certificate on a node is kept while it is signed by the CA, carries the expected names (and exactly the expected SPIFFE ID) and is valid for more than 30 days (or, near the end of the CA, until the CA ends: a new certificate could not live longer). Otherwise it is re-issued and the agent restarts.

**HTTP client certificates:** `security.verify_https_client: true` makes the HTTP API require a client certificate. The deployer then issues `certs/cli.pem` for operators.

## SPIFFE IDs

With `security.pki.spiffe.enabled: true` every certificate the deployer issues carries a SPIFFE ID as URI SAN. SPIFFE consumers identify the nodes by it and take the trust domain from the certificate chain.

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

- Every certificate carries at most one SPIFFE ID, as SPIFFE requires. The `/norca/...` paths do not collide with the IDs of Norca workloads (`/ns/<namespace>/job/...`).
- Turning SPIFFE on, or changing the trust domain, re-issues the node certificates; the agents restart one at a time as for any certificate change.
- An existing CA keeps its subject: a CA from before SPIFFE was enabled has no SPIFFE ID. That is fine for a consumer that searches the chain from the leaf up and finds the trust domain in the leaf or intermediate certificate. A CA with a different trust domain is reported as a warning.
- The trust domain must consist of lower case letters, digits, `.`, `-` and `_`; node names and the region must be valid SPIFFE path segments (letters, digits, `.`, `-`, `_`). `validate` checks both.

### Intermediate CA for another PKI

A system that runs a PKI of its own, with a signing CA, can chain it up to the cluster CA with an intermediate:

```sh
norca-deployer pki issue-intermediate -c cluster.yaml --name mesh
```

It writes `certs/mesh-ca.pem`, `certs/mesh-ca-key.pem` (0600) and `certs/mesh-ca-chain.pem` (intermediate and root). The intermediate carries `spiffe://<trust_domain>`, is valid for 5 years (`--years`; refused when it would end after the cluster CA) and allows one more CA level below it (`--max-path-len`, for a signer of the other PKI). An existing intermediate is only replaced with `--force`.

### Node CA for nodes that come up by themselves

An operator that creates nodes (autoscaling) has to give every new node a client certificate, and the key of the cluster CA must stay with the deployer. Issue the operator a limited intermediate CA for one region:

```sh
norca-deployer pki issue-node-ca -c cluster.yaml --region eu
```

It writes `certs/node-ca-eu.pem`, `certs/node-ca-eu-key.pem` (0600) and `certs/node-ca-eu-chain.pem` (node CA and root). The region defaults to `metadata.region`, and an existing node CA is only replaced with `--force`.

The node CA is valid for **180 days** by default (`--days`, or `--years` for whole years, not both) and never longer than the cluster CA. A short validity is the point: there is no revocation, and a new node CA does not end the validity of an older one (the servers trust the cluster CA, and the old node CA still chains up to it), so the certificates that a stolen key signs stay valid until the node CA itself expires. **Rotate it well before it expires and give the operator the new one.**

The node CA signs leaf certificates only (path length 0), for server and client authentication, and **name constraints** limit what it can sign to what a node certificate carries: the DNS names `client.<region>.norca` (and subdomains) and `localhost`, the address `127.0.0.1`, and with SPIFFE the URIs of the trust domain (without SPIFFE, no URI at all). A certificate for a server (`server.<region>.norca`), for another region or with a foreign name, address or trust domain fails verification, so the key of a node CA cannot be used to join the Raft cluster or to impersonate a server. **It can still make client certificates of its region, so keep the key where only the operator can read it.**

An agent presents the chain it loads from its certificate file: the file of a node signed by a node CA holds the **leaf followed by the node CA**, and without the node CA the servers cannot verify it. The agents keep the cluster CA as their only trusted CA; nothing changes on the servers. After a renewal, send the agent a SIGHUP: it reloads the certificate without a restart and keeps its connections.

### Shutting out a node CA

When the key of a node CA is lost, list its certificate on the servers: a client whose chain has a
certificate with its public key is refused, also a node CA issued again with the same key.

```yaml
security:
  pki:
    distrusted_ca_files: [certs/node-ca-eu.pem]
```

`apply` joins the files into `distrusted-ca.pem` in the TLS directory of every server and sets
`distrusted_ca_file` in their `tls` block; the servers restart, which closes the connections of the
nodes of that CA. Each file must hold at least one certificate. Then issue a new node CA (`--force`)
for the operator and replace the certificates of the nodes that stay. Remove the entry once the
listed CA has expired.

## The libvirt CA per region

With `libvirt.migration` the VM hosts of a region get certificates of **a CA of their own**, not of the cluster CA or a node CA: libvirt trusts every certificate its CA signs, so a certificate that opens the cluster must never open a libvirt connection. The first `apply` with migration on makes `certs/libvirt-ca-<region>.pem` and `certs/libvirt-ca-<region>-key.pem` (`<region>` is `metadata.region`), valid for 10 years; `apply` warns when less than 180 days are left, and the deployer has no rotation for it.

- **The key at rest** is stored encrypted with the master key when there is one, as the cluster CA key is, with mode 0600. `libvirt.migration.ca_cert_path` and `ca_key_path` name a CA of your own instead; the deployer never rewrites those files.
- **A VM host trusts only the VM hosts of its own region:** its certificates carry `OU=libvirt-<region>` and `O=<metadata.name>`, and `tls_allowed_dn_list` accepts only that. There is no migration across regions or plans.
- **When the local state is lost** (the `certs/` directory is gone and the hosts still trust the old CA), `apply` refuses before it changes anything and says how to go on, instead of giving some hosts a new CA.
- **On the hosts** the CA is `/etc/pki/CA/cacert.pem` and `/etc/pki/qemu/ca-cert.pem`; the host keys are in `/etc/pki/libvirt/private` (root only) and `/etc/pki/qemu` (root and the group of the QEMU user, so a QEMU process can read the key of its host: that is why the CA is separate).

See [libvirt on the hosts](libvirt.md#the-libvirt-ca).

## The link root of region links

With `security.region_links` (see [Region links](multi-region.md#region-links)) the regions share one **link root**, which signs the link intermediate of each region. Its key is **the one secret to keep safe** for region links: whoever has it can make an intermediate for any region, and so speak for that region on its links. It never enters a cluster: the deployer signs on the machine it runs on.

- **Where it lives.** With `ca: AUTO_GENERATE` the root is `<ca_dir>/link-root.pem` and its key `<ca_dir>/link-root.key`, in the directory that the plans of every region share; during a rotation the next root is `<ca_dir>/link-root-next.pem` and `.key`, kept the same way. `ca: "<certificate>,<key>"` names the files of a root kept elsewhere.
- **The key at rest** is written **encrypted with the master key** when there is one, in the `!enc:` form of the other secrets of the deployer, with mode 0600. `ca_dir` can then be committed to the plan repository and used by every machine or CI runner that has the master key, and only by those. Without a master key the key is written in the clear, and `apply` and `gitops run` warn at every run, `gitops daemon` once while it stays so; a master key that appears later encrypts it in place on the next `apply` (`gitops run` and `gitops daemon` never rewrite it). A key named by `ca: "<certificate>,<key>"` is yours and is never rewritten; an encrypted one is decrypted with the master key.
- **One master key for all regions.** Every plan that shares `ca_dir` must use the same master key: the same `--secret-key`, `NORCA_DEPLOYER_SECRET_KEY` or `--secret-key-file`, or a copy of the same `.norca-deployer.key` in the directory each plan is applied from (it is read from the current directory, so `secret create-key` run once per region gives each region a key of its own). A run with another master key stops with an error that says so, and an `apply` that encrypts a key found in the clear warns that every other plan sharing `ca_dir` needs its master key from then on.
- **When it is read.** The certificate is read on every run, to compare its fingerprint with the root of the region. `apply` also reads the key on every run and checks that it is the key of the certificate, so a missing or another master key stops it at once, not two years later when the intermediate is due. `gitops run` and `gitops daemon` read the key only to sign an intermediate (the first one of a region, and each renewal), so they need the master key only for those.
- **Never a stray root.** A region that already has an intermediate keeps its root, and nothing is changed: when `ca_dir` holds no root the step stops with an error that names the fingerprint of the region's root and the directory, and when it holds another root that no rotation of `ca_dir` led to, with both fingerprints and the directory. A region whose intermediate the servers dropped because its key was lost (`norca mtls link-ca request -force`) still has its root: the step refuses the same way, and with the root of the region it installs a new intermediate.
- **Rotation.** An `AUTO_GENERATE` root is rotated in two steps when a third of its lifetime is left, or at once with `pki rotate-link-root --immediately` when its key may be known to someone else: see [Rotating the link root](multi-region.md#rotating-the-link-root). The key of the old root is deleted at the switch. A one-step rotation cuts the links between the regions that moved and those that have not until every region is applied.

## Workload mTLS and the keyring of the servers

Two security blocks of the servers are sections of the plan, written into `norca.hcl` of every server:

- **[`mtls`](configuration.md#mtls)**: the CA of native mTLS, which the leader runs. Its trust domain (`<region>.norca`) is not `pki.spiffe.trust_domain`, which goes into the agent certificates the deployer issues, nor `<region>.link`, the trust domain of region links. `leaf_cert_ttl` sets the lifetime of the workload certificates; the link certificates take it too but last at most 24 hours. Region links need the CA: `mtls.enabled: false` with `security.region_links` is an error.
- **[`keyring`](configuration.md#keyring)**: the seal of the keyring. The deployer never holds or enters unseal shares, and its master key is not part of the seal. With `seal: shares` each server that `apply` starts or restarts is sealed until its share holders unseal it.

The files of [admission webhooks](configuration.md#admission) (a CA bundle, a client certificate and its key) are read on the machine of the deployer, the key decrypted with the master key when it is encrypted, and uploaded into the TLS directory of every server. So is the private key that [signs the backups](configuration.md#signed-backups). The [registry credentials](configuration.md#registry-credentials) of the Docker driver go to the nodes that run a client in the same way.

## Gossip encryption

`security.gossip_encryption_key` accepts:

- `AUTO_GENERATE`: a 32-byte key is generated once and stored in `.norca-deployer/gossip.key` (encrypted when a master key exists). Every plan in the same directory uses the same key; a plan in a directory of its own has a key of its own, as each region should ([Multi-region](multi-region.md)).
- A base64 key of 16, 24 or 32 bytes, or an `!enc:v1:...` secret.
- Empty: no gossip encryption.

The key is written to the server block (`encrypt`).

## ACLs

With `security.acl.enabled: true` the agents run with ACLs. With `auto_bootstrap: true`, the first `apply` runs `norca acl bootstrap` on the first server and stores the management token in `security.acl.management_token_output` (default `.norca-deployer/management-token-<region>`, with the region of the plan). `norca-deployer secret show-token` prints it, also if the file is encrypted. The bootstrap uses a secret the deployer chose and kept before it (`<token file>.pending`), so a token that could not be stored after the bootstrap (a full disk, a killed run) is stored by the next run, once the cluster accepts it. Later runs read the stored token; the post-cluster tasks (policies, namespaces, secrets, the Rigger stack, GitOps) run with it.

The stored token is never set aside or replaced. Each run asks the cluster whether it accepts it; only the answer "ACL token not found" counts as a refusal, and a cluster that cannot answer stops the run after `upgrade.health_timeout` seconds instead. With `auto_bootstrap: true`, a cluster whose ACLs were never bootstrapped (the nodes were set up anew) is bootstrapped with the stored token, so the token stays the same. A cluster bootstrapped with another token stops the run: put its management token into the file (see "State of an earlier cluster" in [How apply works](how-apply-works.md)).

If the cluster was bootstrapped earlier but the token file is missing, `apply` warns and skips the tasks that need the token (the link CA of region links, ACL policies, node pools, namespaces, secrets, node scaling Variables, the Rigger stack, GitOps bindings); it cannot bootstrap a second time.

## Secrets in the plan

The master key is a 256-bit AES key, written as 64 hex digits (as `secret create-key` writes it) or as the base64 of its 32 bytes; 32 hex digits (a 128-bit key) are refused. Earlier versions took a key of 32 hex digits (for example from `openssl rand -hex 16`) as its 32 characters; to keep decrypting what such a key encrypted, give the base64 of those characters instead, which is the same key: `printf '%s' "$KEY" | base64` (PowerShell: `[Convert]::ToBase64String([Text.Encoding]::ASCII.GetBytes($KEY))`). It is looked up in this order:

1. `--secret-key`
2. `NORCA_DEPLOYER_SECRET_KEY`
3. `--secret-key-file`
4. `.norca-deployer.key` in the current directory (created by `secret create-key`)

The first of these that is set is the key. When it cannot be read or is not a key, the command stops with an error; it neither tries the next source nor runs without a key. Only when none of the four is set do the commands run without a master key.

`norca-deployer secret encrypt '<value>'` prints an `"!enc:v1:aes-gcm:..."` value (AES-256-GCM) in double quotes. In YAML the value must stay quoted: unquoted, `!enc:...` (like `!generate:...`, `!nkey-seed:...` and `!file:...`) is a YAML tag, which YAML reads as an empty value, so the deployer refuses such a value with the path of its key. These fields accept encrypted values:

- `connection.ssh_password`, `ssh_key_passphrase`, `ssh_private_key`, `become_password`
- `inventory.bastions[].ssh_password`, `ssh_key_passphrase`, `ssh_private_key`
- `host_packages.apt.repositories[].auth.password`
- `programs[].auth.password`
- `scripts[].env` values
- `security.gossip_encryption_key`

The secret files that the plan names (such as `backup.signing.key_file`, `consul.token_file`, `driver_options.docker.auth.config_file` and the keys of the [admission webhooks](configuration.md#admission)) may be encrypted as a whole. `secret encrypt --file` prints the encrypted content of a file without quotes and without other text, so it can go straight into a file; the plain file is not removed:

```bash
norca-deployer secret encrypt --file webhook-key.pem > keys/webhook-key.pem.enc
```

In Windows PowerShell 5.1 write `... | Set-Content -Encoding ascii keys/webhook-key.pem.enc`, since its `>` writes UTF-16. A value on the command line stays in the history of the shell, and other users of the machine can see it in the list of processes, so prefer a file for what matters. The errors of `secret encrypt` never repeat the value they were given.

An encrypted value that cannot be decrypted is an error; it is never sent as is. With a master key, the deployer's own secrets are also stored encrypted: the gossip key, the management token (and the bootstrap secret kept before it), the installed nodes, the generated values and NKey seeds, the key of the generated CA, and the key of the link root of region links. A master key that appears later encrypts the ones still in plain text in place on the next `apply` (each is reported as "encrypted with the master key"); commands that change nothing, such as `plan`, leave them as they are. Files you name in the plan (`security.pki.ca_key_path`, `consul.token_file`) are read, and decrypted when encrypted, but never rewritten.

## SSH logins

The deployer logs in to the nodes with a private key, with a key in an SSH agent, with a user certificate or with a password. `connection` [has the keys for it](configuration.md#connection). They differ in what the operator machine holds:

| Login | What the deployer can read | When it ends |
| --- | --- | --- |
| Password, or a private key without the agent | The secret itself, from the plan or from a file | When somebody removes it from each node |
| Key in an SSH agent | Only its signatures. The agent, or a hardware token behind it, keeps the key | When somebody removes the public key from each node |
| User certificate of an SSH CA | The private key and the certificate, or only the certificate with an agent | By itself, when the certificate ends |

- The deployer does not pass the agent on to a node or a bastion. So a machine cannot use the agent of the operator.
- The deployer names in its errors and warnings the path, the time and the principals of a certificate and the fingerprint of a key. It never prints a key, a passphrase or a password.
- The list of installed nodes keeps `ssh_agent` and `ssh_certificate_path` for a later removal, like the other keys of `connection`. They are no secrets.
- The end of a certificate does not close a connection that is open.

## SSH host keys

`connection.host_key_checking`:

| Mode | Behavior |
| --- | --- |
| `tofu` (default) | The key seen on the first connection is stored in `.norca-deployer/known_hosts`; a changed key is an error |
| `strict` | The key must already be in `known_hosts_file` |
| `off` | No check (lab use only) |

When the known hosts files have keys of the node, the deployer asks the node only for those key types, so a file with only the node's `ssh-ed25519` line (from `ssh-keyscan -t ed25519` or a first OpenSSH login) works although the node also has an ECDSA key. A key marked `@revoked` is refused as revoked.

### Host keys behind a bastion

The deployer can reach a node through a [bastion](configuration.md#bastions). It then checks two keys: that of the bastion under the address of the bastion, and that of the node under `host` and `ssh_port` of the node, whichever way the connection takes. Credentials are sent only after the check. The bastion forwards the encrypted connection, so it cannot read what goes to a node. The private keys stay on the operator machine.

**Use `strict` for nodes with a `forward_port`.** A mistyped port leads to another machine, and on the first contact `tofu` trusts the key it sees. The deployer finds a part of these mistakes: a key that a known hosts file already has for another machine is an error for such a node, also with `tofu`. A machine has keys of several types, so on the first contact the deployer connects once for each type that the files have, before it logs in. A key marked `@revoked` that it sees there refuses the node too, whatever key the node shows at the login. The other order is found too: if a wrong port was contacted first, the machine that it leads to is refused when the deployer connects to it for the first time under its own address.

The deployer cannot find these mistakes:

- Two ports are swapped from the beginning. The deployer knows neither machine yet.
- The port leads to a machine that no known hosts file has, or whose keys in the files are out of date.
- The files know the other machine only through a `@cert-authority` line.

With `strict` and a `known_hosts_file` that has the keys of the nodes, each of them is an error.

If two addresses do lead to one machine, add its key for the second address to the `known_hosts_file`.

The key of a node is stored under its address, without the name of the bastion. So two regions with the same private addresses [need a directory for each plan](multi-region.md#one-plan-per-region), or a `known_hosts_file` of their own.

## Files

- `init` writes the plan with mode 0600 and overwrites an existing file only with `--force`.
- `secret create-key` never overwrites an existing key: the key decrypts your existing secrets. **Do not lose it: with it gone, the encrypted CA key and the encrypted link root key cannot be read.**
- `ca_dir` of `security.region_links`: `link-root.pem` (mode 0644, public) and `link-root.key` (mode 0600, encrypted with the master key when there is one), and during a rotation `link-root-next.pem`, `link-root-next.key` (the same modes) and `link-rotation.json` (mode 0644). The root is replaced only by a rotation; a key in the clear is rewritten, encrypted, once a master key exists.
- The key files of `pki issue-intermediate` and `pki issue-node-ca` (`certs/*-ca-key.pem`, mode 0600) are plain text: the operator or the PKI that uses them needs the key itself.
- The [programs](host-packages-and-scripts.md#programs) of the plan are in `programs_dir` on the nodes, which root owns with mode 0755 like the files in it (on Windows the Administrators and SYSTEM, and other users can read and run). Every directory above it must be as safe, since who can rename one of them can replace a program that a service runs as root. `apply` checks that on the node, with all links resolved, before it uploads a program. On Windows it also tests the files that are in the directory already. A digest is required for every `url` and is compared twice: after the download, and on the node before the program takes its place. The password of a `url` goes only to its host, not to a host that it redirects to, and is in no log and no error; the query of a `url`, which can have a token, is not shown either.
- On a Windows node, only the Administrators, SYSTEM and the account of the service can open the configuration, the keys, the state and the logs of Norca. The deployer sets these rights before it writes the first secret. The files of the tasks in `data_dir\alloc` stay open to all users of the node. See [the rights of the directories](windows.md#the-rights-of-the-directories), also for what to change on nodes that an earlier version made.
- On the nodes, the TLS directory is 0700, keys are 0600, and script environment files are 0600 and deleted after use. The files of the admission webhooks are in the TLS directory of the servers: `admission-<name>-ca.pem` and `admission-<name>.pem` (0644), `admission-<name>-key.pem` (0600). The key that signs the backups is `backup-signing-key.pem` (0600) there, and the [registry credentials](configuration.md#registry-credentials) of the Docker driver are `docker-auth.json` (0600) on the nodes that run a client.
