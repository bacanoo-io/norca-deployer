// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/crypto"
	"github.com/bacanoo-io/norca-deployer/internal/gitops"
	"github.com/bacanoo-io/norca-deployer/internal/state"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// Preview is what an apply would do on the nodes and in the cluster.
type Preview struct {
	Nodes   []NodePlan
	Cluster []ClusterChange
}

// ClusterChange is something that an apply would do after the nodes, over the API
// of the cluster. It has no secret.
type ClusterChange struct {
	// Kind is a connector.ChangeKind: create, update, delete; run for what each apply
	// looks at anew, which nobody compares before, and for a binding that it skips; and
	// unknown for what could not be compared this time. Or it is ClusterRefused.
	Kind string
	// Name is what changes, Detail says more. It starts with "not compared: " for
	// the kinds run and unknown, and with "an apply stops here: " for ClusterRefused.
	// Of what comes after that one it says at the end that an apply does not get
	// there.
	Name, Detail string
	// Leaves is the node that a decommission takes out of the cluster, with what goes from
	// its machine.
	Leaves *NodePlan
}

// ClusterRefused is the kind of what an apply stops at, with its reason. The nodes
// are done by then.
const ClusterRefused = "refused"

const (
	notCompared  = "not compared: "
	stopsHere    = "an apply stops here: "
	sinceApply   = "changed since the last apply"
	noApplyYet   = "not written by an apply yet"
	byFirstApply = "made by the first apply"
)

// stackSourcesLimit is how long a plan waits for the sources of a stack: Git servers
// and registries, which have no limit of their own.
var stackSourcesLimit = 3 * time.Minute

// stackConflictWait is how long a plan waits for another operation of a stack.
var stackConflictWait = 30 * time.Second

// Preview says what an apply would do on each node of the plan and in the cluster, and
// changes nothing: not on a node, not in the cluster, and not in the directory of the
// plan. Notes has what it found out beside that, with the reasons for which an apply
// would refuse. A runner does this once.
//
// It reads the cluster through the first server of the plan. token is that of the
// requests; "" is the management token of the deployer.
//
// A node with an error is in its NodePlan, and the nodes are there whatever the cluster
// answers. The error of Preview is one of the local files, or the end of ctx; what was
// read until then is returned too.
func (r *Runner) Preview(ctx context.Context, token string) (Preview, error) {
	defer r.closeReadOnly()
	r.givenToken = token
	masters, clients, err := r.readNodes(ctx)
	if r.reading == nil {
		return Preview{}, err
	}
	var res Preview
	drafts := r.draftPlans(takingPart(slices.Concat(masters, clients)))
	if err == nil && len(masters) > 0 {
		res.Cluster = r.PreviewCluster(ctx, masters[0], token)
	}
	// An error of a node can have a secret that only the part of the cluster reads.
	res.Nodes = r.cleanPlans(drafts)
	if err == nil && r.reading.ctx.Err() != nil {
		err = fmt.Errorf("interrupted: %w", r.reading.ctx.Err())
	}
	return res, r.redactor().err(err)
}

// clusterReads names the requests of a plan that change nothing in the cluster. The
// plan of a stack is one: the servers answer it as a dry run, which stores nothing.
// But all values of the stack go to them with it, and they note the secrets that they
// read, so only a run with Runner.PlanStacks may send it.
func clusterReads(planStacks bool) func(method, path string) bool {
	return func(method, path string) bool {
		path, _, _ = strings.Cut(path, "?")
		switch method + " " + path {
		case "GET /v1/regions", "GET /v1/acl/token/self", "GET " + autopilotConfigPath, "GET " + linkCAStatusPath,
			"GET " + nodesPath, "GET " + raftConfigurationPath, "GET /v1/secrets", "GET /v1/vars", "GET /v1/var/" + stackMarkPath, "POST /v1/rigger/stack/check":
			return true
		case "PUT /v1/rigger/stack/plan":
			return planStacks
		}
		if binding, ok := strings.CutPrefix(path, "/v1/var/gitops/"); ok && method == http.MethodGet {
			binding, ok = strings.CutSuffix(binding, "/status")
			return ok && binding != "" && !strings.Contains(binding, "/")
		}
		name, ok := strings.CutPrefix(path, "/v1/namespace/")
		if !ok {
			name, ok = strings.CutPrefix(path, "/v1/node/")
		}
		if !ok {
			// The state of a release: whether its version was rejected.
			name, ok = strings.CutPrefix(path, "/v1/release/")
		}
		return ok && method == http.MethodGet && name != "" && !strings.Contains(name, "/")
	}
}

