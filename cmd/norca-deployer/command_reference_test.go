// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

var updateReference = flag.Bool("update", false, "rewrite doc/commands.md from the commands of the program")

// The part of the page that no command knows about itself.
const referenceIntro = `# Command Reference

<!-- description: Every command of norca-deployer with its parameters, the flags that all commands share, and the exit codes. -->

<!-- Do not edit this page. It comes from the help texts in cmd/norca-deployer. Write it again with:
     make commands -->

This page has every command of ` + "`norca-deployer`" + ` and every flag. The program prints the same texts with ` + "`--help`" + `, for example ` + "`norca-deployer apply --help`" + `.

## Global flags

Every command takes these flags:

%sYou can also give the master key in the environment variable ` + "`NORCA_DEPLOYER_SECRET_KEY`" + `. Most commands of ` + "`workbook`" + ` have a ` + "`--config`" + ` of their own, which names the startup configuration of the workbook. They do not take ` + "`-c`" + `.

A flag without a type is a switch. Write ` + "`--flag=false`" + ` to turn it off. If the text says that a flag can be repeated, or its type is ` + "`strings`" + `, it takes more than one value. A flag of the type ` + "`strings`" + ` also takes a list with commas.

## Exit codes

| Code | Meaning |
| --- | --- |
| ` + "`0`" + ` | Success |
| ` + "`1`" + ` | A failure while the command ran |
| ` + "`2`" + ` | A wrong command line (an unknown command or flag, a missing argument), changes that a command with ` + "`--detailed-exitcode`" + ` found, files that ` + "`workbook fmt --check`" + ` wants to format, or a warning or an error that ` + "`status`" + ` found |
| ` + "`3`" + ` | Nothing was applied, or an ` + "`apply`" + ` will stop: ` + "`plan --detailed-exitcode`" + ` found that an ` + "`apply`" + ` will stop, a check blocked a run of a workbook, or ` + "`gitops run`" + ` did not run a binding, for example because it is paused ([gitops run](gitops.md#gitops-run)) |
| ` + "`4`" + ` | A run of a workbook failed, and the rollback after it failed too. Look at the cluster before you go on |
| ` + "`130`" + ` | The command was interrupted (Ctrl-C) and stopped between two steps |

Errors go to stderr as ` + "`[ERROR] ...`" + `. A command with ` + "`-o json`" + ` prints a JSON document on stdout for scripts, which has the error too.

## All commands

`

// flagGroup is a set of flags that the commands below one command share. They are described once, and
// each command names those it takes.
type flagGroup struct {
	parent, title, intro string
	names                []string
	seen                 map[string]string // the row of each flag, as most of the commands have it
}

func newFlagGroups() []*flagGroup {
	api := []string{
		"server", "norca-token-env", "norca-ca-cert", "norca-client-cert", "norca-client-key",
		"norca-insecure-skip-tls-verify",
	}
	return []*flagGroup{
		{
			parent: "gitops",
			title:  "Flags of the GitOps commands",
			intro:  "Most commands of `gitops` ask the servers of the cluster. They take these flags, or some of them:",
			names:  append([]string{"object", "workbook-config"}, api...),
			seen:   map[string]string{},
		},
		{
			parent: "workbook",
			title:  "Flags of the workbook commands",
			intro:  "The commands of `workbook` take these flags, or some of them:",
			names: append([]string{
				"dir", "config", "region", "namespace", "stack", "key-file", "values-dir", "values-env", "deploy-plan",
				"placement", "proxy",
			}, api...),
			seen: map[string]string{},
		},
	}
}

// has tells whether c is a command below the parent of the group.
func (g *flagGroup) has(c *cobra.Command) bool {
	return strings.HasPrefix(commandName(c), g.parent+" ")
}

var (
	// A key of the plan such as metadata.region, or a file such as .norca-deployer.key.
	keyOrFile = regexp.MustCompile(`^\.?[a-z][a-z_-]*(\.[a-z][a-z_-]*)+$|^\.[a-z][a-z_-]+$`)
	// The commands with two words, which nobody takes for ordinary words.
	twoWords = map[string]bool{}
)

func init() {
	for _, c := range referenceCommands(newRootCmd()) {
		if name := commandName(c); strings.Count(name, " ") == 1 {
			twoWords[name] = true
		}
	}
}

