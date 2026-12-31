# File Systems on Disks

<!-- description: The storage block makes a file system on an empty disk of a Linux node and mounts it. It never formats a disk that has something on it, and no option changes that. The page describes the keys, what counts as an empty disk, what plan and status show, how to take over a file system, and what to do when an apply refuses a disk. -->

The `storage` block of the plan makes a file system on an empty disk of a Linux node, and mounts it. So the data of the agent, of host volumes or of virtual machines is on a disk of its own.

The deployer formats a disk only if it is empty. If anything is on the disk, or if the deployer cannot find out what is on it, the `apply` stops before it changes anything on any node. There is no option that forces a format.

## The block

This plan puts the data directory of a server and the images of the VM hosts on disks of their own:

```yaml
storage:
  - name: norca-data
    hosts: [server-01]
    device: /dev/disk/by-id/nvme-Example_SSD_1TB_S4EV0001
    mount: /srv/norca
  - name: vms
    hosts: [vm-01, vm-02]
    filesystem: xfs
    mount: /srv/vms

inventory:
  masters:
    - host: 10.8.0.10
      hostname: server-01
      path_overrides:
        data_dir: /srv/norca/data       # in the mounted file system
  clients:
    - host: 10.8.0.21
      hostname: vm-01
      storage_devices:                  # the disk of this node for the entry "vms"
        vms: /dev/disk/by-id/ata-Example_SSD_2TB_A100
    - host: 10.8.0.22
      hostname: vm-02
      storage_devices:
        vms: /dev/disk/by-id/ata-Example_SSD_2TB_A101
```

In HCL, an entry is a block with its name:

```hcl
storage "vms" {
  hosts      = ["vm-01", "vm-02"]
  filesystem = "xfs"
  mount      = "/srv/vms"
}
```