// rightError says which right the token of a plan lacks.
type rightError struct{ right string }

func (e *rightError) Error() string { return "the token has no right " + e.right }

func isRightError(err error) bool {
	_, ok := errors.AsType[*rightError](err)
	return ok
}

// rightAPI is the API of the cluster for a request that needs a right. An answer
// that is an error has no secret when it leaves here, so whoever cuts it later does
// not leave a part of one.
type rightAPI struct {
	gitops.APIClient

	right string
	out   func() *redactor
}

func (a rightAPI) API(ctx context.Context, method, path string, body []byte) (int, string, error) {
	status, answer, err := a.APIClient.API(ctx, method, path, body)
	switch {
	case err == nil && status == http.StatusForbidden:
		return status, "", &rightError{a.right}
	case err != nil || status != http.StatusOK:
		out := a.out()
		return status, out.text(answer), out.err(err)
	}
	return status, answer, nil
}

// clusterRead compares the cluster with the plan.
type clusterRead struct {
	*Runner

	ctx     context.Context
	client  gitops.APIClient
	changes []ClusterChange
	// leaving are the nodes of the first changes, those that a decommission takes out.
	leaving []nodeDraft
	// given: the token is one that the user gave, and not the management token that an
	// apply stored. An apply does not ask with it, so a right that it lacks stops none.
	given bool
	// stopped is the name of what an apply stops at, "" when it goes to the end.
	stopped string
	// stackTexts are the texts of the values of the stack. The servers get all of
	// them, and nobody has to say which is a secret, so they count as such in what
	// the servers answer.
	stackTexts []string
}

func (c *clusterRead) add(kind connector.ChangeKind, name, detail string) {
	if c.stopped != "" {
		detail += "; an apply stops before it, at " + c.stopped
	}
	c.changes = append(c.changes, ClusterChange{Kind: string(kind), Name: name, Detail: detail})
}

// refused says that an apply stops at name, and why.
func (c *clusterRead) refused(name string, err error) {
	if c.ctx.Err() != nil {
		c.unknown(name, err)
		return
	}
	c.add(ClusterRefused, name, stopsHere+err.Error())
	if c.stopped == "" {
		c.stopped = name
	}
}

// unknown says that something was not compared, and why.
func (c *clusterRead) unknown(name string, err error) {
	why := err.Error()
	if right, ok := errors.AsType[*rightError](err); ok {
		why = right.Error()
	}
	if c.ctx.Err() != nil {
		why = "interrupted"
	}
	c.add(connector.ChangeUnknown, name, notCompared+why)
}

func (c *clusterRead) api(right string) gitops.APIClient {
	return rightAPI{c.client, right, func() *redactor { return newRedactor(slices.Concat(c.knownSecrets(), c.stackTexts), c.accessKeys()...) }}
}

// get reads path into v, and says whether it is there.
func (c *clusterRead) get(path, right string, v any) (bool, error) {
	status, out, err := c.api(right).API(c.ctx, http.MethodGet, path, nil)
	switch {
	case err != nil:
		return false, err
	case status == http.StatusNotFound:
		return false, nil
	case status != http.StatusOK:
		return false, fmt.Errorf("HTTP %d: %s", status, out)
	}
	return true, json.Unmarshal([]byte(out), v)
}

// clusterPart is a step of postClusterSteps that is compared over the API.
type clusterPart struct {
	name string
	has  bool
	run  func(*clusterRead) error
}