// proseCode writes a line of a help text as Markdown: what looks like code gets backticks, so that
// no character of it means something else there.
func proseCode(text string) string {
	const opening, closing = `("'`, `.,;:)"'`
	words := strings.Fields(text)
	var out []string
	for i := 0; i < len(words); i++ {
		w := words[i]
		start := len(w) - len(strings.TrimLeft(w, opening))
		if i+1 < len(words) {
			next := strings.TrimRight(words[i+1], closing)
			if twoWords[w[start:]+" "+next] {
				out = append(out, w[:start]+"`"+w[start:]+" "+next+"`"+words[i+1][len(next):])
				i++
				continue
			}
		}
		end := len(strings.TrimRight(w, closing))
		if start < end && w[start] == '!' { // !enc:v1:... ends with what is punctuation elsewhere
			end = len(strings.TrimRight(w, `,;)"'`))
		}
		if start >= end {
			out = append(out, w)
			continue
		}
		core := w[start:end]
		isCode := strings.HasPrefix(core, "-") && len(core) > 1 || strings.ContainsAny(core, "<>_*|{}[]=/@!$") ||
			keyOrFile.MatchString(core) && core != "e.g" && core != "i.e"
		isCode = isCode && core != "="
		if isCode {
			w = w[:start] + "`" + core + "`" + w[end:]
		}
		out = append(out, w)
	}
	return strings.Join(out, " ")
}

// helpMarkdown writes the long help text of a command as Markdown: the lines of a paragraph become
// one line, and indented lines a code block.
func helpMarkdown(text string) string {
	var b strings.Builder
	var paragraph, block []string
	flush := func() {
		if len(paragraph) > 0 {
			b.WriteString(proseCode(strings.Join(paragraph, " ")) + "\n\n")
		}
		if len(block) > 0 {
			b.WriteString("```text\n" + strings.Join(block, "\n") + "\n```\n\n")
		}
		paragraph, block = nil, nil
	}
	for line := range strings.Lines(strings.TrimSpace(text)) {
		line = strings.TrimRight(line, " \n")
		indented := strings.HasPrefix(line, "  ")
		if line == "" || indented && len(paragraph) > 0 || !indented && len(block) > 0 {
			flush()
		}
		switch {
		case indented:
			block = append(block, strings.TrimPrefix(line, "  "))
		case line != "":
			paragraph = append(paragraph, line)
		}
	}
	flush()
	return b.String()
}

func flagRow(f *pflag.Flag) string {
	kind, usage := pflag.UnquoteUsage(f)
	name := "--" + f.Name
	if f.Shorthand != "" {
		name = "-" + f.Shorthand + ", " + name
	}
	if f.Value.Type() != "bool" {
		name += " <" + strings.TrimSuffix(kind, "Array") + ">"
	}
	usage = strings.ReplaceAll(proseCode(usage), "|", `\|`)
	switch f.DefValue {
	case "", "0", "false", "[]", "0s":
	default:
		usage += ". Default: `" + f.DefValue + "`"
	}
	return fmt.Sprintf("| `%s` | %s |\n", name, usage)
}

func flagTable(rows []string) string {
	return "| Flag | Description |\n| --- | --- |\n" + strings.Join(rows, "") + "\n"
}

// flagsMarkdown describes the flags of one command. Those of a group are only named, if the command
// has the same text and default for them.
func flagsMarkdown(c *cobra.Command, groups []*flagGroup) string {
	var rows, shared []string
	taken := make([][]string, len(groups))
	c.LocalNonPersistentFlags().VisitAll(func(f *pflag.Flag) {
		if f.Hidden || f.Name == "help" {
			return
		}
		row := flagRow(f)
		for i, g := range groups {
			if g.has(c) && slices.Contains(g.names, f.Name) && g.seen[f.Name] == row {
				taken[i] = append(taken[i], "`--"+f.Name+"`")
				return
			}
		}
		rows = append(rows, row)
	})
	for i, g := range groups {
		if len(taken[i]) > 0 {
			shared = append(shared, fmt.Sprintf("%s ([%s](#%s))", strings.Join(taken[i], ", "), g.title, anchor(g.title)))
		}
	}
	var out string
	if len(rows) > 0 {
		out = flagTable(rows)
	}
	if len(shared) > 0 {
		also := ""
		if len(rows) > 0 {
			also = "also "
		}
		out += "The command " + also + "takes " + strings.Join(shared, ", and ") + ".\n\n"
	}
	return out
}

