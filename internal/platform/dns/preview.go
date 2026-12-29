// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package dns

import (
	"fmt"
	"strings"
	"sync"
)

// readOnly are the places where the functions of consul_dns.sh write, each
// with what stands there in a preview. The rest of the text is the same, so
// that a preview decides as the script does. The files of its temporary
// directory become variables: a preview puts nothing on the node.
var readOnly = []struct{ writes, reads string }{
	// The temporary directory.
	{`  if ! ncd_tmp=$(mktemp -d 2>/dev/null); then
    ncd_error "could not make a temporary directory"
    return 1
  fi
`, ""},
	{`  rm -rf "$ncd_tmp"
`, ""},
	// A text in place of a file: the first argument of ncd_same and the third
	// of ncd_put.
	{`ncd_sum1=$(sha256sum <"$1")`, `ncd_sum1=$(printf '%s\n' "$1" | sha256sum)`},
	// The changes of ncd_put, ncd_remove and ncd_restart.
	{`  ncd_dir=$(dirname "$ncd_dst")
  if mkdir -p "$ncd_dir" && cp "$3" "$ncd_dst.norca-new" && chmod "$2" "$ncd_dst.norca-new" &&
    mv -f "$ncd_dst.norca-new" "$ncd_dst"; then
`, "  if true; then\n"},
	{`  rm -f "$ncd_dst.norca-new"
`, ""},
	{`if rm -f "$ncd_root$1"; then`, "if true; then"},
	{`if ncd_out=$(rc-service "$1" restart 2>&1); then`, "if true; then"},
	{`elif ncd_out=$(systemctl restart "$1" 2>&1); then`, "elif true; then"},
	{`$(printf '%s' "$ncd_out" | tr '\n' ' ')`, ""},
	// What the script says after the restart of docker.
	{`ncd_say "warn docker was restarted to read the dns of $ncd_daemon_json: its running containers were restarted unless live-restore is on"`,
		`ncd_say "warn docker restarts to read the dns of $ncd_daemon_json: its running containers restart too, unless live-restore is on"`},
	// daemon.json.
	{`  printf '{\n  "dns": ["%s"]\n}\n' "$ncd_bridge_addr" >"$ncd_tmp/daemon.json"
`, `  ncd_json=$(printf '{\n  "dns": ["%s"]\n}\n' "$ncd_bridge_addr")
`},
	{`ncd_same "$ncd_tmp/daemon.json" "$ncd_dj"`, `ncd_same "$ncd_json" "$ncd_dj"`},
	{`if jq --arg a "$ncd_bridge_addr" '.dns = [$a]' "$ncd_dj" >"$ncd_tmp/daemon.json" 2>/dev/null; then`,
		`if ncd_json=$(jq --arg a "$ncd_bridge_addr" '.dns = [$a]' "$ncd_dj" 2>/dev/null); then`},
	{`if python3 -c "$ncd_py" "$ncd_dj" "$ncd_bridge_addr" "$ncd_tmp/daemon.json" 2>/dev/null; then`,
		`if ncd_json=$(python3 -c "$ncd_py" "$ncd_dj" "$ncd_bridge_addr" /dev/stdout 2>/dev/null); then`},
	{`ncd_put "$ncd_daemon_json" 0644 "$ncd_tmp/daemon.json"`, `ncd_put "$ncd_daemon_json" 0644 "$ncd_json"`},
	// docker0 and the command line of dnsmasq. With pipefail a pipe fails when its
	// reader ends early, so awk and grep read all here.
	{`  ip -4 -o addr show dev docker0 >"$ncd_tmp/docker0" 2>/dev/null || :
  ncd_bridge=$(awk '{ for (i = 1; i < NF; i++) if ($i == "inet") { print $(i + 1); exit } }' "$ncd_tmp/docker0") ||`,
		`  ncd_text=$(ip -4 -o addr show dev docker0 2>/dev/null) || :
  ncd_bridge=$(printf '%s\n' "$ncd_text" | awk '{ for (i = 1; i < NF && !n; i++) if ($i == "inet") { print $(i + 1); n = 1 } }') ||`},
	{`  ncd_dnsmasq_cmdline >"$ncd_tmp/dnsmasq-cmdline"
  grep -Eq -- "$1" "$ncd_tmp/dnsmasq-cmdline"
`, `  ncd_text=$(ncd_dnsmasq_cmdline) || :
  printf '%s\n' "$ncd_text" | grep -E -- "$1" >/dev/null
`},
	// The files of the resolvers.
	{`  {
    printf '; Managed by`, `  ncd_text_anchor=$(
    printf '; Managed by`},
	{`  } >"$ncd_tmp/anchor"
  {
`, `  )
  ncd_text_dropin=$(
`},
	{`  } >"$ncd_tmp/dropin"
`, "  )\n"},
	{`"$ncd_tmp/anchor" ||`, `"$ncd_text_anchor" ||`},
	{`"$ncd_tmp/dropin" ||`, `"$ncd_text_dropin" ||`},
	{`ncd_write_dnsmasq() {
  {
`, `ncd_write_dnsmasq() {
  ncd_text=$(
`},
	{`  } >"$ncd_tmp/dnsmasq"
`, "  )\n"},
	{`"$ncd_tmp/dnsmasq" ||`, `"$ncd_text" ||`},
}

// previewScript is consul_dns.sh and its call without the writes: it prints
// the lines that the script would print now. The comments are left out, as
// the whole text is one command. It panics when a change of the script did not
// change readOnly too, which every test of the package sees.
var previewScript = sync.OnceValue(func() string {
	text := functions
	for _, r := range readOnly {
		if n := strings.Count(text, r.writes); n != 1 {
			panic(fmt.Sprintf("consul_dns.sh has this text %d times, not once: %s", n, r.writes))
		}
		text = strings.Replace(text, r.writes, r.reads, 1)
	}
	var b strings.Builder
	for line := range strings.SplitSeq(text, "\n") {
		if t := strings.TrimSpace(line); t == "" || strings.HasPrefix(t, "#") {
			continue
		}
		if strings.Contains(line, "ncd_tmp") {
			panic("consul_dns.sh writes a file that readOnly does not have: " + line)
		}
		b.WriteString(line + "\n")
	}
	return b.String() + "norca_consul_dns"
})
