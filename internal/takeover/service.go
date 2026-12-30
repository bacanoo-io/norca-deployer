// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package takeover

import (
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
)

// Service is how an agent runs on its node.
type Service struct {
	// Name is the service of the init system, "" when none started the agent.
	Name string
	// Unit is the file of the service, "" on a Windows node.
	Unit string
	User string
	// Program is the path of the norca program.
	Program string
	// Args are the arguments behind "agent". They can have a secret.
	Args []string
	// FileLimit is the number of files that the agent may open, noFileLimit without a
	// limit, and 0 when it is not known. Windows has none.
	FileLimit int
	// Env are the names of the variables that the agent has from its service, without
	// those that each service has. The agent and its libraries read many of them. Their
	// values stay on the node, but for the login of the backups (envLogin).
	Env []string
	// DropIns are the files beside the unit that change it. An apply leaves them as they are,
	// and so the variables that they set are not in Env.
	DropIns []string
	// startIn is the drop-in that sets the command of the service, "" without one.
	startIn string
	// dir is the directory that the agent runs in.
	dir string
	// pid is the process of the agent, "" on a Windows node.
	pid string
}

const noFileLimit = -1

// machineAgents are the agents that run on a machine.
type machineAgents struct {
	// host is the name of the machine, which is that of an agent without a name.
	host   string
	agents []Service
}

// The last line of an answer, so that one that was cut is found.
const answerEnd = "norca-end"

// linuxAgents asks a Linux machine for the agents that run there: what counts is
// the process and not a file of the init system, which can be a newer one. The
// program has other processes too, which run the tasks. This answer has
// only the names of the variables.
const linuxAgents = `echo "host $(uname -n)"
for norca_proc in /proc/[0-9]*; do
  { read -r norca_comm <"$norca_proc/comm"; } 2>/dev/null || continue
  [ "$norca_comm" = norca ] || continue
  [ "$(tr '\000' '\n' <"$norca_proc/cmdline" 2>/dev/null | sed -n 2p)" = agent ] || continue
  echo "process ${norca_proc##*/}"
  echo "program $(readlink "$norca_proc/exe" 2>/dev/null)"
  echo "dir $(readlink "$norca_proc/cwd" 2>/dev/null)"
  echo "user $(stat -c %U "$norca_proc" 2>/dev/null)"
  sed -n 's/^Max open files  *\([0-9a-z]*\) .*/files \1/p' "$norca_proc/limits" 2>/dev/null
  sed 's/^/cgroup /' "$norca_proc/cgroup" 2>/dev/null
  tr '\000' '\n' <"$norca_proc/cmdline" | sed 's/^/arg /'
  tr '\n\000' ' \n' <"$norca_proc/environ" 2>/dev/null | sed -n 's/^\([^= ]*\)=.*/env \1/p'
done
norca_unit=$(systemctl show -p FragmentPath norca 2>/dev/null | sed -n 's/^FragmentPath=//p')
if [ -z "$norca_unit" ] && [ -f /etc/init.d/norca ]; then norca_unit=/etc/init.d/norca; fi
echo "unit $norca_unit"
` + dropInsLinux + `echo norca-end`

// dropInsLinux names the files that change the unit, and of their variables only the names.
const dropInsLinux = `for norca_dropin in $(systemctl show -p DropInPaths norca 2>/dev/null | sed -n 's/^DropInPaths=//p'); do
  [ -f "$norca_dropin" ] || continue
  echo "drop-in $norca_dropin"
  if grep -q '^[[:space:]]*ExecStart[[:space:]]*=' "$norca_dropin"; then echo "drop-in-start $norca_dropin"; fi
  { sed -n 's/^[[:space:]]*Environment[[:space:]]*=//p' "$norca_dropin"
    for norca_file in $(sed -n 's/^[[:space:]]*EnvironmentFile[[:space:]]*=[[:space:]]*-\{0,1\}//p' "$norca_dropin"); do
      sed 's/^[[:space:]]*#.*//' "$norca_file" 2>/dev/null
    done
  } | tr " \t\"'" '\n\n\n\n' | sed -n 's/^\([A-Za-z_][A-Za-z0-9_]*\)=.*/drop-in-env \1/p'
done
`