// clusterParts are the parts in the order of an apply. TestClusterParts_StepsOfApply
// holds that none is missing.
func (r *Runner) clusterParts() []clusterPart {
	p := r.plan
	return []clusterPart{
		{"autopilot configuration", p.Autopilot != nil, (*clusterRead).autopilot},
		{"link CA", p.Security.RegionLinks != nil, (*clusterRead).linkCA},
		{"ACL policies", p.Security.ACL != nil && p.Security.ACL.Enabled && len(p.Security.ACL.Policies) > 0, (*clusterRead).policies},
		{"node pools", len(p.NodePools) > 0, (*clusterRead).nodePools},
		{"namespaces", len(p.EnsuredNamespaces()) > 0, (*clusterRead).namespaces},
		{"secrets", p.Secrets != nil && len(p.Secrets.Bootstrap) > 0, (*clusterRead).secrets},
		{"node CA", r.caSet != nil && r.caSet.Step.nextSigns(), (*clusterRead).nodeCA},
		{"node scaling Variables", p.NodeScaling != nil && p.NodeScaling.Enabled, (*clusterRead).nodeScaling},
		{"Rigger stack", p.Rigger != nil && p.Rigger.HasStack(), (*clusterRead).stack},
	}
}

// PreviewCluster says what the steps of an apply after the nodes would change,
// over the open connection of the first server, in their order. It belongs to a
// run that only reads. A part that cannot be compared says why and leaves the
// others alone. An apply that is limited to some nodes has none of these steps, only
// the certificates and keys on this machine.
func (r *Runner) PreviewCluster(ctx context.Context, first *target, token string) []ClusterChange {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(r.reading.ctx, cancel)()
	c := &clusterRead{Runner: r, ctx: ctx}
	if r.Selection == nil {
		c.steps(first, token)
	} else if len(r.reading.unasked) > 0 {
		c.unknown("the release of "+strings.Join(r.reading.unasked, ", "), &rightError{"agent:read"})
	}
	c.localKeys()
	c.localCerts()

	out := r.redactor()
	for i := range c.changes {
		c.changes[i].Name, c.changes[i].Detail = out.title(c.changes[i].Name), out.title(c.changes[i].Detail)
	}
	for i, n := range r.cleanPlans(c.leaving) {
		c.changes[i].Leaves = &n
	}
	return c.changes
}

// steps compares the steps of an apply after the nodes.
func (c *clusterRead) steps(first *target, token string) {
	r, ctx := c.Runner, c.ctx
	why := c.connect(first, token)
	c.leavingChanges(why) // the first ones of c.changes
	for _, part := range r.clusterParts() {
		if !part.has {
			continue
		}
		err := why
		if err == nil && ctx.Err() == nil {
			err = part.run(c)
		}
		if err == nil {
			err = ctx.Err()
		}
		if err != nil {
			c.unknown(part.name, err)
		}
	}
	p := r.plan
	for _, b := range p.AllGitOpsBindings() {
		c.binding(&b, why)
	}
	if p.Tree != nil {
		c.workbook(why)
	}
}

// workbook says whether an apply runs the workbook of the plan. noAnswer is as in binding.
func (c *clusterRead) workbook(noAnswer error) {
	b, name := c.plan.WorkbookBinding(), "workbook "+c.plan.Tree.Path
	if noAnswer != nil {
		c.add(connector.ChangeRun, name, notCompared+runsEveryTime+" unless it is paused, which only the servers know")
		return
	}
	st, err := (&gitops.Runner{Client: c.api(gitops.StatusRight(b))}).LoadStatus(c.ctx, b)
	switch {
	case err != nil:
		c.unknown(name, err)
	case st.Paused:
		c.add(connector.ChangeRun, name, notCompared+"an apply leaves it out now: "+workbookPaused(st))
	default:
		c.add(connector.ChangeRun, name, notCompared+runsEveryTime)
	}
}

const runsEveryTime = "it runs at every apply"

