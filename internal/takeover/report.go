// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package takeover

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
)

// reportWriter writes the parts of IMPORT.md. No secret goes into it.
type reportWriter struct{ b strings.Builder }

func (r *reportWriter) write(s string) { r.b.WriteString(s) }

func (r *reportWriter) String() string { return r.b.String() }

func (r *reportWriter) part(title string) { r.write("\n## " + title + "\n\n") }

func (r *reportWriter) text(s string) { r.write(s + "\n") }

func (r *reportWriter) item(format string, args ...any) {
	r.write("- " + strings.ReplaceAll(strings.TrimSpace(fmt.Sprintf(format, args...)), "\n", "\n  ") + "\n")
}

// inShell is a word of a command line, in quotes when it needs them.
func inShell(s string) string {
	if strings.ContainsFunc(s, func(c rune) bool {
		return !strings.ContainsRune("-_.", c) && (c < '0' || c > '9') && (c < 'A' || c > 'Z') && (c < 'a' || c > 'z')
	}) {
		return connector.ShellQuote(s)
	}
	return s
}

// longestValue is how much of a value a line shows.
const longestValue = 200

// inCode is a text as code, whatever signs it has.
func inCode(s string) string {
	fence := "`"
	for strings.Contains(s, fence) {
		fence += "`"
	}
	if len(fence) > 1 || s == "" {
		s = " " + s + " "
	}
	return fence + s + fence
}

// shown is the value of a line, short and without line breaks.
func (r Rest) shown() string {
	if r.Secret {
		return "a value is there, which this file does not show"
	}
	v := r.Value
	if strings.ContainsFunc(v, func(c rune) bool { return c < ' ' || c == 0x7f }) {
		v = strconv.Quote(v)
	}
	if utf8.RuneCountInString(v) > longestValue {
		v = string([]rune(v)[:longestValue]) + "..."
	}
	return inCode(v)
}

// sameRest is a line that some nodes have together. Its Rest is that of the first one.
type sameRest struct {
	Rest

	nodes []string
}

// together puts the equal lines of the nodes together, in the order in which they come. Two
// secrets with one key are one line, as nobody sees that they differ.
func together(rest []Rest) []*sameRest {
	type line struct {
		key, value string
		secret     bool
	}
	var res []*sameRest
	at := map[line]*sameRest{}
	for _, r := range rest {
		l := line{r.Key, r.Value, r.Secret}
		if r.Secret {
			l.value = ""
		}
		if at[l] == nil {
			at[l] = &sameRest{Rest: r}
			res = append(res, at[l])
		}
		if s := at[l]; !slices.Contains(s.nodes[max(0, len(s.nodes)-1):], r.Node) { // the lines of a node follow each other
			s.nodes = append(s.nodes, r.Node)
		}
	}
	return res
}

// someNodes names the first ones of many nodes.
func someNodes(names []string) string {
	const most = 5
	if len(names) <= most {
		return strings.Join(names, ", ")
	}
	return fmt.Sprintf("%s and %d more", strings.Join(names[:most], ", "), len(names)-most)
}

// lines writes the settings of the nodes.
func (r *reportWriter) lines(rest []Rest) {
	for _, s := range together(rest) {
		what := inCode(s.Key) + " = " + s.shown()
		if thing, ok := strings.CutPrefix(s.Key, "the "); ok { // no key, but a thing of the node
			what = thing
			if s.Value != "" {
				what += ": " + s.shown()
			}
		}
		if s.File != "" {
			what += " (" + inCode(s.File)
			if s.Line > 0 {
				what += fmt.Sprintf(", line %d", s.Line)
			}
			what += ")"
		}
		r.item("%s on %s", what, someNodes(s.nodes))
	}
}

// some are the lines for which is is true.
func some(rest []Rest, is func(r Rest) bool) []Rest {
	return slices.DeleteFunc(slices.Clone(rest), func(r Rest) bool { return !is(r) })
}