// windowsAgents asks a Windows machine the same. Nobody can read the variables of
// a process there, so they are those of the service. Those of the machine stay there.
const windowsAgents = `$s = @(Get-CimInstance Win32_Service)
$a = @(Get-CimInstance Win32_Process -Filter "Name = 'norca.exe'" | ForEach-Object {
  $p = $_; $v = $s | Where-Object { $_.ProcessId -eq $p.ProcessId } | Select-Object -First 1
  @{ Line = "$($p.CommandLine)"; Program = "$($p.ExecutablePath)"; Service = "$($v.Name)"; User = "$($v.StartName)" } })
$e = @((Get-ItemProperty -LiteralPath 'HKLM:\SYSTEM\CurrentControlSet\Services\norca' -Name Environment -ErrorAction SilentlyContinue).Environment | ForEach-Object { "$_".Split('=')[0] })
ConvertTo-Json -Compress -Depth 4 @{ Host = [System.Net.Dns]::GetHostName(); Agents = $a; Env = $e }
'norca-end'`

// ordinary are the variables of a process that say nothing about the agent: systemd,
// OpenRC, Windows and a shell set them. A name with a * at its end is the start of one. An
// unknown variable is not ordinary, so that it is not lost.
var ordinary = []string{
	"PATH", "HOME", "USER", "LOGNAME", "SHELL", "LANG", "LANGUAGE", "LC_*", "TERM", "PWD", "OLDPWD", "SHLVL", "_",
	"INVOCATION_ID", "JOURNAL_STREAM", "SYSTEMD_EXEC_PID", "NOTIFY_SOCKET", "MEMORY_PRESSURE_*", "WATCHDOG_*",
	"RC_*", "EINFO_*", "SVCNAME", "TEMP", "TMP",
}

// ownVariables are the names that are not ordinary, each one once.
func ownVariables(names []string) []string {
	res := slices.DeleteFunc(slices.Clone(names), func(name string) bool {
		return name == "" || slices.ContainsFunc(ordinary, func(o string) bool {
			start, isStart := strings.CutSuffix(o, "*")
			return strings.EqualFold(name, o) || isStart && strings.HasPrefix(name, start)
		})
	})
	slices.Sort(res)
	return slices.Compact(res)
}

func readAgents(conn connector.Connector, windows bool) (*machineAgents, error) {
	question, query, parse := linuxAgents, connector.QueryStdout, parseAgents
	if windows {
		question, query, parse = windowsAgents, connector.Query, parseWindowsAgents
	}
	out, err := query(conn, question)
	if err != nil {
		return nil, fmt.Errorf("the agents of the machine: %w", withoutOutput(err))
	}
	return parse(out)
}

// withoutOutput is the error of a command without what the command wrote: that can
// have an argument with a secret.
func withoutOutput(err error) error {
	text, _, cut := strings.Cut(err.Error(), " (output: ")
	if !cut {
		return err
	}
	return &shortError{text, err}
}

type shortError struct {
	text string
	err  error
}

func (e *shortError) Error() string { return e.text }
func (e *shortError) Unwrap() error { return e.err }

var errCutAnswer = errors.New("the agents of the machine: the answer has no end")

func parseAgents(out string) (*machineAgents, error) {
	if !strings.HasSuffix(strings.TrimSpace(out), answerEnd) {
		return nil, errCutAnswer
	}
	res := &machineAgents{}
	var s Service // the agent of the lines
	var groups []string
	end := func() {
		if s.Args != nil {
			s.Name = serviceOf(groups)
			s.Args = s.Args[min(2, len(s.Args)):] // the program and "agent"
			s.Env = ownVariables(s.Env)
			res.agents = append(res.agents, s)
		}
		s, groups = Service{}, nil
	}
	unit, startIn := "", ""
	var dropIns, dropInEnv []string
	for line := range strings.Lines(out) {
		key, value, _ := strings.Cut(strings.TrimRight(line, "\r\n"), " ")
		switch key {
		case "host":
			res.host = value
		case "process":
			end()
			s.pid = value
		case "program":
			// The file was replaced and the agent did not start again since.
			s.Program = strings.TrimSuffix(value, " (deleted)")
		case "dir":
			s.dir = value
		case "user":
			s.User = value
		case "files":
			if s.FileLimit, _ = strconv.Atoi(value); value == "unlimited" {
				s.FileLimit = noFileLimit
			}
		case "cgroup":
			groups = append(groups, value)
		case "arg":
			s.Args = append(s.Args, value)
		case "env":
			s.Env = append(s.Env, value)
		case "unit":
			end()
			unit = value
		case "drop-in":
			dropIns = append(dropIns, value)
		case "drop-in-start":
			startIn = value
		case "drop-in-env":
			dropInEnv = append(dropInEnv, value)
		}
	}
	for i := range res.agents {
		a := &res.agents[i]
		if a.Name == "" && unit == "/etc/init.d/norca" {
			// OpenRC does not always give a service a group.
			a.Name = "norca"
		}
		if a.Name == "norca" {
			a.Unit, a.DropIns, a.startIn = unit, dropIns, startIn
			a.Env = slices.DeleteFunc(a.Env, func(name string) bool { return slices.Contains(dropInEnv, name) })
		}
	}
	return res, nil
}

