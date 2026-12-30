# Windows Nodes

The deployer supports Windows nodes as clients, typically for native `.exe` workloads with `raw_exec`, and as servers. Windows support is meant for optional installations and testing. We recommend that you use Linux nodes for production clusters.

## Requirements

- OpenSSH Server, reachable from the machine of the operator.
- An administrator account. `connection.become` is not supported on Windows, and `validate` refuses it.
- `platform: windows` on the node.

## Differences from Linux

| Area | Windows behavior |
| --- | --- |
| Commands | They run as `powershell.exe -EncodedCommand`, because the default shell of OpenSSH is `cmd.exe` |
| Host facts | The deployer does not probe the node. The facts come from the plan (`platform: windows`, family `windows`, no package manager), and the deployer refuses `host_facts` |
| File transfer | SFTP paths have the form `/C:/...` |
| Binary update | A running `norca.exe` cannot be overwritten. So the deployer stages the new binary as `norca.exe.new` and swaps it in while the service is stopped. A staged binary restarts the agent in the same `apply` |
| Service | The deployer creates the service `norca` with `New-Service`. It has a quoted `ImagePath` (for paths with spaces), starts automatically and restarts on failure |
| `cluster_interface` | The alias of the network adapter, as `Get-NetAdapter` shows it. It can have spaces: `Ethernet 2` |
| `cluster_network` | The range of the network in place of the alias, as on Linux. Use it if the adapters have other names on each machine |
| Firewall | The deployer does not configure it. Open the ports in Windows Firewall yourself (see [Networking and tuning](networking-and-tuning.md#firewall) for the ports) |
| Tuning | `tuning.windows_long_paths: true` sets `LongPathsEnabled = 1` and the execution policy `RemoteSigned` |
| Paths | Windows nodes have defaults of their own under `C:\Program Files\norca` and `C:\ProgramData\norca` (see [Networking and tuning](networking-and-tuning.md)) |
| Rights | The directories with configuration, keys, data and logs get access lists of their own. See [The rights of the directories](#the-rights-of-the-directories) |
| Host packages | There is no package manager, so none of the blocks of `host_packages` applies. The deployer skips a selection for the node with a warning |
| Programs | `<name>.exe` in `C:\norca-programs`, which gets an access list of its own. See [Programs](#programs) |
| Scripts | They run in Windows PowerShell 5.1 (`interpreter: powershell`, the default on Windows nodes). `bash` and `sh` scripts are skipped without a warning. See [Scripts](#scripts) |
| [Rigger](rigger.md) stack on `apply` | It is not applied when the first server runs Windows: `apply` fails. Put a Linux server first |
| [Workbook](workbook.md) on `apply` | It is not applied when the first server runs Windows: `apply` fails. `workbook apply` works |
| CNI plugins | They are not installed |
| `release.source: host-package` | Not possible. `validate` refuses it |

## Example

```yaml
inventory:
  clients:
    - host: 203.0.113.30
      hostname: norca-win-01
      platform: windows
      connection:
        mode: ssh
        ssh_user: Administrator
        ssh_key_path: ~/.ssh/norca_deployer
      client_settings:
        drivers: [raw_exec]
        enable_raw_exec: true
        native_app_volumes:
          enable_defaults: true     # C:\norca\apps\bin, work, config, data
```

In HCL, double the backslashes of a Windows path: `data_dir = "D:\\norca\\data"`.

## Programs

The [programs of the plan](host-packages-and-scripts.md#programs) go to Windows nodes too, with the differences below. These parts are tested with Windows PowerShell on a development machine and with a simulated node, and not on a Windows Server in the test lab.

### The directory of the programs

The default of `programs_dir` is `C:\norca-programs` and not a directory below `C:\norca`, because Windows lets every user change a directory that is made in the root of a drive without rights of its own. The deployer makes `programs_dir` with an access list of its own: full control for the Administrators and SYSTEM, and read and run for the users. Nothing is inherited.

If the directory is there already, the deployer tests it first:

- The directory must have such rights, and so must every directory above it and every link on the way. Otherwise the node stops.
- The same holds for all files in the directory, at any depth. A file that belongs to another user, or that other users can change, could be a library that a program loads.

An account that is a direct member of the local group of the Administrators counts as an administrator here. In the root of the drive, users can have the right to make directories, as Windows sets it.

If the test passes, the directory gets the access list above in place of its present one.

### The path and the drive

Windows takes 259 characters for a file and 247 for a new directory, and the deployer needs some more for the names during an upload. If `programs_dir` is too long, or if a program has a very long name, the node stops before anything is changed, and the error names it.

The drive must be a fixed drive of the node. The deployer refuses a directory where another volume is mounted. Use the drive letter of the volume.

### A program that runs

A running program cannot be overwritten, but it can be renamed. The old file becomes `<name>.exe.old`, and a later `apply` deletes it when the program is no longer running. If two new versions come while the first one still runs, the node stops with an error, and the version in place stays.

### The record of the programs

Do not delete the record of the programs. Without it, the deployer does not know its programs on the node anymore, and they stay there.

The record is in `C:\ProgramData\norca-deployer`. From the first program on, only the Administrators and SYSTEM can open this directory. But every user can make files and directories in `C:\ProgramData`. So the deployer does not use a record that belongs to another user, or that other users can write, and the node stops. The node also stops when any other file in `C:\ProgramData\norca-deployer` belongs to such a user. See [the owner of the files](#the-owner-of-the-files).

## The rights of the directories

Windows lets every user read what is in `C:\ProgramData` and make files there. So the deployer gives the directories of Norca access lists of their own, before it writes the first file into them. An `apply` does the same on a node that is there already. This needs no restart of the agent.

| Directory | Administrators, SYSTEM | Account of the service | Users |
| --- | --- | --- | --- |
| The directories above (`C:\ProgramData\norca`) | full | as before | as before. A new one: read |
| `config_dir`, `tls_dir` | full | read | nothing |
| `data_dir` itself | full | full | read the directory, but make nothing in it |
| `data_dir\server`, `data_dir\client`, `data_dir\plugins` | full | full | nothing |
| `data_dir\alloc` | as before | full, in addition to what it had | as before |
| `log_dir` | full | full | nothing |

The directories with rights of their own inherit nothing from above.

These rules are tested with Windows PowerShell 5.1 on a development machine, and not on a Windows Server and not with Windows containers.

### The account of the service

The deployer reads the account from the service `norca` on the node. SYSTEM is the usual one and needs no entry. If the service runs with another account, that account gets the rights of the table. If the node does not know the account, for example because no domain controller answers, the node stops, and nothing is changed.

If you give the service another account, run `apply` before you restart the service. The new account has no rights until then.

### What the deployer tests first

Before the directories get their rights, the deployer tests who owns them and who can change them:

- Every directory above the directories of Norca must belong to an administrator, SYSTEM or TrustedInstaller. If anybody else has the right to rename or delete what is in it, the test fails.
- The directories of Norca in the table must belong to an administrator or SYSTEM, and so must all files in them. In `data_dir`, the deployer tests only the files in `server`, `client` and `plugins`. In `data_dir` and `log_dir`, they can belong to the account of the service too. If anybody else has the right to change a file, the test fails.
- A file whose rights the deployer cannot read does not pass the test.

If a test fails, the node stops, and the error names the file. See [the owner of the files](#the-owner-of-the-files).

### Files that come during the change

The agent writes nothing in `config_dir`, `tls_dir` and `data_dir\plugins`. If a file comes into one of them while the directory gets its rights, the node stops. The file gets a name that ends with `.refused`, and the error names it.

Look at this file. If you do not know it, delete it. If you know it, give it its name back. Then apply again.

### Links and volumes

The deployer refuses a directory of the table that is a link, and a directory where another volume is mounted. Write the path of the directory itself in the plan, and give the volume a drive letter.

Only `data_dir\alloc` can be a link, for example to a larger drive. Then the link, the directory that it names and the directories above that one must pass the test. The directory that the link names keeps its rights as its own.

If a volume is mounted in `data_dir\alloc`, the deployer tests only the link and changes no rights. If the service has an account of its own, give that account all rights on the volume.

### Rights that you gave by hand

An `apply` replaces the rights that you gave by hand in the directories with rights of their own. The output of `apply` names each account that loses its access. It also names an account that had its access from a directory above, but not the groups of all users. If a program must read the logs, for example, give its account a way that does not need a right in `log_dir`.

The files that the deployer uploads into `config_dir` and `tls_dir` belong to the Administrators at the end of an `apply`.

### The files of the tasks

Users who can log in to the node can read the files of the tasks, and secrets that a task has in a file are among them. The reason is that `data_dir\alloc` keeps the rights that it had, because the tasks use it with accounts of their own. The deployer does not test what is in it.

On the first run, Windows writes the inherited entries in `data_dir\alloc` again. A file that was moved there from elsewhere can lose an entry that came from its old place.

### Host volumes

`apps_dir` and the `custom_host_volumes` in one of the directories of the table keep the rights that they have, except in `data_dir\server`, `data_dir\client` and `data_dir\plugins`. Neither a volume nor `apps_dir` can be `config_dir`, `tls_dir`, `data_dir` or one of these three: `validate` refuses it.

A volume that is `log_dir` gets the rights of the table, so a job without administrator rights cannot use it, and `validate` warns.

We recommend that you give a volume a directory of its own elsewhere. If the deployer makes the directory above it in the same `apply`, the volume gets the rights of `C:\ProgramData`, and jobs can write there.

### Paths that validate refuses

`validate` refuses a Windows node in these cases:

- `config_dir`, `tls_dir`, `data_dir` or `log_dir` is the root of a drive, a directory of the system (`C:\ProgramData`, `C:\Program Files`, `C:\Program Files (x86)`, `C:\Users`) or anywhere in `C:\Windows`.
- `apps_dir`, `programs_dir`, `cni_bin_dir` or `cni_config_dir` is in `config_dir`, `tls_dir` or `log_dir`.
- `config_dir`, `tls_dir` or `log_dir` is in `data_dir\alloc`.

### After an update of the deployer

On a node that an earlier version made, users of the node could read the secrets of Norca until the first `apply` with this version. The deployer cannot know whether somebody did, and it changes no key by itself. If people without administrator rights can log in to such a node, do this after the update:

1. Run `apply`.
2. Restart the node, or at least end all sessions of other users. A program that opened a file before keeps its access until it ends.
3. Then change the gossip key, the certificates and their keys, and the tokens, and apply again.

## The owner of the files

The deployer runs scripts and trusts files on the node, so it tests who owns them and who can change them. It accepts these accounts:

- The group of the Administrators, SYSTEM and TrustedInstaller.
- The login of the deployer.
- Every account that is a direct member of the local group of the Administrators. If the deployer cannot read the members, it accepts no such account.

After an upload, the deployer gives its scripts, their markers and the record of the programs to the group of the Administrators. So `ssh_user` can change to another administrator.

### A file with another owner

An earlier version left the scripts, their markers and the record of the programs to the login that uploaded them. If that account is no administrator anymore, the node stops, and the error names the file or the directory.

Look at the file or the directory first. If the deployer put it there, give it to the Administrators, in a shell with administrator rights on the node:

```bat
takeown /a /f "C:\ProgramData\norca-deployer\programs.json"
takeown /a /f "C:\ProgramData\norca-deployer\scripts"
takeown /a /f "C:\ProgramData\norca-deployer\scripts\*"
```

Then apply again.

### An account that can change a file

If the error says that an account can change a file or a directory, look at it first.

If it is a directory of Norca or one above it, it is possible that somebody else changed what the agent reads and runs. So first compare the files in `data_dir\plugins`, in `bin_dir` and the configuration with their source, or replace them.

Then take the right away. The deployer does not do this by itself:

```bat
icacls "D:\norca" /inheritance:d
icacls "D:\norca" /remove:g "Authenticated Users"
```

The first command turns the entries that come from above into entries of the directory itself, so that the second one can remove one of them. What is in the directory follows.

This error is usual for a directory that was made in the root of a drive without rights of its own, on `C:` as on every other drive, because Windows lets every user change it.

## Scripts

The [scripts of the plan](host-packages-and-scripts.md#scripts) run on Windows nodes in Windows PowerShell 5.1 (`powershell.exe`). Every supported Windows Server has it, and PowerShell 7 is not needed. `powershell` is the default interpreter of a Windows node, and a `bash` or `sh` script is skipped there.

If the plan has Linux nodes too, name the interpreter of each script (or its `families`). A script without them runs with `bash` on the Linux nodes and with `powershell` on the Windows nodes, so `validate` refuses such a script.

```yaml
scripts:
  - name: windows-firewall
    phase: pre_install
    interpreter: powershell
    path: scripts/windows-firewall.ps1     # examples/nodes/scripts/windows-firewall.ps1
    env:
      CLUSTER_CIDRS: 10.8.0.0/24
      AGENT_PORTS: "4646,4647"
      ALLOCATION_PORTS: 20000-32000
    timeout: 120
```

### The files of a script

The deployer uploads the script to `C:\ProgramData\norca-deployer\scripts\<name>.ps1`, and its environment to `<name>.env.ps1` in the same directory. It keeps the digest of the last successful run in `<name>.sha256`.

Before the upload, the deployer checks the directory. The directory must belong to an administrator or SYSTEM, and so must every file in it. If an earlier version of the deployer made the directory, users can have rights in it. This does not fail the check, because the deployer replaces these rights in the next step. If the check fails, the node stops, and the error names the directory or the file: see [the owner of the files](#the-owner-of-the-files).

Then the directory gets an access list of its own: full control for the Administrators and SYSTEM. It inherits nothing from `C:\ProgramData`, where every user may read. The uninstall of the node removes `C:\ProgramData\norca-deployer`.

The deployer starts both files with a UTF-8 byte order mark, unless the script has one. Windows PowerShell 5.1 reads a file without this mark in the ANSI code page of the system, which changes every character outside ASCII.

### The environment of a script

`<name>.env.ps1` sets one `$env:KEY = '...'` per variable. Each value is a single-quoted PowerShell literal, so quotes, `$`, backticks and line breaks reach the script as they are in the plan. The deployer decrypts secrets (`!enc:`) as on Linux.

The process that starts the script reads the file, and the file is deleted after the run. The values never appear on a command line.

An empty value leaves the variable unset, because Windows has no empty environment variables.

### The run and the result

The script runs in a child process, `powershell.exe -NoProfile -NonInteractive -ExecutionPolicy Bypass -File <name>.ps1`. Its output, and the output of the programs that it starts, reaches the deployer as Linux output does. After a successful run, the deployer prints the output. After a failed run, the output is part of the error.

The result of the script is a number:

- `exit N` ends the script with N.
- An error that ends the script gives 1. This is `throw`, or any error under `$ErrorActionPreference = 'Stop'`.
- A script that reaches its end gives 0. This is also true when an error that did not end the script was written, or when a native program failed on the way.

A result other than 0 fails the node. To stop at the first error, start a script with `$ErrorActionPreference = 'Stop'`. After native programs, check `$LASTEXITCODE`, or end the script with `exit $LASTEXITCODE`.

### The timeout

The default of `timeout` is 600 seconds. When the time runs out, the deployer stops the script and every process that the script started. It uses `taskkill /T /F`, which stops the processes whose parent process is the script or one of its descendants. The node fails with `the script ran longer than its timeout of <n> s: it and the processes it started were stopped` (exit code 124, as `timeout` gives on Linux).

A process whose parent ended before the timeout is no longer part of that tree and keeps running.

### The execution policy

`-ExecutionPolicy Bypass` sets the policy of the processes that the deployer starts. A policy that Group Policy sets takes precedence over it. If Group Policy sets `AllSigned`, the scripts do not run.
