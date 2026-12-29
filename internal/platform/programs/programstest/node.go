// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

// Package programstest is a node for the tests of the package programs and of
// its callers: it answers the commands of programs without a shell. The
// commands themselves are tested with real shells in the package programs.
package programstest

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"regexp"
	"strings"
)

// Node is what the commands find and change on a node.
type Node struct {
	Windows bool
	// Files are the files, shared with the connector of the test.
	Files map[string][]byte
	// Links are links with what they lead to.
	Links map[string]string
	// Unsafe are directories that others can change, with what is wrong.
	Unsafe map[string]string
	// Running are the programs that Windows cannot delete.
	Running map[string]bool
	// Rights are the files that the deployer gave their rights.
	Rights map[string]bool
	// Dirs are the directories for programs that the node has: those that
	// the commands made, and those that a test sets before.
	Dirs map[string]bool
	// Calls are the calls of the commands, in their order.
	Calls []string
}

// New is an empty node with the files of a connector.
func New(windows bool, files map[string][]byte) *Node {
	return &Node{Windows: windows, Files: files, Links: map[string]string{}, Unsafe: map[string]string{},
		Running: map[string]bool{}, Rights: map[string]bool{}, Dirs: map[string]bool{}}
}

var (
	callRe = regexp.MustCompile(`(?m)^([a-z_]+)((?: '(?:[^']|''|'\\'')*')+)$`)
	argRe  = regexp.MustCompile(`'((?:[^']|''|'\\'')*)'`)
)

// Execute answers a command; handled is false for one of another package. It
// is a Handler of a connector.FakeConnector.
func (n *Node) Execute(cmd string) (out string, err error, handled bool) {
	calls := callRe.FindAllStringSubmatch(cmd, -1)
	if len(calls) == 0 || !strings.Contains(cmd, "programs") && !n.Windows {
		return "", nil, false
	}
	var b strings.Builder
	for _, c := range calls {
		var args []string
		for _, a := range argRe.FindAllStringSubmatch(c[2], -1) {
			args = append(args, strings.NewReplacer(`'\''`, "'", "''", "'").Replace(a[1]))
		}
		line, ok, known := n.call(c[1], args)
		if !known {
			return "", nil, false
		}
		n.Calls = append(n.Calls, c[1]+" "+strings.Join(args, " "))
		b.WriteString(line + "\n")
		if !ok {
			return b.String(), errors.New("exit status 1"), true
		}
	}
	return b.String(), nil, true
}

func (n *Node) call(name string, args []string) (line string, ok, known bool) {
	sep, ext := "/", ""
	if n.Windows {
		sep, ext = `\`, ".exe"
	}
	var file, upload string
	if len(args) > 1 {
		file, upload = args[0]+sep+args[1]+ext, args[0]+sep+"."+args[1]+ext+".norca-new"
	}
	_, isFile := n.Files[file]
	switch name {
	case "real_dir":
		real, bad := n.resolve(args[1], sep)
		if args[0] == "checked" && bad != "" {
			return "error " + bad, false, true
		}
		if n.Windows {
			real = base64.StdEncoding.EncodeToString([]byte(real))
		}
		return args[0] + " " + real, true, true
	case "dir_state":
		if n.Dirs[args[0]] {
			return "dir ok", true, true
		}
		return "dir none", true, true
	case "file_state":
		old := "-"
		if _, ok := n.Files[file+".old"]; ok {
			old = "old"
		}
		switch {
		case n.Links[file] != "":
			return "file link - - " + old, true, true
		case !isFile:
			return "file none - - " + old, true, true
		}
		rights := "other"
		if n.Rights[file] {
			rights = "ok"
		}
		return "file program " + digest(n.Files[file]) + " " + rights + " " + old, true, true
	case "make_dir":
		// On Windows it tests the files in the directory.
		for f := range n.Files {
			if n.Windows && strings.HasPrefix(f, args[0]+sep) && !n.Rights[f] && !strings.Contains(f, ".norca-new") {
				return "error " + f + " can be changed by Users", false, true
			}
		}
		if !n.Dirs[args[0]] {
			n.Dirs[args[0]] = true
			return "dir made", true, true
		}
	case "own":
		n.Rights[file] = true
	case "clean":
		delete(n.Files, upload)
		n.erase(file + ".old")
	case "place":
		if digest(n.Files[upload]) != args[2] {
			delete(n.Files, upload)
			return "error " + args[1] + " did not arrive whole", false, true
		}
		if n.Running[file] {
			n.Files[file+".old"], n.Running[file+".old"], n.Running[file] = n.Files[file], true, false
			n.Rights[file+".old"] = n.Rights[file]
		}
		n.Files[file], n.Rights[file] = n.Files[upload], true
		delete(n.Files, upload)
		return "log program " + file + " installed", true, true
	case "remove":
		if n.Running[file] {
			return "warn " + file + " still runs\nremove kept", true, true
		}
		delete(n.Files, file)
		delete(n.Files, upload)
		n.erase(file + ".old")
		return "log program " + file + " deleted\nremove done", true, true
	case "dir_names":
		if !n.Dirs[args[0]] {
			return "", true, true
		}
		return strings.Join(append([]string{"dir there"}, n.names(args[0]+sep)...), "\nname "), true, true
	case "remove_dir":
		if len(n.names(args[0]+sep)) == 0 {
			delete(n.Dirs, args[0])
		}
	case "remove_record":
		delete(n.Files, args[0])
	case "move_record":
		n.Files[args[0]] = n.Files[args[0]+".norca-new"]
		delete(n.Files, args[0]+".norca-new")
		delete(n.Rights, args[0])
	case "own_file":
		n.Rights[args[0]] = true
	case "check_record", "secure_dir", "discard":
		if bad := n.Unsafe[args[0]]; bad != "" {
			return "error " + args[0] + " " + bad, false, true
		}
	default:
		return "", false, false
	}
	return "", true, true
}

// names are the names of the files in a directory, which ends with a separator.
func (n *Node) names(dir string) []string {
	var res []string
	for f := range n.Files {
		if name, ok := strings.CutPrefix(f, dir); ok {
			res = append(res, name)
		}
	}
	return res
}

func (n *Node) erase(file string) {
	if !n.Running[file] {
		delete(n.Files, file)
	}
}

// resolve follows the links of a path and finds the first unsafe directory.
func (n *Node) resolve(p, sep string) (real, bad string) {
	rest := strings.Split(p, sep)
	for len(rest) > 0 {
		real += sep + rest[0]
		rest = rest[1:]
		real = strings.TrimPrefix(strings.ReplaceAll(real, sep+sep, sep), map[bool]string{true: sep}[n.Windows])
		if to := n.Links[real]; to != "" {
			rest, real = append(strings.Split(to, sep), rest...), ""
			continue
		}
		if why := n.Unsafe[real]; why != "" && bad == "" {
			bad = real + " " + why
		}
	}
	return real, bad
}

func digest(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