| Key | Default | Description |
| --- | --- | --- |
| `name` | | Name of the entry. The records of the deployer know the file system by this name. It must be unique |
| `hosts` | all nodes | The nodes that the entry selects, by `host` or `hostname`. All of them must be Linux nodes |
| `node_pools` | | Node pools. The entry selects the nodes that are in `hosts` or in one of these pools, without the Windows nodes of the pools. See [Select nodes by their pool](node-labels-and-pools.md#select-nodes-by-their-pool) |
| `device` | | The disk, as a link in `/dev/disk/by-id/`. `storage_devices` of a node counts before it |
| `filesystem` | `xfs` | `xfs` or `ext4` |
| `mount` | | The directory where the file system is mounted |
| `adopt` | `false` | Take over a file system that is on the disk already, see [Take over a file system](#take-over-a-file-system) |

A key that is not in this table is an error.

With many machines, select them by their node pool. This entry is for all Linux nodes of the pool `kvm`:

```yaml
storage:
  - name: vms
    node_pools: [kvm]
    mount: /srv/vms
```

A machine that you add to the pool later gets the file system with the next `apply`, if its disk is empty. If a node leaves the pool, its file system stays mounted, as it does when you take a node out of `hosts`.

### The disk

The plan names a disk by its identity, because a name such as `/dev/sdb` can belong to another disk after a restart. This command shows the names on a node:

```sh
ls -l /dev/disk/by-id/
```

The deployer takes a whole disk or a logical volume of LVM. For a logical volume, use the link that begins with `dm-uuid-LVM-`. Only udev makes this link: on Alpine, a node with `mdev` has none, so use a whole disk there or change the node to `eudev`. The deployer refuses a partition, a RAID and a path in `/dev/disk/by-path/`, which names a slot.

If each node has a disk of its own, which is usual, write it in `storage_devices` of the node. This also works in the files of an [inventory directory](inventory.md), but not in its `defaults`.

### The directory

`mount` must be an absolute path without a link in it. It cannot be a directory of the system, such as `/usr` or `/var/lib`, but it can be a directory of your own below `/var/lib`.

If the directory exists on the node, it must be empty, because a mount hides what is in it.

The deployer mounts the file systems before it makes the directories of Norca. So `data_dir` of a new node can be in the mounted directory.

> [!IMPORTANT]
> The deployer does not move the data of an agent. If the agent of an installed node already has its data in the directory, the `apply` stops. [Decommission the node](adding-and-removing-nodes.md#removing-a-node) and add it again with the disk.

## What counts as an empty disk

The deployer calls a disk empty only if every one of these checks says so:

- It is a whole disk or a logical volume, it is at least 2 MiB in size (300 MiB for `xfs`), and it can be written.
- It has no partitions.
- Nothing uses it, such as LVM, a RAID or an encrypted volume.
- It is not mounted, also not in a container, and it is not swap space.
- No program has it open, such as a virtual machine that uses the raw disk.
- `blkid` and `wipefs` find no signature on it.
- Its first MiB and its last MiB have only zeros.

A check that does not answer, that takes longer than a minute or that ends with an unknown error counts as "not empty".

Right before the format, one script on the node takes the lock of the disk, does all of these checks again and calls `mkfs.xfs` or `mkfs.ext4` without its option to force. So a disk that another program changed after the first check is not formatted either.

> [!WARNING]
> The deployer does not read the whole disk. It cannot see data without a signature between the first and the last MiB, for example of a program that writes to the raw disk and leaves its beginning empty.

### A disk of two nodes

Two nodes can see the same disk, for example over a storage network. The deployer compares the disks of all nodes by their WWN, or by their serial number if one of the two disks has no WWN. It refuses to format or to take over a disk that a second node sees too. It also refuses a disk that has neither a WWN nor a serial number.

For a node that the run does not read, such as a client that does not answer or a node that `--limit` leaves out, the deployer uses the disks that an earlier `apply` noted. If no `apply` has read the disks of a node yet, or if a node answers but its disks or its record cannot be read, nobody knows the disks of this node:

- An `apply` of all nodes then refuses to format or to take over any disk, and the error names the nodes that it does not know.
- An `apply` with `--limit` formats empty disks, and a warning names the nodes that it does not know. It refuses to take over a file system (`adopt`), because a second node that mounts the file system destroys it.

The deployer knows only the nodes of one plan. It does not notice a disk that a node of another plan or of another region sees too.

Disks of virtual machines can have the same serial number by mistake. Give each of them a serial number of its own.

## What apply does

Before the first change on any node, `apply` reads the disks of all nodes and decides about each entry. If it refuses one, the run stops, and the error names every entry that it refuses.

If a command for the checks or for the format is missing on a node, the deployer installs `util-linux`, `findutils`, `xfsprogs` or `e2fsprogs`. It then reads the disks again and decides. The packages come from the repositories that the node has at this moment, because `host_packages` sets up its repositories later.

Then `apply` does this on each node, before all other changes of the node:

1. It chooses the UUID of the file system and writes it into its two records. One is in the [list of installed nodes](adding-and-removing-nodes.md#the-list-of-installed-nodes), and the other is `/var/lib/norca-deployer/storage` on the node. If another `apply` changed the record on the node since this one read it, this one stops and does not touch the disk. Apply again then.
2. It formats the disk.
3. It locks the directory below the mount with the mode 0000 and the immutable flag (`chattr +i`), so nobody can fill the disk of the system by mistake while the file system is not mounted.
4. It writes a line for the file system into a marked part of `/etc/fstab`. The line has the UUID and the option `nofail`, so the node also starts without the disk.
5. It mounts the file system. With SELinux, it restores the label of the mounted directory.

After a restart of the node, the system mounts the file system before it starts the agent. If the disk is missing, systemd waits for it, by default for 90 seconds, and then starts the agent without it. You can log in to the node during this time.

If an `apply` stops at any of these steps, the next one finds by the records and by the UUID on the disk what is done, and goes on. If it stops in the middle of the format itself, the disk is not empty and does not have the whole file system. The next `apply` then refuses the disk, and [you clean it by hand](#clean-a-disk).

A second `apply` changes nothing. If somebody unmounted the file system, `apply` mounts it again.

If the file system is mounted already, for example one that you mounted by hand, `apply` looks at the directory below the mount too. It uses mounts of its own for this, which no other program sees. If the directory is empty, `apply` locks it. If it has files, or if the node cannot do this, `plan`, `apply` and `status` warn: when the disk is missing one day, programs can write into this directory, and fill the disk of the system.

## What plan and status show

`norca-deployer plan` says what an `apply` will do with each disk, and changes nothing. The line of a format has the word `FORMATS`, and the model, the size and the serial number of the disk:

```text
  vm-01   3 changes
    * storage[vms]: FORMATS /dev/disk/by-id/ata-Example_SSD_2TB_A100 (Example SSD 2TB, 2 TB, serial number A100, now /dev/sdb) as xfs
    ~ /etc/fstab   content differs; the lines of the deployer mount /srv/vms
    * storage[vms]: mounts /dev/disk/by-id/ata-Example_SSD_2TB_A100 at /srv/vms
```

The entries that an `apply` refuses are in the part `An apply stops:`, with the reason. If a command for the checks is missing on the node, `plan` cannot say yet whether the disk is empty. The line then says that the `apply` installs the packages first, and formats the disk only if it is empty.

`norca-deployer status` shows in the line of the node which file systems are mounted, which are not, and what the next `apply` does or refuses.

## Take over a file system

With `adopt: true`, the deployer mounts a file system that is on the disk already and that it did not make. It never formats such a disk. The type of the file system must be the one of `filesystem`, and the deployer does not look at the files on it.

Use `adopt` in these cases:

- The file system was made by hand or by another tool.
- The disk comes from another node, or from a node that was decommissioned.
- Both records of the deployer are lost.

If only the plan is lost, you do not need `adopt`. [`norca-deployer import`](import.md#file-systems-of-the-deployer) reads the records on the nodes and writes the entries into the new plan.

If the file system is mounted at the directory of `mount` already, the deployer keeps it mounted and writes its own line in `/etc/fstab`. If `/etc/fstab` has another line for the same file system or directory, the `apply` stops. Remove that line first.

## Change and remove an entry

| Change in the plan | What happens |
| --- | --- |
| Another `mount` | The `apply` stops while the file system is mounted at the old directory. Stop the programs that use it, unmount it with `umount`, and apply again |
| Another `filesystem` | The `apply` stops, because the deployer never makes a file system again |
| Another `device` for the same disk | Nothing changes, because the UUID of the file system counts |
| Another `name` | The `apply` stops. Give the entry its old name again, or set `adopt: true` |
| The entry is gone, or it does not select the node any more | The file system stays mounted, also after a restart. Each `plan` and `apply` warns that no entry selects it on this node any more, and that the deployer does not care for it |

If you do not need such a file system any more, unmount it and remove its line from `/etc/fstab`. The next `apply` then forgets it. The data stays on the disk.

As long as the file system is still mounted, or if nobody can say whether it is, the `apply` keeps the entry in its records and warns. A later decommission then still knows that it must not delete what is on it.

The directory of the mount stays locked, so that not even root can write into it or remove it. To use it again, unlock it:

```sh
chattr -i /srv/vms
chmod 0755 /srv/vms
```

This is also so for the old directory if you unmount the file system and mount it at another place by hand.

### A node that leaves

The [decommission](adding-and-removing-nodes.md#removing-a-node) of a node unmounts its file systems and removes their lines from `/etc/fstab`, but it never deletes what is on them. This is also so with `purge_data: true`: if `data_dir` is on such a file system, it stays there. If a program still uses a file system, the decommission stops before it deletes anything.

If such a file system is also mounted at another place, in, above or below a directory that the decommission deletes, it stops too and names the place. Unmount it there by hand, and apply again. The decommission never deletes files on another file system than the one of the directory itself.

> [!IMPORTANT]
> Decommission the node with this version of the deployer or a newer one. An older version does not know the `storage` block. It does not unmount the file systems, and with `purge_data: true` it deletes what is on them.

To use the disk again, set `adopt: true`, or clean the disk.

## When an apply refuses a disk

### A disk that a program uses

A virtual machine or a storage server can use the whole disk without a mount. The `apply` names the program and its process number, and does not format or mount the disk. Stop the program, or take another disk.

If the program is `multipathd`, it manages the disk as one that the node reaches over several paths. The deployer does not take a single path of such a disk. With its default configuration, `multipathd` does not take a disk with only one path. But with `find_multipaths greedy`, for example, it takes every disk. Then do these steps, and apply again:

1. Leave the disk out in the `blacklist` section of `/etc/multipath.conf`. `multipath -ll` shows its WWID and the name of its map.
2. Restart `multipathd`. This also removes the map.

If another program has the lock of the disk, the format of an `apply` that lost its connection can still run. Wait until it has ended, and apply again.

### A disk that is not empty

Look at the disk on the node first:

```sh
lsblk -f /dev/disk/by-id/ata-Example_SSD_2TB_A100
wipefs /dev/disk/by-id/ata-Example_SSD_2TB_A100
```

If the file system on it is the one that you want, set `adopt: true`. If nobody needs what is on the disk, clean it.

### Clean a disk

> [!CAUTION]
> These commands destroy what is on the disk. Compare the model and the serial number before you run them.

Remove the signatures first, and then write zeros to the first and the last MiB:

```sh
disk=/dev/disk/by-id/ata-Example_SSD_2TB_A100
wipefs --all "$disk"
dd if=/dev/zero of="$disk" bs=1M count=1
dd if=/dev/zero of="$disk" bs=512 count=2048 seek=$(($(blockdev --getsz "$disk") - 2048))
```

If the disk has partitions, remove the signatures of each partition before those of the disk.

### Two disks with the same UUID

A copy of a disk, for example from a snapshot, has the same UUID as the disk itself. The `apply` does not mount any of them, because nobody can know which one has the newer data. Take the copy out of the node. If the file system is mounted already, it stays so, and `plan`, `apply` and `status` warn.

The deployer asks `lsblk` for the UUIDs, which has them from udev. So it does not find a copy that udev has not noticed. After you attach or copy a disk, check it yourself with `blkid -p` and the name of the disk.

### A disk that was replaced

If the disk of an entry broke and a new one is in its place, the records still name the file system of the old disk. The `apply` stops, because it cannot know whether the old disk only has a bad cable. If nobody needs the old disk any more, give the entry another name and the new `device`. The deployer then takes it for a new file system.

### All servers are gone

A [restore from a backup](restore.md#disks-of-the-servers) also makes the file systems of the `storage` block. It refuses a server whose file system is not mounted, because this file system can have the state of the old cluster.

### A record that cannot be read

If `/var/lib/norca-deployer/storage` on the node is damaged, the `apply` stops. If the directory of the plan still has its list of installed nodes, delete the file on the node. The next `apply` writes it again from the list. Without that list, the deployer does not know its file systems any more, and refuses them until you set `adopt: true`.

## What it does not do

- It makes no partitions, no RAID and no logical volumes, and encrypts no disk.
- It does not make a file system larger.
- It does not work on Windows nodes, and not on the machines of [node scaling](node-scaling-machines.md). Their image or their install script does this work.