// binding says whether an apply runs a GitOps binding, or why it leaves it out. noAnswer
// is why the servers cannot be asked, nil when they can.
func (c *clusterRead) binding(b *config.GitOpsBinding, noAnswer error) {
	name := "GitOps binding " + b.Name
	run := func(detail string) { c.add(connector.ChangeRun, name, notCompared+detail) }
	if b.IsTree() {
		run(workbookBindingSkipped)
		return
	}

	st := &gitops.BindingStatus{}
	runs := runsEveryTime
	if noAnswer == nil {
		runner := &gitops.Runner{Client: c.api(gitops.StatusRight(b))}
		var err error
		if st, err = runner.LoadStatus(c.ctx, b); err != nil {
			c.unknown(name, err)
			return
		}
		asks := &gitops.Runner{Client: c.api("to read it")}
		if st, err = asks.AsDecided(c.ctx, b, st); err != nil {
			runs += " unless a person rejected its version, but " + err.Error()
		}
		if ref := gitops.Following(b, st); ref != "" {
			runs += ", with the " + ref + ", which a push chose"
		}
	} else {
		runs += " unless it is paused or its version was rejected, which only the servers know"
	}
	held, err := st.LeftOut(b, time.Now(), func() (string, error) {
		if b.IsSource() {
			// An apply syncs the registry first, which changes something there.
			return "", errNewVersion
		}
		return c.bindingHead(c.ctx, &gitops.Runner{}, b, st)
	})
	switch {
	case errors.Is(err, errNewVersion) && !st.Paused:
		run("a deployment of the version " + st.RejectedCommit + " was rejected; it runs when the registry has another version, and " + gitops.RunsAgain(b, st))
	case errors.Is(err, errNewVersion):
		run("it is paused after a rollback, and runs when the registry has another version than " + st.PausedHead)
	case err != nil:
		c.unknown(name, err)
	case held != "":
		run("an apply leaves it out now: " + held)
	default:
		run(runs)
	}
}

// errNewVersion says that a plan does not know which version of a published stack an apply
// finds.
var errNewVersion = errors.New("the version is known at the apply")

// localKeys names the keys on this machine that an apply encrypts with the master key
// (protectCAKey): of the CAs that an earlier apply made. The first characters of a file
// say it. No key is opened, so nobody knows whether the apply can use it.
func (c *clusterRead) localKeys() {
	if c.vault == nil {
		return
	}
	_, caKey, caOfUser := caPaths(c.plan)
	_, libvirtKey, libvirtOfUser := libvirtCAPaths(c.plan)
	for _, key := range []struct {
		path string
		has  bool
	}{{caKey, c.ca != nil && !caOfUser}, {libvirtKey, c.libvirtCA != nil && !libvirtOfUser}} {
		if !key.has || noLocalFile(key.path) {
			continue
		}
		name := "local key " + filepath.Base(key.path)
		detail := "it is in the clear, and a plan does not open it; an apply encrypts it with the master key, " +
			"which every plan that uses this CA needs then, or stops when it is not the key of the CA"
		switch encrypted, err := beginsEncrypted(key.path); {
		case encrypted:
			continue
		case err != nil:
			detail = withoutDir(key.path).Replace(err.Error())
		}
		c.changes = append(c.changes, ClusterChange{Kind: string(connector.ChangeUnknown), Name: name, Detail: notCompared + detail})
	}
}

// beginsEncrypted says whether a file has a value that is encrypted with a master key.
func beginsEncrypted(path string) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer f.Close()
	begin, err := io.ReadAll(io.LimitReader(f, 64))
	return strings.HasPrefix(strings.TrimSpace(string(begin)), crypto.EncryptedPrefix), err
}

// withoutDir takes the directory of a file out of a text: the files of a user have long
// names.
func withoutDir(path string) *strings.Replacer {
	return strings.NewReplacer(filepath.Dir(path)+string(filepath.Separator), "")
}

// localCerts compares the client certificates on this machine, as savePKI does it: an
// apply issues them before all other parts.
func (c *clusterRead) localCerts() {
	if c.ca == nil && !c.newCA || c.withoutKey() {
		return
	}
	for _, cert := range c.localClientCerts() {
		short := withoutDir(cert.certPath)
		kind, detail := connector.ChangeUpdate, ""
		if noLocalFile(cert.certPath) {
			kind = connector.ChangeCreate
		}
		switch why, err := c.localCertDue(cert); {
		case err != nil:
			kind, detail = connector.ChangeUnknown, notCompared+short.Replace(err.Error())
		case why == "":
			continue
		default:
			detail = short.Replace(issued(cert.certPath, why))
			if path, err := notWritable(cert.certPath, cert.keyPath); err != nil {
				why = strings.TrimPrefix(why, cert.certPath+" ")
				kind, detail = connector.ChangeUnknown, notCompared+short.Replace(fmt.Sprintf("it is due (%s), and an apply cannot write %s: %v", why, path, err))
			}
		}
		c.changes = append(c.changes, ClusterChange{Kind: string(kind), Name: "local certificate " + filepath.Base(cert.certPath), Detail: detail})
	}
}

