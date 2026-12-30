# Windows Nodes

Windows nodes are supported as clients (typically for native `.exe` workloads with `raw_exec`) and as servers. **Windows support is meant for optional installations and testing; production clusters should use Linux nodes.**

## Requirements

- OpenSSH Server, reachable from the operator machine.
- An administrator account (`connection.become` is not supported on Windows; `validate` rejects it).
- `platform: windows` on the node.

## Differences from Linux

| Area | Windows behavior |
| --- | --- |
| Commands | Run as `powershell.exe -EncodedCommand`, because the default OpenSSH shell is `cmd.exe` |
| Host facts | Not probed: the facts come from the plan (`platform: windows`, family `windows`, no package manager); `host_facts` is refused |
| File transfer | SFTP paths in the form `/C:/...` |
| Binary update | The running `norca.exe` cannot be overwritten: the new binary is staged as `norca.exe.new` and swapped in while the service is stopped; a staged binary restarts the agent in the same `apply` |
| Service | `norca` service created with `New-Service`, quoted `ImagePath` (paths with spaces), automatic start, restart on failure |
| `cluster_interface` | The alias of the network adapter, as `Get-NetAdapter` shows it. It can have spaces: `Ethernet 2` |
| `cluster_network` | Works as on Linux: the range of the network in place of the alias. Take it if the adapters have other names on each machine |
| Firewall | Not configured: open the ports in Windows Firewall yourself (see [Networking and tuning](networking-and-tuning.md#firewall) for the ports) |
| Tuning | `tuning.windows_long_paths: true` sets `LongPathsEnabled = 1` and the execution policy `RemoteSigned` |
| Paths | Separate defaults under `C:\Program Files\norca` and `C:\ProgramData\norca` (see [Networking and tuning](networking-and-tuning.md)) |
| Rights | The directories with configuration, keys, data and logs get access lists of their own. See [The rights of the directories](#the-rights-of-the-directories) |
| Host packages | No package manager: none of the blocks of `host_packages` applies; a selection for the node is skipped with a warning |
| Programs | `<name>.exe` in `C:\norca-programs`, which gets an access list of its own (below); see [Programs](#programs) |
| Scripts | Run in Windows PowerShell 5.1 (`interpreter: powershell`, the default on Windows nodes); `bash` and `sh` scripts are skipped without a warning; see [Scripts](#scripts) |
| [GitOps](gitops.md) bindings on `apply` | Not run when the first server runs Windows: `apply` fails; `gitops run` works |
| CNI plugins | Not installed |
| `release.source: host-package` | Not possible; `validate` rejects it |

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

In HCL, Windows paths need doubled backslashes: `data_dir = "D:\\norca\\data"`.

## Programs

The [programs of the plan](host-packages-and-scripts.md#programs) go to Windows nodes too, with these differences:

- **Rights.** The default of `programs_dir` is `C:\norca-programs` and not a directory below `C:\norca`, because Windows lets every user change a directory that is made in the root of a drive without rights of its own. The deployer makes the directory with an access list of its own: full control for the Administrators and SYSTEM, read and run for the users, nothing inherited. A directory that is there already must have such rights, and so must every directory above it and every link on the way. Otherwise the node stops. The same holds for all files in it, at any depth: one that belongs to another user, or that other users can change, could be a library that a program loads. An account that is a direct member of the local group of the Administrators counts as an administrator here. Then the directory gets the access list above in place of its present one. In the root of the drive, users can have the right to make directories, as Windows sets it.
- **The length of the path.** Windows takes 259 characters for a file and 247 for a new directory, and the deployer needs some more for the names during an upload. With a `programs_dir` that is too long, or a program with a very long name, the node stops before anything is changed, and the error names it.
- **The drive** must be a fixed drive of the node. A directory where another volume is mounted is refused: use the drive letter of the volume.
- **A running program** cannot be overwritten, but it can be renamed. The old file becomes `<name>.exe.old`, and a later `apply` deletes it when the program has ended. If two new versions come while the first one still runs, the node stops with an error, and the version in place stays.
- **The record** is in `C:\ProgramData\norca-deployer`, which only the Administrators and SYSTEM can open from the first program on. Every user can make files and directories in `C:\ProgramData`. So a record that belongs to another user, or that other users can write, is not used, and the node stops. It also stops when any other file in that directory belongs to such a user. **Do not delete the record**: without it the deployer does not know its programs on the node any more, and they stay there. See [the owner of the files](#the-owner-of-the-files).

These parts are tested with Windows PowerShell on a development machine and with a simulated node, not on a Windows Server in the test lab.

## The rights of the directories

Windows lets every user read what is in `C:\ProgramData` and make files there. So the deployer gives the directories of Norca access lists of their own, before it writes the first file into them. An `apply` does the same on a node that is there already. This needs no restart of the agent.

| Directory | Administrators, SYSTEM | Account of the service | Users |
| --- | --- | --- | --- |
| The directories above (`C:\ProgramData\norca`) | full | as before | as before. A new one: read |
| `config_dir`, `tls_dir` | full | read | nothing |
| `data_dir` itself | full | full | read the directory, but make nothing in it |
| `data_dir\server`, `data_dir\client`, `data_dir\plugins` | full | full | nothing |
| `data_dir\alloc` | as before | full, beside what it had | as before |
| `log_dir` | full | full | nothing |

Nothing is inherited from above in the directories with rights of their own. What you should know:

- **The account of the service.** The deployer reads it from the service `norca` on the node. SYSTEM is the usual one and needs no entry. If the service runs with another account, that account gets the rights of the table. If the node does not know the account, for example because no domain controller answers, the node stops, and nothing is changed. After you gave the service another account, run `apply` before you restart the service: the new account has no rights until then.
- **What is tested first.** Every directory above must belong to an administrator, SYSTEM or TrustedInstaller, and nobody else can have the right to rename or delete what is in it. The directories of the table and all files in them must belong to an administrator or SYSTEM, and nobody else can have the right to change a file. In `data_dir` and `log_dir` they can belong to the account of the service too. A file whose rights the deployer cannot read does not pass. If a test fails, the node stops, and the error names the file. See [the owner of the files](#the-owner-of-the-files).
- **Files that come meanwhile.** The agent writes nothing in `config_dir`, `tls_dir` and `data_dir\plugins`. If a file comes into one of them while it gets its rights, the node stops. The file gets a name that ends with `.refused`, and the error names it. Look at it. Delete it when you do not know it, else give it its name back and apply again.
- **Links.** A directory of the table that is a link is refused, and so is a directory where another volume is mounted: write the path of the directory itself in the plan, and give the volume a drive letter. Only `data_dir\alloc` can be a link, for example to a larger drive. Then the link, the directory that it names and those above it must pass the test, and that directory keeps its rights as its own. For a volume that is mounted in `data_dir\alloc` the deployer tests only the link and changes no rights. If the service has an account of its own, give that account all rights on the volume.
- **Uploads.** The files that the deployer uploads into `config_dir` and `tls_dir` belong to the Administrators at the end of an `apply`.
- **Rights that you gave by hand** in these directories are replaced. The output of `apply` names each account that loses its access. It also names one that had its access from a directory above, but not the groups of all users. If a program must read the logs, for example, give its account a way that does not need a right in `log_dir`.
- **The files of the tasks.** `data_dir\alloc` keeps the rights that it had, because the tasks use it with accounts of their own. So **users who can log in to the node can read the files of the tasks**, and secrets that a task has in a file are among them. The deployer does not test what is in it. On the first run Windows writes the inherited entries there again. A file that was moved there from elsewhere can lose an entry that came from its old place.
- **Host volumes.** `apps_dir` and the `custom_host_volumes` in one of these directories keep the rights that they have, except in `data_dir\server`, `data_dir\client` and `data_dir\plugins`. Neither a volume nor `apps_dir` can be `config_dir`, `tls_dir`, `data_dir` or one of these three: `validate` refuses it. A volume that is `log_dir` gets the rights of the table, so a job without administrator rights cannot use it, and `validate` warns. Better give a volume a directory of its own elsewhere. If the deployer makes the directory above it in the same `apply`, the volume gets the rights of `C:\ProgramData`, and jobs can write there.
- **Paths.** `validate` refuses a Windows node when `config_dir`, `tls_dir`, `data_dir` or `log_dir` is the root of a drive, a directory of the system (`C:\ProgramData`, `C:\Program Files`, `C:\Users`) or anywhere in `C:\Windows`. It also refuses `apps_dir`, `programs_dir`, `cni_bin_dir` or `cni_config_dir` in `config_dir`, `tls_dir` or `log_dir`, and `config_dir`, `tls_dir` or `log_dir` in `data_dir\alloc`.

**After an update of the deployer:** on a node that an earlier version made, users of the node could read the secrets of Norca until the first `apply` with this version. The deployer cannot know whether somebody did, and it changes no key by itself. If people without administrator rights can log in to such a node, do this after the update:

1. Run `apply`.
2. Restart the node, or at least end all sessions of other users. A program that opened a file before keeps its access until it ends.
3. Then change the gossip key, the certificates and their keys, and the tokens, and apply again.

These rules are tested with Windows PowerShell 5.1 on a development machine, not on a Windows Server and not with Windows containers.

## The owner of the files

The deployer runs scripts and trusts files on the node, so it tests who owns them and who can change them. These accounts are accepted:

- the group of the Administrators, SYSTEM and TrustedInstaller;
- the login of the deployer;
- every account that is a direct member of the local group of the Administrators. When the members cannot be read, no such account is accepted.

After an upload the deployer gives its scripts, their markers and the record of the programs to the group of the Administrators. So `ssh_user` can change to another administrator. An earlier version left these files to the login that uploaded them. If that account is no administrator any more, the node stops, and the error names the file or the directory.

Look at it first. If the deployer put it there, give it to the Administrators, in a shell with administrator rights on the node:

```bat
takeown /a /f "C:\ProgramData\norca-deployer\programs.json"
takeown /a /f "C:\ProgramData\norca-deployer\scripts"
takeown /a /f "C:\ProgramData\norca-deployer\scripts\*"
```

Then apply again. If the error says that an account can change a file or a directory, look at it, and then take that right away:

```bat
icacls "D:\norca" /inheritance:d
icacls "D:\norca" /remove:g "Authenticated Users"
```

The first command makes the entries from above the directory's own, so that the second one can remove one of them. What is in the directory follows. This is usual for a directory that was made in the root of a drive without rights of its own, on `C:` as on every other drive: Windows lets every user change it.

If it is a directory of Norca or one above it, somebody else could have changed what the agent reads and runs. So first compare the files in `data_dir\plugins`, in `bin_dir` and the configuration with their source, or replace them. Then use the two commands. The deployer does not take such a right away by itself.

## Scripts

The [scripts of the plan](host-packages-and-scripts.md#scripts) run on Windows nodes in Windows PowerShell 5.1 (`powershell.exe`, which every supported Windows Server has; PowerShell 7 is not needed). `powershell` is the default interpreter of a Windows node, and a `bash` or `sh` script is skipped there. A plan with Linux nodes too names the interpreter of each script (or its `families`), because a script without them would run with `bash` on the Linux nodes and with `powershell` on the Windows nodes; `validate` refuses such a script.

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

How a script runs:

- **Files.** The script is uploaded to `C:\ProgramData\norca-deployer\scripts\<name>.ps1`, its environment to `<name>.env.ps1` in the same directory, and the digest of the last successful run is kept in `<name>.sha256`. Before the upload the directory is checked: it must belong to an administrator or SYSTEM, and so must every file in it. A directory that an earlier version of the deployer made is taken as it is. When the check fails, the node stops, and the error names the directory or the file: see [the owner of the files](#the-owner-of-the-files). Then the directory gets an access list of its own: full control for the Administrators and SYSTEM, nothing inherited from `C:\ProgramData` (where every user may read). The uninstall of the node removes `C:\ProgramData\norca-deployer`.
- **Environment.** `<name>.env.ps1` sets one `$env:KEY = '...'` per variable. Each value is a single-quoted PowerShell literal, so quotes, `$`, backticks and line breaks reach the script as they are in the plan; secrets (`!enc:`) are decrypted by the deployer as on Linux. The file is read by the process that starts the script and is deleted after the run; the values never appear on a command line. An empty value leaves the variable unset: Windows has no empty environment variables.
- **Encoding.** The deployer starts both files with a UTF-8 byte order mark (unless the script has one): Windows PowerShell 5.1 reads a file without it in the ANSI code page of the system, which would change every character outside ASCII.
- **Run.** The script runs in a child process, `powershell.exe -NoProfile -NonInteractive -ExecutionPolicy Bypass -File <name>.ps1`. Its output, and the output of the programs it starts, reaches the deployer as Linux output does: printed after a successful run, part of the error of a failed one.
- **Result.** `exit N` ends the script with N; an error that ends the script (`throw`, or any error under `$ErrorActionPreference = 'Stop'`) gives 1; a script that reaches its end gives 0, also when an error that did not end it was written or a native program failed on the way. A result other than 0 fails the node. Start a script with `$ErrorActionPreference = 'Stop'` to stop at the first error, and check `$LASTEXITCODE` after native programs (or end with `exit $LASTEXITCODE`).
- **Timeout.** When `timeout` (default 600 seconds) runs out, the deployer stops the script and every process it started (`taskkill /T /F`: the processes whose parent process is the script or one of its descendants), and the node fails with `the script ran longer than its timeout of <n> s: it and the processes it started were stopped` (exit code 124, as `timeout` gives on Linux). A process whose parent ended before the timeout is no longer part of that tree and keeps running.
- **Execution policy.** `-ExecutionPolicy Bypass` sets the policy of the processes the deployer starts. A policy set by Group Policy takes precedence over it; under `AllSigned` from Group Policy the scripts do not run.