// report is the text of IMPORT.md.
func (w *writer) report() string {
	r, c := &reportWriter{}, w.cluster
	if w.res.NoCAKey != "" {
		r.text("No node can be added to this cluster with this directory until its CA is replaced with `norca-deployer pki rotate-ca --lost-key`, because there is no key of the CA.\n")
	}
	r.text("# Import of the region " + c.Region + "\n")
	r.text("`norca-deployer import` read this cluster and changed nothing. The plan is `" + PlanFile + "`, with its nodes in `" + inventoryDir + "/" + c.Region + "/`. " +
		"The secrets in `certs/` and `.norca-deployer/` are encrypted with your master key. Keep that key, and make a backup of this directory.")

	r.part("What to do now")
	r.text("1. Read this file. Put what you want to keep into the plan.")
	r.text("2. In this directory and with the same master key, run `norca-deployer plan -c " + PlanFile + "` until it shows only what you expect. It changes nothing.")
	limit := ""
	if clients := w.plan.Inventory.Clients; len(clients) > 0 {
		limit = " --limit " + inShell(clients[0].Hostname)
		r.text("3. Take over one node first: `norca-deployer apply -c " + PlanFile + limit + "`.")
		r.text("4. When this node is healthy, run `norca-deployer apply -c " + PlanFile + "`.")
	} else {
		r.text("3. Run `norca-deployer apply -c " + PlanFile + "`.")
	}

	r.part("What cannot be done")
	w.cannot(r)

	r.part("What an apply would change")
	w.differences(r)

	w.directories(r)

	gone := func(r Rest) bool { return !r.Added && r.Kept == "" && r.To == "" }
	w.settings(r, "Secrets that are not in the plan",
		"The deployer cannot keep these values encrypted in the plan, or their names only look like those of secrets. An apply removes them from the nodes. "+
			"If a node needs one, write it into the plan before the first apply.",
		some(w.rest, func(r Rest) bool { return gone(r) && r.Secret }))
	w.settings(r, "Settings without a place in the plan",
		"An apply removes these settings, or gives them the value of the plan. A name of a certificate goes when the deployer issues the next one.",
		some(w.rest, func(r Rest) bool { return gone(r) && !r.Secret }))
	w.settings(r, "Settings that an apply adds",
		"These nodes do not have these settings today. Most other nodes have them, or the deployer always writes them.",
		some(w.rest, func(r Rest) bool { return r.Added }))
	w.settings(r, "Settings in extra",
		"The plan has no key for these settings, so they are in `extra` as they are. An apply keeps them.",
		some(w.rest, func(r Rest) bool { return r.Kept != "" }))

	r.part("What was in the lost state")
	w.lost(r)

	r.part("The objects of the cluster")
	r.item("Namespaces, ACL policies, node pools, Variables and jobs are not in the plan, and an apply does not change them. `norca-deployer workbook import` writes them as the files of a workbook.")
	r.item("An apply creates the namespace `norca-system` if it is not there.")
	w.releases(r)
	w.nodeScaling(r)

	r.part("What nobody looked at")
	r.item("libvirt on the hosts: the section `libvirt` of a plan")
	r.item("programs that are no part of Norca: `programs`")
	r.item("the rights on the directories of Windows nodes, which an apply sets")
	r.item("packages, scripts, kernel settings, firewall rules and `/etc/hosts`: `host_packages`, `scripts`, `tuning`, `hosts`")

	if len(c.Notes) > 0 {
		r.part("Notes")
		for _, n := range c.Notes {
			r.item("%s", n)
		}
	}
	return r.String()
}

// directories names the directories that the plan does not take from the nodes (nodePlan.share).
func (w *writer) directories(r *reportWriter) {
	moved := some(w.rest, func(r Rest) bool { return r.To != "" })
	if len(moved) == 0 {
		return
	}
	r.part("Directories that change")
	r.text("Other programs can use these directories too, as far as an import can see. An apply would close them for all users but root, or `purge_data` would delete them. " +
		"So the plan has other directories, and an apply writes the program, the configuration and the certificates there. It moves and deletes nothing. " +
		"Before the first apply, copy what the nodes still need, for example the network files and the plugins of CNI. " +
		"After it, delete the old files of Norca by hand: some of them have secrets.\n")
	for _, s := range together(moved) {
		r.item("%s: %s becomes %s on %s", inCode(s.Key), inCode(s.Value), inCode(s.To), someNodes(s.nodes))
	}
}

func (w *writer) settings(r *reportWriter, title, text string, rest []Rest) {
	if len(rest) > 0 {
		r.part(title)
		r.text(text + "\n")
		r.lines(rest)
	}
}