// notWritable is the first of the files that an apply cannot write or cannot make.
func notWritable(paths ...string) (string, error) {
	for _, path := range paths {
		info, err := os.Stat(path)
		switch {
		case errors.Is(err, os.ErrNotExist):
			if err = noNewFile(filepath.Dir(path)); err != nil {
				err = fmt.Errorf("no new file in its directory: %w", err)
			}
		case err == nil && !info.Mode().IsRegular():
			err = errors.New("it is no file")
		case err == nil:
			var f *os.File
			if f, err = os.OpenFile(path, os.O_WRONLY, 0); err == nil { // this changes nothing
				err = f.Close()
			}
		}
		if err != nil {
			return path, err
		}
	}
	return "", nil
}

// noNewFile says why an apply cannot make a file in a directory. Where the directory is not
// there, the apply makes it, in the first one above it that is.
func noNewFile(dir string) error {
	missing := false
	for {
		info, err := os.Stat(dir)
		switch above := filepath.Dir(dir); {
		case errors.Is(err, os.ErrNotExist) && above != dir:
			dir, missing = above, true
			continue
		case err != nil:
			return err
		case !info.IsDir():
			return fmt.Errorf("%s is no directory", dir)
		}
		return mayAdd(dir, missing)
	}
}

// localCertDue is certDue for a local client certificate. A file that nobody can read is
// an error: an apply can mostly not write it either.
func (c *clusterRead) localCertDue(cert localClientCert) (why string, err error) {
	switch {
	case c.ca != nil:
	case noLocalFile(cert.certPath):
		return cert.certPath + " does not exist", nil
	default:
		return "by the CA that the apply makes", nil
	}
	id, err := c.localClientIdentity(cert)
	if err != nil {
		return "", err
	}
	return c.certDue(os.ReadFile, cert.certPath, cert.keyPath, id)
}

var errTokenRefused = errors.New("the cluster does not accept the ACL token")

const noUsableAnswer = "no usable answer from the servers: %w"

// connect finds out whether the cluster answers, and to the token. It does not
// wait for it: an apply starts servers, a plan does not.
func (c *clusterRead) connect(first *target, token string) error {
	name := config.NodeKey(first.node)
	switch {
	case !c.reading.reached[first.node] || first.conn == nil:
		return fmt.Errorf("the first server %s was not reached", name)
	case first.lost:
		return fmt.Errorf("the connection to the first server %s broke", name)
	case first.isWindows():
		return fmt.Errorf("the first server %s runs Windows", name)
	}
	c.given = token != ""
	acl := c.plan.Security.ACL
	withACL := acl != nil && acl.Enabled
	if withACL {
		stored, ok, err := c.store.ReadSecret(c.plan.ResolveLocalPath(acl.ManagementTokenOutput))
		switch {
		case err != nil && !c.given:
			return fmt.Errorf("the management token: %w", err)
		case err != nil || !ok:
		case token == "" || token == stored:
			token, c.given = stored, false
		}
	}
	c.reading.keepSecret(token)
	cli := first.cli(c.Runner, token)
	c.client = remoteAPI{cli: cli, reads: clusterReads(c.PlanStacks)}
	if withACL && token == "" {
		return cannotAsk(cli, errors.New("no ACL token: the deployer has no management token of this cluster, and none was given"))
	}
	regions := &answeredAPI{APIClient: c.client}
	if _, err := gitops.ServersRegion(c.ctx, regions); err != nil {
		if regions.replied {
			return fmt.Errorf(noUsableAnswer, err)
		}
		return cannotAsk(cli, fmt.Errorf("the servers do not answer: %w", err))
	}
	if !withACL {
		return nil
	}
	switch status, out, err := c.client.API(c.ctx, http.MethodGet, "/v1/acl/token/self", nil); {
	case err != nil:
		return fmt.Errorf("the servers do not answer: %w", err)
	case status == http.StatusForbidden || status == http.StatusNotFound:
		return errTokenRefused
	case status != http.StatusOK:
		return fmt.Errorf(noUsableAnswer, gitops.StatusError(status, out))
	}
	return nil
}

