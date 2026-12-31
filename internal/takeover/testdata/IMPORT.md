# Import of the region eu

`norca-deployer import` read this cluster and changed nothing. The plan is `cluster.hcl`, with its nodes in `inventory/eu/`. The secrets in `certs/` and `.norca-deployer/` are encrypted with your master key. Keep that key, and make a backup of this directory.

## What to do now

1. Read this file. Put what you want to keep into the plan.
2. In this directory and with the same master key, run `norca-deployer plan -c cluster.hcl` until it shows only what you expect. It changes nothing.
3. Take over one node first: `norca-deployer apply -c cluster.hcl --limit c1`.
4. When this node is healthy, run `norca-deployer apply -c cluster.hcl`.

## What cannot be done

- 1 node was not read, and so not in the plan: c2. The reasons are in `inventory/eu/clients.hcl`. Repair them and import the cluster again. If you take the `#` away there instead, an apply gives them only the settings that you write.
- The cluster has ACLs, and no token was given. An apply skips the steps that need one.
- A new node gets no CNI plugins, because the plan has `cni.install = false`. With `true`, an apply installs the plugins of the plan on all nodes.

## What an apply would change

The nodes were not compared with the plan, or not all of them. The reason is:

```text
c3 did not answer
```

This is the output of `plan` at the end of the import. Read each line of it before the first apply. If the deployer set up this cluster, there are few differences. If somebody set it up by hand, there are many: a new unit file, another `norca.hcl`, new certificates, new directories, and other rights on the old ones. Each agent whose files change restarts.

```text
c1: 1 change
```

## Secrets that are not in the plan

An import writes no secret into a file that people read. Some of these only have a name like one. An apply removes them from the nodes. If a node needs one that has a place in the plan, write it there before the first apply. What needs one without a place stops working then.

- `client.token` = a value is there, which this file does not show (`C:\norca\more.hcl`, line 3) on c3. Its place in the plan is `client_settings.extra`, in clear text
- `new_key` = a value is there, which this file does not show (`C:\norca\more.hcl`, line 5) on c3. The plan has no key for it

## Settings in extra

The plan has no key for these settings, so they are in `extra` as they are. An apply keeps them.

- `server.event_buffer_size` = `5` (`/etc/norca.d/norca.hcl`, line 116) on s2
- `client.gc_interval` = `2m` (`/etc/norca.d/norca.hcl`, line 145) on s3, c1, c3
- `client.odd` = `` a `b` `` (`C:\norca\more.hcl`, line 2) on c3

## What was in the lost state

- The link root of the region links. This region has a link CA that it signed. Without the root nobody can renew that link CA, and no region can be added. If you have the root, name it in `security.region_links.ca`.
- The libvirt CA, if VM hosts of this cluster migrate machines over TLS. Without it an apply with `libvirt.migration` makes a new one.
- The secrets that `!generate:` and `!nkey-seed:` made. The cluster still has them as secrets or Variables, but a new apply of such a section makes other ones.

## The objects of the cluster

- Namespaces, ACL policies, node pools, Variables and jobs are not in the plan, and an apply does not change them. `norca-deployer workbook import` writes them as the files of a workbook.
- An apply creates the namespace `norca-system` if it is not there.

## Releases of Rigger

A release belongs to what installed it, and its source is not in the cluster. The plan has no `rigger` section. These releases are there:

- `shop` in the namespace `apps`: its owner is norca-gitops
- `db` in the namespace `apps`: nobody owns it

## GitOps bindings

The bindings of a GitOps daemon are in the plan of that daemon, and nobody can read them from the cluster. They have these status Variables. Bindings of `norca-gitops` are objects of the cluster and go on working.

- `gitops/shop`

## Node scaling

Node scaling made 7 machines: web-a, web-b, web-c, web-d, web-e and 2 more. They are not in the plan, and an apply leaves them alone.

`cluster.hcl` has the section `node_scaling` as a comment. It has the values that the cluster knows. The settings of the machines are in the item `agent_config` of the bootstrap Variable, and this section needs them in `node_scaling.client`. It needs a node CA in `certs/` too, which `norca-deployer pki issue-node-ca` makes. Until then the Variable stays as it is.

## What nobody looked at

- libvirt on the hosts and the VM driver of Norca: the sections `libvirt` and `vm` of a plan
- programs that are no part of Norca: `programs`
- the rights on the directories of Windows nodes, which an apply sets
- certificates that are on no agent, for example those of the operators and of monitoring: `security.pki`
- machines that have a copy of the CA and are no node, such as monitoring and the computers of the operators. The cluster does not know them. Write them into `security.pki.ca_copies`, and `norca-deployer pki send-ca` gives them a new CA of the cluster
- packages, scripts, kernel settings, firewall rules and `/etc/hosts`: `host_packages`, `scripts`, `tuning`, `hosts`

## Notes

- the servers disagree about something