var (
	systemdServiceRe = regexp.MustCompile(`^(?:0:|\d+:name=systemd):/system\.slice/(?:[^/]+\.slice/)*([^/]+)\.service(?:/|$)`)
	openRCServiceRe  = regexp.MustCompile(`^(?:0::/openrc\.|\d+:name=openrc:/)([^/]+)(?:/|$)`)
)

// serviceOf is the service of a process, by its groups in /proc/<pid>/cgroup.
func serviceOf(groups []string) string {
	for _, g := range groups {
		for _, re := range []*regexp.Regexp{systemdServiceRe, openRCServiceRe} {
			if m := re.FindStringSubmatch(g); m != nil {
				return m[1]
			}
		}
	}
	return ""
}

func parseWindowsAgents(out string) (*machineAgents, error) {
	out, ok := strings.CutSuffix(strings.TrimSpace(strings.TrimPrefix(out, "\ufeff")), answerEnd)
	if !ok {
		return nil, errCutAnswer
	}
	var answer struct {
		Host   string
		Env    []string
		Agents []struct{ Line, Program, Service, User string }
	}
	if err := json.Unmarshal([]byte(out), &answer); err != nil {
		return nil, errors.New("the agents of the machine: the answer cannot be read")
	}
	res := &machineAgents{host: answer.Host}
	for _, a := range answer.Agents {
		words := windowsWords(a.Line)
		if len(words) < 2 || words[1] != "agent" {
			continue
		}
		name := a.Service
		if strings.EqualFold(name, "norca") {
			name = "norca" // Windows takes both for one service
		}
		res.agents = append(res.agents, Service{Name: name, User: a.User, Program: a.Program, Args: words[2:],
			Env: ownVariables(answer.Env), dir: `C:\Windows\System32`})
	}
	return res, nil
}