// cannotAsk is err, or what is behind it on a first server that no apply has set up
// (as far as this): no program to ask with, or no safe place for its files.
func cannotAsk(cli *remoteCLI, err error) error {
	if there, e := cli.onNode(joinPath(cli.paths, cli.paths.BinDir, "norca")); e == nil && !there {
		return errors.New("the first server has no Norca yet")
	}
	unsafe, ok := errors.AsType[*unsafeDirError](err)
	if !ok {
		return err
	}
	switch there, e := cli.onNode(unsafe.dir); {
	case e != nil:
		return err
	case !there:
		return fmt.Errorf("the first server has no directory %s, which an apply makes", unsafe.dir)
	}
	return fmt.Errorf("the directory %s of the first server is open to others", unsafe.dir)
}

func (c *clusterRead) autopilot() error {
	var live map[string]any
	ok, err := c.get(autopilotConfigPath, "operator:read", &live)
	if err != nil {
		return err
	}
	if !ok {
		return errors.New("the servers have none")
	}
	if changed := setAutopilot(live, c.plan.Autopilot); len(changed) > 0 {
		c.add(connector.ChangeUpdate, "autopilot configuration", strings.Join(changed, ", "))
	}
	return nil
}

func (c *clusterRead) linkCA() error {
	const name = "link CA"
	client := &answeredAPI{APIClient: c.api("operator:read")}
	res, err := EnsureLinkCA(c.ctx, c.plan, client, LinkCAOptions{ReportOnly: true, Plan: true, Vault: c.vault})
	switch {
	case errors.Is(err, errNoLinkRoot):
		c.add(connector.ChangeCreate, name, byFirstApply)
		return nil
	case errors.Is(err, errUnfinishedSwitch):
		c.add(connector.ChangeUpdate, name, "the switch to the next link root, which an earlier run began, is finished")
		return nil
	case errors.Is(err, errUnfinishedReplacement):
		c.add(connector.ChangeUpdate, name, "the replacement of the link root, which an earlier run began, is finished")
		return nil
	case err != nil && !client.answered:
		return err
	case err != nil:
		c.refused(name, err)
		return nil
	}
	if c.vault != nil {
		for _, path := range res.KeysInTheClear {
			which := "the next link root"
			if path == res.RootKey {
				which = "the link root"
			}
			c.add(connector.ChangeUpdate, name, "the key of "+which+" on this machine is encrypted with the master key, which every plan that shares it needs then")
		}
		res.KeysInTheClear = nil
	}
	for line := range strings.Lines(res.Warnings()) {
		c.printf("    %s\n", strings.TrimSpace(line))
	}
	if res.Due != "" {
		c.add(connector.ChangeUpdate, name, "a new intermediate: "+res.Due)
	}
	for _, step := range res.RotationDue {
		c.add(connector.ChangeUpdate, name, step)
	}
	return nil
}

// answeredAPI notes whether the servers answered: an error after that is one of the
// local files, or of what the region has, and an apply gets it too.
type answeredAPI struct {
	gitops.APIClient

	answered bool
	// replied: there was an answer, whatever its status is.
	replied bool
}

func (a *answeredAPI) API(ctx context.Context, method, path string, body []byte) (int, string, error) {
	status, out, err := a.APIClient.API(ctx, method, path, body)
	a.replied = err == nil
	a.answered = a.replied && status == http.StatusOK
	return status, out, err
}

// written compares what the plan writes with the digest of the last apply. Another
// digest is a change, as an apply then writes without reading first.
func (c *clusterRead) written(name, prev, now string) {
	switch prev {
	case now:
	case "":
		c.add(connector.ChangeCreate, name, noApplyYet)
	default:
		c.add(connector.ChangeUpdate, name, sinceApply)
	}
}

func (c *clusterRead) policies() error {
	for i := range c.plan.Security.ACL.Policies {
		pol := &c.plan.Security.ACL.Policies[i]
		name := "ACL policy " + pol.Name
		body, err := c.aclPolicyBody(pol)
		if err != nil {
			c.refused(name, err)
			continue
		}
		prev, _ := c.regionMarker("acl-policies", pol.Name)
		c.written(name, prev, digest(body))
	}
	return nil
}