func (w *writer) cannot(r *reportWriter) {
	if w.res.NoCAKey != "" {
		r.item("Nobody can issue a certificate, because the key of the CA is missing: %s. An apply that needs a new certificate stops before it changes something. "+
			"If you find the key, write it to `certs/norca-ca-key.pem`.", w.res.NoCAKey)
		if w.plan.Security.VerifyHTTPSClient {
			r.item("An apply needs a client certificate for this computer too, because the HTTP API of the servers asks for one. So begin the rotation of the CA before the first apply.")
		}
	}
	if !w.plan.Security.TLSEnabled {
		r.item("The cluster runs without TLS. An apply cannot turn TLS on one node after the other.")
	}
	if left := w.res.LeftOut; len(left) > 0 {
		r.item("%s not read, and so not in the plan: %s. The reasons are in `%s/%s/clients.hcl`. Repair them and import the cluster again. If you take the `#` away there instead, an apply gives them only the settings that you write.",
			counted(len(left), "node was", "nodes were"), someNodes(left), inventoryDir, w.cluster.Region)
	}
	if acl := w.plan.Security.ACL; acl != nil && acl.Enabled && w.options.Token == "" {
		r.item("The cluster has ACLs, and no token was given. An apply skips the steps that need one.")
	}
	r.item("A new node gets no CNI plugins, because the plan has `cni.install = false`. With `true`, an apply installs the plugins of the plan on all nodes.")
}

func (w *writer) differences(r *reportWriter) {
	switch {
	case w.broken != nil:
		r.text("The plan has to be completed by hand, and so the nodes were not compared with it. The reason is:\n")
		r.fenced(w.res.NoProof)
		return
	case w.res.NoProof != "":
		r.text("The nodes were not compared with the plan, or not all of them. The reason is:\n")
		r.fenced(w.res.NoProof)
		if w.res.Proof == "" {
			return
		}
		r.text("")
	}
	r.text("This is the output of `plan` at the end of the import. A new unit file of the service and another order of the keys in `norca.hcl` are usual.\n")
	r.fenced(w.res.Proof)
}

// fenced writes a text as a block of code.
func (r *reportWriter) fenced(text string) {
	fence := "```"
	for strings.Contains(text, fence) {
		fence += "`"
	}
	r.text(fence + "text\n" + strings.Trim(text, "\n") + "\n" + fence)
}

// lost names what the state of an earlier deployer had and no node has.
func (w *writer) lost(r *reportWriter) {
	if w.cluster.LinkCA {
		r.item("The link root of the region links. This region has a link CA that it signed. Without the root nobody can renew that link CA, and no region can be added. If you have the root, name it in `security.region_links.ca`.")
	}
	if slices.ContainsFunc(w.rest, func(r Rest) bool { return r.Key == "server.backup.signing.key_file" }) {
		r.item("The key that signs the backups. The servers sign with a copy of it. Bring that key to this directory and name it in `backup.signing.key_file` before the first apply, because an apply of a plan without a key deletes it from the servers.")
	}
	r.item("The libvirt CA, if VM hosts of this cluster migrate machines over TLS. Without it an apply with `libvirt.migration` makes a new one.")
	r.item("The secrets that `!generate:` and `!nkey-seed:` made. The cluster still has them as secrets or Variables, but a new apply of such a section makes other ones.")
}

func (w *writer) releases(r *reportWriter) {
	c := w.cluster
	if len(c.Releases) > 0 {
		r.part("Releases of Rigger")
		r.text("A release belongs to what installed it, and its source is not in the cluster. The plan has no `rigger` section. These releases are there:\n")
		for _, one := range c.Releases {
			owner := "nobody owns it"
			if one.Owner != "" {
				owner = "its owner is " + one.Owner
			}
			r.item("%s in the namespace %s: %s", inCode(one.Name), inCode(one.Namespace), owner)
		}
	}
	if len(c.Bindings) > 0 {
		r.part("GitOps bindings")
		r.text("The bindings of a GitOps daemon are in the plan of that daemon, and nobody can read them from the cluster. They have these status Variables. Bindings of `norca-gitops` are objects of the cluster and go on working.\n")
		for _, b := range c.Bindings {
			r.item("%s", inCode(b))
		}
	}
}

func (w *writer) nodeScaling(r *reportWriter) {
	var scaled []string
	for _, n := range w.cluster.Nodes {
		if n.Scaled {
			scaled = append(scaled, n.Name)
		}
	}
	if len(scaled) == 0 && w.cluster.Scaling == nil {
		return
	}
	r.part("Node scaling")
	if len(scaled) > 0 {
		r.text(fmt.Sprintf("Node scaling made %s: %s. They are not in the plan, and an apply leaves them alone.\n", counted(len(scaled), "machine", "machines"), someNodes(scaled)))
	}
	r.text("`" + PlanFile + "` has the section `node_scaling` as a comment. It has the values that the cluster knows. " +
		"The settings of the machines are in the item `agent_config` of the bootstrap Variable, and this section needs them in `node_scaling.client`. " +
		"It needs a node CA in `certs/` too, which `norca-deployer pki issue-node-ca` makes. Until then the Variable stays as it is.")
}

func counted(n int, one, many string) string {
	if n == 1 {
		many = one
	}
	return fmt.Sprintf("%d %s", n, many)
}