// windowsWords splits a command line as a program on Windows does: a backslash is
// one, but before a quote two of them are one.
func windowsWords(line string) []string {
	var res []string
	var word strings.Builder
	in, quoted, slashes := false, false, 0
	flush := func(n int) { word.WriteString(strings.Repeat(`\`, n)); slashes = 0 }
	for _, c := range line {
		switch {
		case c == '\\':
			in = true
			slashes++
			continue
		case c == '"':
			in = true
			literal := slashes%2 == 1
			flush(slashes / 2)
			if literal {
				word.WriteByte('"')
			} else {
				quoted = !quoted
			}
			continue
		case (c == ' ' || c == '\t') && !quoted:
			flush(slashes)
			if in {
				res = append(res, word.String())
			}
			word.Reset()
			in = false
			continue
		}
		flush(slashes)
		in = true
		word.WriteRune(c)
	}
	flush(slashes)
	if in {
		res = append(res, word.String())
	}
	return res
}

// argumentsFile is the name of the settings that the agent has among its arguments,
// in place of a file.
const argumentsFile = "the arguments of the service"

// argument is a flag of the agent with the key that it sets, "" for one that no file
// can have.
type argument struct{ key, kind string }

// agentArguments are the flags of `norca agent`. The agent puts them over the files.
var agentArguments = map[string]argument{
	"server": {"server.enabled", "bool"}, "client": {"client.enabled", "bool"},
	"bootstrap-expect": {"server.bootstrap_expect", "int"}, "encrypt": {"server.encrypt", "string"},
	"rejoin": {"server.rejoin_after_leave", "bool"},
	"join":   {"server.server_join.start_join", "list"}, "retry-join": {"server.server_join.retry_join", "list"},
	"retry-max": {"server.server_join.retry_max", "int"}, "retry-interval": {"server.server_join.retry_interval", "string"},
	"state-dir": {"client.state_dir", "string"}, "alloc-dir": {"client.alloc_dir", "string"},
	"node-class": {"client.node_class", "string"}, "node-pool": {"client.node_pool", "string"},
	"servers": {"client.servers", "commas"}, "meta": {"client.meta", "pairs"},
	"network-interface": {"client.network_interface", "string"}, "network-speed": {"client.network_speed", "int"},
	"bind": {"bind_addr", "string"}, "region": {"region", "string"}, "data-dir": {"data_dir", "string"},
	"plugin-dir": {"plugin_dir", "string"}, "dc": {"datacenter", "string"}, "node": {"name", "string"},
	"log-level": {"log_level", "string"}, "log-json": {"log_json", "bool"}, "log-include-location": {"log_include_location", "bool"},
	"consul-auth": {"consul.auth", "string"}, "consul-auto-advertise": {"consul.auto_advertise", "bool"},
	"consul-ca-file": {"consul.ca_file", "string"}, "consul-cert-file": {"consul.cert_file", "string"}, "consul-key-file": {"consul.key_file", "string"},
	"consul-checks-use-advertise": {"consul.checks_use_advertise", "bool"}, "consul-client-auto-join": {"consul.client_auto_join", "bool"},
	"consul-client-service-name": {"consul.client_service_name", "string"}, "consul-client-http-check-name": {"consul.client_http_check_name", "string"},
	"consul-server-service-name": {"consul.server_service_name", "string"}, "consul-server-http-check-name": {"consul.server_http_check_name", "string"},
	"consul-server-serf-check-name": {"consul.server_serf_check_name", "string"}, "consul-server-rpc-check-name": {"consul.server_rpc_check_name", "string"},
	"consul-server-auto-join": {"consul.server_auto_join", "bool"}, "consul-ssl": {"consul.ssl", "bool"}, "consul-token": {"consul.token", "string"},
	"consul-verify-ssl": {"consul.verify_ssl", "bool"}, "consul-address": {"consul.address", "string"},
	"consul-allow-unauthenticated": {"consul.allow_unauthenticated", "bool"},
	"vault-enabled":                {"vault.enabled", "bool"}, "vault-allow-unauthenticated": {"vault.allow_unauthenticated", "bool"},
	"vault-token": {"vault.token", "string"}, "vault-address": {"vault.address", "string"}, "vault-namespace": {"", "string"},
	"vault-create-from-role": {"vault.create_from_role", "string"}, "vault-ca-file": {"vault.ca_file", "string"},
	"vault-ca-path": {"vault.ca_path", "string"}, "vault-cert-file": {"vault.cert_file", "string"}, "vault-key-file": {"vault.key_file", "string"},
	"vault-tls-skip-verify": {"vault.tls_skip_verify", "bool"}, "vault-tls-server-name": {"vault.tls_server_name", "string"},
	"acl-enabled": {"acl.enabled", "bool"},
}

// arguments reads the arguments of an agent: the paths of its configuration in
// their order, and the other ones as a file, nil without any. dir is the directory
// that the agent runs in. An error has no value, as that can be a secret.
func arguments(args []string, dir string) (configs []string, file *ConfigFile, err error) {
	settings := map[string]any{}
	set := func(key string, v any) {
		// A key of meta is behind a zero byte: it can have a dot.
		key, inner, isPair := strings.Cut(key, "\x00")
		at, names := settings, strings.Split(key, ".")
		if isPair {
			names = append(names, inner)
		}
		for _, n := range names[:len(names)-1] {
			next, ok := at[n].(map[string]any)
			if !ok {
				next = map[string]any{}
				at[n] = next
			}
			at = next
		}
		last := names[len(names)-1]
		if list, ok := v.([]string); ok {
			old, _ := at[last].([]string)
			v = append(old, list...)
		}
		at[last] = v
	}
	unknown := ""
	for len(args) > 0 {
		name, ok := strings.CutPrefix(args[0], "-")
		args = args[1:]
		name = strings.TrimPrefix(name, "-")
		if !ok || name == "" {
			break // as the package flag does
		}
		name, value, hasValue := strings.Cut(name, "=")
		if name == "dev" || name == "dev-connect" {
			if value == "false" {
				continue
			}
			return nil, nil, fmt.Errorf("the agent runs with -%s, which keeps nothing: that is no cluster to take over", name)
		}
		a, known := agentArguments[name]
		if !hasValue && a.kind != "bool" {
			switch {
			case !known && name != "config" && (len(args) == 0 || strings.HasPrefix(args[0], "-")):
				// Nobody here knows if it has a value. Such a word is rather the next argument.
			case len(args) == 0:
				return nil, nil, fmt.Errorf("the argument -%s of the agent has no value", name)
			default:
				value, args = args[0], args[1:]
			}
		}
		switch {
		case name == "config":
			if !path.IsAbs(value) && !isWindowsPath(value) {
				value = joinDir(dir, value)
			}
			configs = append(configs, value)
			continue
		case !known || a.key == "":
			settings["the argument -"+name] = value
			if !known {
				unknown = name
			}
			continue
		}
		switch a.kind {
		case "bool":
			b, err := strconv.ParseBool(value)
			if err != nil && hasValue {
				return nil, nil, fmt.Errorf("the argument -%s of the agent is neither true nor false", name)
			}
			set(a.key, b || !hasValue)
		case "int":
			n, err := strconv.Atoi(value)
			if err != nil {
				return nil, nil, fmt.Errorf("the argument -%s of the agent is no whole number", name)
			}
			set(a.key, n)
		case "list":
			set(a.key, []string{value})
		case "commas":
			set(a.key, strings.Split(value, ","))
		case "pairs":
			k, v, _ := strings.Cut(value, "=")
			set(a.key+"\x00"+k, v)
		default:
			set(a.key, value)
		}
	}
	if unknown != "" && len(configs) == 0 {
		return nil, nil, fmt.Errorf("the agent has the argument -%s, which this program does not know, and no configuration was found among the others", unknown)
	}
	if len(settings) == 0 {
		return configs, nil, nil
	}
	data, err := json.Marshal(settings)
	if err != nil {
		return nil, nil, err
	}
	return configs, &ConfigFile{Path: argumentsFile, Data: data}, nil
}

func isWindowsPath(p string) bool { return len(p) > 2 && p[1] == ':' || strings.HasPrefix(p, `\\`) }

// joinDir is a path in a directory of a node.
func joinDir(dir, name string) string {
	if isWindowsPath(dir) {
		return strings.TrimRight(dir, `\/`) + `\` + name
	}
	return path.Join(dir, name)
}

// listLinux asks what a path of a node is, and which files a directory has. A
// directory in it does not count, as the agent does not read it.
func listLinux(p string) string {
	return "norca_path=" + connector.ShellQuote(p) + `
if [ -d "$norca_path" ]; then
  echo directory
  for norca_file in "$norca_path"/* "$norca_path"/.[!.]*; do
    if [ -f "$norca_file" ]; then echo "in ${norca_file##*/}"; fi
  done
elif [ -e "$norca_path" ]; then
  echo file
fi
echo norca-end`
}

// dataNamesLinux asks for the names of all that is in a directory.
func dataNamesLinux(p string) string {
	return "norca_data=" + connector.ShellQuote(p) + `
for norca_file in "$norca_data"/* "$norca_data"/.[!.]*; do
  if [ -e "$norca_file" ] || [ -L "$norca_file" ]; then echo "in ${norca_file##*/}"; fi
done
echo norca-end`
}

func dataNamesWindows(p string) string {
	return "$norca_data = " + connector.PSQuote(p) + `
if (Test-Path -LiteralPath $norca_data) { Get-ChildItem -Force -LiteralPath $norca_data | ForEach-Object { "in $($_.Name)" } }
'norca-end'`
}

func listWindows(p string) string {
	return "$p = " + connector.PSQuote(p) + `
if (Test-Path -PathType Container -LiteralPath $p) { 'directory'; Get-ChildItem -File -Force -LiteralPath $p | ForEach-Object { "in $($_.Name)" } }
elseif (Test-Path -LiteralPath $p) { 'file' }
'norca-end'`
}