func (c *clusterRead) nodePools() error {
	for i := range c.plan.NodePools {
		np := &c.plan.NodePools[i]
		prev, _ := c.regionMarker("node-pools", np.Name)
		c.written("node pool "+np.Name, prev, digest(nodePoolBody(np)))
	}
	return nil
}

func (c *clusterRead) namespaces() error {
	for _, ns := range c.plan.EnsuredNamespaces() {
		if prev, _ := c.regionMarker("namespaces", ns.Name); prev == namespaceDigest(&ns) {
			continue
		}
		name := "namespace " + ns.Name
		var live map[string]any
		ok, err := c.get("/v1/namespace/"+url.PathEscape(ns.Name), "to read the namespace "+ns.Name, &live)
		switch {
		case err != nil:
			c.unknown(name, err)
		case !ok:
			c.add(connector.ChangeCreate, name, "the cluster has none")
		case !ns.Implicit && !namespaceMatches(live, &ns.NamespaceConfig):
			c.add(connector.ChangeUpdate, name, "another description or meta")
		}
	}
	return nil
}

func (c *clusterRead) secrets() error {
	for i := range c.plan.Secrets.Bootstrap {
		b := &c.plan.Secrets.Bootstrap[i]
		if b.Type == config.SecretTypeSecret && c.plan.Secrets.Store == config.SecretStoreExternal {
			continue
		}
		if err := c.secret(b); err != nil {
			c.unknown(bootstrapLabel(b), err)
		}
	}
	return nil
}

// secret compares a secret or a Variable. No value is read from the cluster.
func (c *clusterRead) secret(b *config.BootstrapSecret) error {
	name := bootstrapLabel(b)
	body, _, err := c.bootstrapBody(b)
	unmade := errors.Is(err, state.ErrReadOnly)
	if err != nil && !unmade {
		c.refused(name, err)
		return nil
	}
	if b.Overwrite {
		prev, _ := c.bootstrapMarker(b)
		if unmade && prev != "" {
			c.add(connector.ChangeUpdate, name, "a value is "+byFirstApply)
			return nil
		}
		c.written(name, prev, digest(body))
		return nil
	}
	// It is written once, whatever the plan says now.
	path, right := "/v1/secrets", "list-secrets"
	if b.Type == config.SecretTypeVariable {
		path, right = "/v1/vars", "to list variables"
	}
	var live []struct{ Path string }
	query := url.Values{"namespace": {b.Namespace}, "prefix": {b.Path}}
	ok, err := c.get(path+"?"+query.Encode(), right+" in the namespace "+b.Namespace, &live)
	if err != nil {
		return err
	}
	if !ok {
		return errors.New("the servers have no list of it")
	}
	if !slices.ContainsFunc(live, func(s struct{ Path string }) bool { return s.Path == b.Path }) {
		if c.given {
			return errors.New("the given token sees none, which can be a right that it lacks")
		}
		c.add(connector.ChangeCreate, name, "the cluster has none")
	}
	return nil
}

func (c *clusterRead) nodeCA() error {
	name := "local certificate " + filepath.Base(nodeCAFiles(c.plan, c.plan.Metadata.Region)[0])
	switch cert, err := c.nodeCAOfTheOldCA(); {
	case err != nil:
		c.refused(name, err)
	case cert != nil:
		c.add(connector.ChangeUpdate, name, "the nodes are to trust only the next CA, and the old one signed this: an apply issues it again")
	}
	return nil
}

func (c *clusterRead) nodeScaling() error {
	vars, err := c.nodeScalingVariables()
	if err != nil {
		c.refused("node scaling Variables", err)
		return nil
	}
	for _, v := range vars {
		prev, _ := c.nodeScalingMarker(v)
		if d := digest(v.body()); prev != d || v.path != NodeScalingBootstrapPath(c.plan.Metadata.Region) || !c.variableWaits() {
			c.written(v.label(), prev, d)
		} else {
			c.add(connector.ChangeUpdate, v.label(), "it is written again for the step of the rotation of the cluster CA")
		}
	}
	return nil
}