// collect finds the text that most commands have for a flag of a group.
func (g *flagGroup) collect(commands []*cobra.Command) {
	for _, name := range g.names {
		count := map[string]int{}
		for _, c := range commands {
			if f := c.LocalNonPersistentFlags().Lookup(name); g.has(c) && f != nil {
				row := flagRow(f)
				count[row]++
				if count[row] > count[g.seen[name]] {
					g.seen[name] = row
				}
			}
		}
	}
}

func anchor(title string) string { return strings.ReplaceAll(strings.ToLower(title), " ", "-") }

func commandName(c *cobra.Command) string {
	return strings.TrimPrefix(c.CommandPath(), "norca-deployer ")
}

// referenceCommands are the commands below c that somebody can run, in the order of the help. The
// four shells of completion have texts of the library, so only completion itself is there.
func referenceCommands(c *cobra.Command) []*cobra.Command {
	var all []*cobra.Command
	for _, sub := range c.Commands() {
		if sub.Name() == "help" || sub.Hidden || sub.Deprecated != "" {
			continue
		}
		all = append(all, sub)
		if sub.Name() != "completion" {
			all = append(all, referenceCommands(sub)...)
		}
	}
	return all
}

func commandReference() string {
	root := newRootCmd()
	root.InitDefaultCompletionCmd()
	commands := referenceCommands(root)
	groups := newFlagGroups()
	for _, g := range groups {
		g.collect(commands)
	}

	var global []string
	root.PersistentFlags().VisitAll(func(f *pflag.Flag) { global = append(global, flagRow(f)) })
	var b strings.Builder
	fmt.Fprintf(&b, referenceIntro, flagTable(global))
	b.WriteString("| Command | Description |\n| --- | --- |\n")
	for _, c := range commands {
		name := commandName(c)
		fmt.Fprintf(&b, "| [`%s`](#%s) | %s |\n", name, anchor(name), strings.ReplaceAll(proseCode(c.Short), "|", `\|`))
	}
	b.WriteString("\n")
	for _, c := range commands {
		name := commandName(c)
		if c.Parent() == root {
			b.WriteString("## " + name + "\n\n")
		} else {
			b.WriteString("### " + name + "\n\n")
		}
		if name == "completion" {
			b.WriteString("Prints a script that lets a shell complete the commands and flags. The argument is the shell: `bash`, `zsh`, `fish` or " +
				"`powershell`. `norca-deployer completion <shell> --help` says how to load the script.\n\n" +
				"```sh\nnorca-deployer completion {bash | zsh | fish | powershell} [--no-descriptions]\n```\n\n")
			continue
		}
		text := c.Long
		if text == "" {
			text = strings.TrimSuffix(c.Short, ".") + "."
		}
		b.WriteString(helpMarkdown(text))
		if c.HasSubCommands() {
			b.WriteString("Its commands are:\n\n")
			for _, sub := range referenceCommands(c) {
				if sub.Parent() == c {
					fmt.Fprintf(&b, "- [`%s`](#%s)\n", commandName(sub), anchor(commandName(sub)))
				}
			}
			b.WriteString("\n")
		}
		// A command that only holds others prints its help and takes no flags
		if flags := flagsMarkdown(c, groups); !c.HasSubCommands() || flags != "" {
			b.WriteString("```sh\n" + c.UseLine() + "\n```\n\n" + flags)
		}
		for _, g := range groups {
			if g.parent != name {
				continue
			}
			var rows []string
			for _, flagName := range g.names {
				rows = append(rows, g.seen[flagName])
			}
			b.WriteString("### " + g.title + "\n\n" + g.intro + "\n\n" + flagTable(rows))
		}
	}
	return strings.TrimRight(b.String(), "\n") + "\n"
}

// The page of the commands has every command and flag of the program.
func TestCommandReference(t *testing.T) {
	path := filepath.Join("..", "..", "doc", "commands.md")
	got := commandReference()
	if *updateReference {
		if err := os.WriteFile(path, []byte(got), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if got == string(want) {
		return
	}
	gotLines, wantLines := strings.Split(got, "\n"), strings.Split(string(want), "\n")
	for i, line := range gotLines {
		if i >= len(wantLines) || line != wantLines[i] {
			old := "(the end of the page)"
			if i < len(wantLines) {
				old = wantLines[i]
			}
			t.Fatalf("doc/commands.md is not the one of the program. Write it again with:\n"+
				"  go test ./cmd/norca-deployer -run TestCommandReference -update\nline %d\n  page:    %s\n  program: %s", i+1, old, line)
		}
	}
	t.Fatalf("doc/commands.md has %d lines more than the program gives", len(wantLines)-len(gotLines))
}