func (c *clusterRead) stack() error {
	ctx, cancel := context.WithTimeout(c.ctx, stackSourcesLimit)
	defer cancel()
	stack, err := c.loadRiggerStack(ctx)
	_, isLocal := errors.AsType[*localError](err)
	_, ofFiles := errors.AsType[*gitops.FilesError](err)
	isLocal = isLocal || ofFiles
	if isLocal {
		c.refused("Rigger stack", err)
	}
	for _, name := range c.plan.Rigger.SyncRegistries {
		c.add(connector.ChangeRun, "registry "+name, notCompared+"it is synced at every apply")
	}
	if isLocal {
		return nil
	}
	if err != nil {
		if ctx.Err() != nil && c.ctx.Err() == nil {
			return fmt.Errorf("its sources did not answer within %s", stackSourcesLimit)
		}
		return err
	}
	for _, text := range textsOf(stack.values) {
		if utf8.RuneCountInString(text) >= minSecretPart {
			c.stackTexts = append(c.stackTexts, text)
		}
	}
	name := "Rigger stack " + stack.Name()
	if mark, err := heldStack(c.ctx, c.api(stackMarkRight), c.plan); err != nil {
		return err
	} else if mark != nil {
		c.add(connector.ChangeRun, name, "an apply leaves it out now: "+mark.waits())
	}
	if err := c.compareStack(name, stack); err != nil {
		c.unknown(name, err)
	}
	return nil
}

// before names what an apply does before the stack and the servers know nothing of yet: on
// the nodes and in the cluster, also what of both was not compared. A step at which it stops
// changes nothing.
func (c *clusterRead) before() []string {
	res := slices.Clone(c.reading.before)
	for _, ch := range c.changes {
		if ch.Kind != string(connector.ChangeRun) && ch.Kind != ClusterRefused {
			res = append(res, ch.Name)
		}
	}
	const shown = 3
	if more := len(res) - shown; more > 0 {
		res[shown-1] += fmt.Sprintf(" and %d more", more)
		res = res[:shown]
	}
	return res
}

// doubts says why the servers can give an apply another answer on the stack than this run.
func (c *clusterRead) doubts() []string {
	var res []string
	if before := c.before(); len(before) > 0 {
		res = append(res, "an apply writes this before it, which can repair that: "+strings.Join(before, ", "))
	}
	if c.given {
		res = append(res, "the given token can lack a right, and an apply does not ask with it")
	}
	return res
}

func (c *clusterRead) compareStack(name string, stack *riggerStack) error {
	run := stack.run(c.Runner)
	run.ConflictWait = stackConflictWait
	in := " releases in the namespace " + cmp.Or(stack.Namespace(), "default")
	check, err := (&gitops.Runner{Client: c.api("to write" + in)}).CheckStack(c.ctx, run)
	kind := connector.ChangeUpdate
	switch {
	case gitops.StatusOf(err) == http.StatusNotFound:
		if !c.PlanStacks {
			return errors.New("these servers can't say whether a stack changed")
		}
	case err != nil:
		return err
	case check.Unchanged:
		return nil
	case check.IsNew():
		kind = connector.ChangeCreate
	}
	if !c.PlanStacks {
		why := check.SendReason()
		if why == "" {
			return errors.New("the servers do not say whether it changed; the token needs the right to write" + in)
		}
		c.add(kind, name, why)
		return nil
	}
	plan, _, err := (&gitops.Runner{Client: c.api("to read" + in)}).Plan(c.ctx, run)
	if errors.Is(err, gitops.ErrOperationRuns) {
		return errors.New("an operation runs")
	}
	if err != nil {
		return err
	}
	refusal, fault, doubts := run.Refusal(plan), plan.ServersError(), c.doubts()
	// Whoever repairs a step at which an apply stops before this one can repair the fault
	// with it.
	if fault != nil && len(doubts) == 0 && c.stopped == "" {
		refusal = fault
	}
	if refusal != nil {
		c.refused(name, refusal)
		return nil
	}
	if fault != nil {
		return errors.New(strings.Join(append([]string{fault.Error()}, doubts...), "; "))
	}
	switch what := plan.Summary(run.Prune); what {
	case "":
	case gitops.LimitedView:
		return errors.New(what)
	default:
		c.add(kind, name, what)
	}
	return nil
}
