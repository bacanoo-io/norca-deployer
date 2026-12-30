// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/armor"
	"github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/object"

	"github.com/bacanoo-io/norca-deployer/internal/gitops"
)

const gitopsStackHCL = "rigger {\n  name      = \"platform\"\n  namespace = \"platform\"\n  region    = \"eu\"\n}\n"

type pgpSigner struct{ entity *openpgp.Entity }

func (s pgpSigner) Sign(_ context.Context, message io.Reader) ([]byte, error) {
	var buf bytes.Buffer
	if err := openpgp.ArmoredDetachSign(&buf, s.entity, message, nil); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// signedStackRepo is a repository with a stack at stacks/platform, in a
// commit signed with a key. It returns its URL, the armored public key and
// the commit.
func signedStackRepo(t *testing.T) (url, publicKey, commit string) {
	t.Helper()
	key, err := openpgp.NewEntity("release", "", "release@example.com", nil)
	if err != nil {
		t.Fatal(err)
	}
	var armored bytes.Buffer
	w, err := armor.Encode(&armored, openpgp.PublicKeyType, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := key.Serialize(w); err != nil {
		t.Fatal(err)
	}
	w.Close()

	dir := t.TempDir()
	// main: a binding that names no branch follows it.
	repo, err := git.PlainInit(dir, false, git.WithDefaultBranch(plumbing.NewBranchReferenceName("main")))
	if err != nil {
		t.Fatal(err)
	}
	tree, err := repo.Worktree()
	if err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"stacks/platform/stack.hcl":            gitopsStackHCL,
		"stacks/platform/values/prod.vars.hcl": "replicas = 1\n",
		"stacks/platform/.env":                 "TOKEN=secret",
		"README.md":                            "not of the stack",
	} {
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0644); err != nil {
			t.Fatal(err)
		}
		if _, err := tree.Add(name); err != nil {
			t.Fatal(err)
		}
	}
	h, err := tree.Commit("the stack", &git.CommitOptions{
		Author: &object.Signature{Name: "t", Email: "t@example.com", When: time.Now()},
		Signer: pgpSigner{key},
	})
	if err != nil {
		t.Fatal(err)
	}
	return "file://" + filepath.ToSlash(dir), armored.String(), h.String()
}

// gitopsPlan is a plan with one binding of the stack of a repository.
func gitopsPlan(t *testing.T, url, key, policy string) string {
	t.Helper()
	binding := "      - name: platform\n        namespace: platform\n        region: eu\n" +
		"        forgejo:\n          url: " + url + "\n          subpath: stacks/platform\n" +
		"        values:\n          replicas: 3\n          password: \"!generate:gitops-test\"\n" + policy
	if key != "" {
		binding += "        verify:\n          public_keys:\n            - |\n"
		for line := range strings.SplitSeq(strings.TrimSpace(key), "\n") {
			binding += "              " + line + "\n"
		}
	}
	return bootstrapPlan + "\nrigger:\n  gitops:\n    enabled: true\n    bindings:\n" + binding
}

// regionsCall reads the region of the servers: a run of a binding that
// names its region checks it first.
const regionsCall = "GET /v1/regions"

// gitopsRunner is bootstrapRunner of a plan with GitOps bindings of the
// region eu, whose servers are of that region.
func gitopsRunner(t *testing.T, yaml string) (*Runner, *target, *apiRecorder) {
	t.Helper()
	r, first, api := bootstrapRunner(t, yaml)
	api.answers[regionsCall] = "< HTTP/1.1 200 OK\n" + `["eu"]`
	return r, first, api
}

const (
	gitopsPlanAnswer = `{"Plan":{"stack":"platform","region":"eu","releases":[` +
		`{"release":{"namespace":"platform","name":"cache"},"action":"install","module":{"name":"redis","version":"0.4.1"}}],"outputs":[]},"Warnings":null}`
	gitopsOperation = "platform-20261125-120000-a847"
)

// sentStack is the body of a plan or an apply of the stacks API.
type sentStack struct {
	Files      []byte
	ValuesJSON map[string]any
	Prune      bool
	Origin     map[string]string
}

func sentTo(t *testing.T, api *apiRecorder, call string) sentStack {
	t.Helper()
	var sent sentStack
	if err := json.Unmarshal([]byte(api.bodies[call]), &sent); err != nil {
		t.Fatalf("the body of %s: %v", call, err)
	}
	return sent
}

func archiveNames(t *testing.T, archive []byte) []string {
	t.Helper()
	gz, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(gz)
	var names []string
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return names
		}
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, h.Name)
	}
}

// apply runs a binding through the CLI of the first server: the servers
// plan the stack, apply it as an operation, and the deployer follows it.
func TestDeployGitOpsAppliesAStack(t *testing.T) {
	url, key, commit := signedStackRepo(t)
	r, first, api := gitopsRunner(t, gitopsPlan(t, url, key, ""))
	api.answers["PUT /v1/rigger/stack/plan"] = "< HTTP/1.1 200 OK\n" + gitopsPlanAnswer
	api.answers["PUT /v1/rigger/stack/apply"] = "< HTTP/1.1 200 OK\n" +
		`{"namespace":"platform","name":"` + gitopsOperation + `","spec":{"stack":"platform","action":"apply"},"status":{"phase":"Running"}}`
	api.answers["GET /v1/rigger/operation/"+gitopsOperation+"/log"] = "< HTTP/1.1 200 OK\n" +
		`{"Lines":[{"Seq":1,"Line":{"level":"INFO","msg":"done","release":"cache"}}],"Phase":"Succeeded","Finished":true}`
	api.answers["GET /v1/object/rigger.norca.io/Operation/"+gitopsOperation] = "< HTTP/1.1 200 OK\n" +
		`{"Name":"` + gitopsOperation + `","Status":{"phase":"Succeeded","outcomes":[{"namespace":"platform","release":"cache","action":"install","revision":1}]}}`

	if err := r.deployGitOps(first, "token"); err != nil {
		t.Fatal(err)
	}

	// The status of the binding is read first, then its region is checked; every
	// call goes to the namespace and the region of the binding.
	want := []string{
		bindingStatusCall + "?namespace=platform&region=eu",
		regionsCall,
		"PUT /v1/rigger/stack/plan?namespace=platform&region=eu",
		"PUT /v1/rigger/stack/apply?namespace=platform&region=eu",
		"GET /v1/rigger/operation/" + gitopsOperation + "/log?namespace=platform&region=eu&wait=10s",
		"GET /v1/object/rigger.norca.io/Operation/" + gitopsOperation + "?namespace=platform&region=eu",
		// Whether the deployment of the installed release waits for approval.
		"GET /v1/release/cache?namespace=platform&region=eu",
	}
	if !slices.Equal(api.calls, want) {
		t.Fatalf("calls:\n%s\nwant:\n%s", strings.Join(api.calls, "\n"), strings.Join(want, "\n"))
	}

	for _, call := range want[2:4] {
		sent := sentTo(t, api, call)
		// The package of the stack: its manifests and the files of the
		// stack directory, without those whose name starts with a dot and
		// without the rest of the repository.
		if names := archiveNames(t, sent.Files); !slices.Equal(names, []string{".rigger-stack.json", "rigger.package.json", "stack.hcl", "values/prod.vars.hcl"}) {
			t.Errorf("%s: the archive has %v", call, names)
		}
		// The values of the binding, the generated one resolved.
		password, _ := sent.ValuesJSON["password"].(string)
		if sent.ValuesJSON["replicas"] != float64(3) || len(password) < 20 || strings.HasPrefix(password, "!") {
			t.Errorf("%s: values %v", call, sent.ValuesJSON)
		}
		if sent.Prune {
			t.Errorf("%s: prune is off by default", call)
		}
		origin := map[string]string{"repository": url, "commit": commit, "signer": "release <release@example.com>", "ref": sent.Origin["ref"]}
		if !maps.Equal(sent.Origin, origin) || sent.Origin["ref"] == "" {
			t.Errorf("%s: origin %v, want %v", call, sent.Origin, origin)
		}
	}

	// What is in sync the servers say: the deployer keeps no marker.
	if _, err := os.Stat(r.store.Path("gitops")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the state has a gitops directory: %v", err)
	}
}

// A binding without verify keys that applies sends its stack only to
// servers that evaluate stacks in a process of their own: apply asks the
// servers of each region once for all its bindings, before the first stack
// is sent, and older servers are sent nothing.
func TestDeployGitOpsAsksBeforeAnUnsignedStack(t *testing.T) {
	url, _, _ := signedStackRepo(t)
	second := "      - name: platform-copy\n        namespace: platform\n        region: eu\n" +
		"        forgejo:\n          url: " + url + "\n          subpath: stacks/platform\n"
	const info = "GET /v1/rigger/info?namespace=platform&region=eu"

	for name, tc := range map[string]struct {
		answer  string
		refused string
	}{
		"a process of their own": {answer: "< HTTP/1.1 200 OK\n" + `{"Version":"0.4.0","Evaluation":{"Mode":"process"}}`},
		"older servers":          {answer: "< HTTP/1.1 404 Not Found\n404 page not found", refused: "HTTP 404"},
		"another mode":           {answer: "< HTTP/1.1 200 OK\n" + `{"Evaluation":{"Mode":"inline"}}`, refused: `mode "inline"`},
		"no right to ask":        {answer: "< HTTP/1.1 403 Forbidden\nPermission denied", refused: "HTTP 403"},
	} {
		t.Run(name, func(t *testing.T) {
			r, first, api := gitopsRunner(t, gitopsPlan(t, url, "", "")+second)
			api.answers["GET /v1/rigger/info"] = tc.answer
			api.answers["PUT /v1/rigger/stack/plan"] = "< HTTP/1.1 200 OK\n" + strings.Replace(gitopsPlanAnswer, `"install"`, `"unchanged"`, 1)

			err := r.deployGitOps(first, "token")

			if tc.refused == "" {
				want := []string{regionsCall, info, "PUT /v1/rigger/stack/plan?namespace=platform&region=eu", regionsCall, "PUT /v1/rigger/stack/plan?namespace=platform&region=eu"}
				if calls := withoutStatus(api.calls); err != nil || !slices.Equal(calls, want) {
					t.Fatalf("got %v, calls %v", err, calls)
				}
				return
			}

			if !errors.Is(err, gitops.ErrNeedsVerify) || !strings.Contains(err.Error(), "gitops binding platform") || !strings.Contains(err.Error(), tc.refused) {
				t.Fatalf("got %v", err)
			}
			if calls := withoutStatus(api.calls); !slices.Equal(calls, []string{regionsCall, info}) {
				t.Fatalf("calls %v", calls)
			}
		})
	}
}

func TestDeployGitOpsLeavesAStackInSyncAlone(t *testing.T) {
	url, key, _ := signedStackRepo(t)
	r, first, api := gitopsRunner(t, gitopsPlan(t, url, key, ""))
	api.answers["PUT /v1/rigger/stack/plan"] = "< HTTP/1.1 200 OK\n" + strings.Replace(gitopsPlanAnswer, `"install"`, `"unchanged"`, 1)

	if err := r.deployGitOps(first, "token"); err != nil {
		t.Fatal(err)
	}
	if calls := withoutStatus(api.calls); len(calls) != 2 || calls[0] != regionsCall || !strings.HasPrefix(calls[1], "PUT /v1/rigger/stack/plan?") {
		t.Fatalf("calls %v", calls)
	}
}

func TestDeployGitOpsOnlyPlans(t *testing.T) {
	url, _, _ := signedStackRepo(t)
	r, first, api := gitopsRunner(t, gitopsPlan(t, url, "", "        policy:\n          mode: plan-only\n          prune: true\n          poll_interval: 'off'\n"))
	api.answers["PUT /v1/rigger/stack/plan"] = "< HTTP/1.1 200 OK\n" + gitopsPlanAnswer

	if err := r.deployGitOps(first, "token"); err != nil {
		t.Fatal(err)
	}
	calls := withoutStatus(api.calls)
	if len(calls) != 2 || calls[0] != regionsCall || !strings.HasPrefix(calls[1], "PUT /v1/rigger/stack/plan?") {
		t.Fatalf("calls %v", calls)
	}
	if sent := sentTo(t, api, calls[1]); !sent.Prune || sent.Origin["signer"] != "" {
		t.Errorf("sent %+v", sent)
	}
}

// The error of a run names the binding, the stack, the commit and the
// operation, and what the operation failed with.
func TestDeployGitOpsFailedOperation(t *testing.T) {
	url, key, commit := signedStackRepo(t)
	r, first, api := gitopsRunner(t, gitopsPlan(t, url, key, ""))
	api.answers["PUT /v1/rigger/stack/plan"] = "< HTTP/1.1 200 OK\n" + gitopsPlanAnswer
	api.answers["PUT /v1/rigger/stack/apply"] = "< HTTP/1.1 200 OK\n" + `{"namespace":"platform","name":"` + gitopsOperation + `","status":{"phase":"Running"}}`
	api.answers["GET /v1/rigger/operation/"+gitopsOperation+"/log"] = "< HTTP/1.1 200 OK\n" + `{"Lines":null,"Phase":"Failed","Finished":true}`
	api.answers["GET /v1/object/rigger.norca.io/Operation/"+gitopsOperation] = "< HTTP/1.1 200 OK\n" +
		`{"Name":"` + gitopsOperation + `","Status":{"phase":"Failed","error":"release cache: no node fits the job"}}`

	err := r.deployGitOps(first, "token")
	if err == nil {
		t.Fatal("must fail")
	}
	for _, part := range []string{"gitops binding platform", "stack platform", "commit " + commit[:12], "operation " + gitopsOperation, "failed (release cache: no node fits the job)"} {
		if !strings.Contains(err.Error(), part) {
			t.Errorf("%q is not in: %v", part, err)
		}
	}
}

// An apply leaves a workbook binding to the daemon and to gitops run, says so,
// and runs the bindings after it. It reads no secret of the binding, which
// only the machine of the daemon may have.
func TestDeployGitOpsSkipsAWorkbookBinding(t *testing.T) {
	const skipped = "GitOps binding cluster: an apply skips a workbook binding; gitops daemon or gitops run applies it"
	url, key, _ := signedStackRepo(t)
	workbook := "      - name: cluster\n        region: eu\n        workbook: {}\n" +
		"        forgejo:\n          url: " + url + "\n          auth_secret: \"!file:not-on-this-machine\"\n" +
		"        verify:\n          public_keys: [\"" + strings.ReplaceAll(strings.TrimSpace(key), "\n", "\\n") + "\"]\n"
	const bindings = "    bindings:\n"

	// The secrets of the other binding are read, from files beside the plan.
	stack := gitopsPlan(t, url, key, "        webhook:\n          secret_key: \"!file:ca.pem\"\n")
	r, first, api := gitopsRunner(t, strings.Replace(stack, bindings, bindings+workbook, 1))
	api.answers["PUT /v1/rigger/stack/plan"] = "< HTTP/1.1 200 OK\n" + strings.Replace(gitopsPlanAnswer, `"install"`, `"unchanged"`, 1)
	var err error
	out := captureStdout(t, func() { err = r.deployGitOps(first, "token") })
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(out, skipped) != 1 || strings.Contains(out, "Running the GitOps binding cluster") {
		t.Errorf("printed\n%s", out)
	}
	if !strings.Contains(out, "[OK] GitOps binding platform: ") || len(withoutStatus(api.calls)) != 2 {
		t.Errorf("the binding after it: calls %v, printed\n%s", api.calls, out)
	}

	// Nothing else to run: neither a token nor a server is needed.
	before, _, _ := strings.Cut(gitopsPlan(t, url, key, ""), bindings)
	r, first, api = gitopsRunner(t, before+bindings+workbook)
	first.node.Platform = "windows"
	for _, token := range []string{"token", ""} {
		out = captureStdout(t, func() { err = r.deployGitOps(first, token) })
		if err != nil || len(api.calls) != 0 || strings.Count(out, "\n") != 1 || !strings.Contains(out, skipped) {
			t.Errorf("error %v, calls %v, printed\n%s", err, api.calls, out)
		}
	}
}

// bindingStatusCall reads the status of the binding of gitopsPlan.
const bindingStatusCall = "GET /v1/var/gitops/platform/status"

// bindingStatus is the answer of the servers to the read of a status.
func bindingStatus(t *testing.T, st gitops.BindingStatus) string {
	t.Helper()
	status, err := json.Marshal(st)
	if err != nil {
		t.Fatal(err)
	}
	variable, err := json.Marshal(map[string]any{"Items": map[string]string{"status": string(status)}})
	if err != nil {
		t.Fatal(err)
	}
	return "< HTTP/1.1 200 OK\n" + string(variable)
}

// withoutStatus are the calls but the reads of the status of a binding.
func withoutStatus(calls []string) []string {
	return slices.DeleteFunc(slices.Clone(calls), func(call string) bool { return strings.HasPrefix(call, "GET /v1/var/gitops/") })
}

// closedWindow is a change window that opens in three days, and openWindow one
// that is always open.
func closedWindow() string {
	return time.Now().UTC().AddDate(0, 0, 3).Weekday().String()[:3] + " 00:00-24:00 UTC"
}

const openWindow = "* 00:00-24:00 UTC"

// commitOnto adds a commit to the repository of signedStackRepo, and a tag to
// it when one is named. It is not signed.
func commitOnto(t *testing.T, url, tag string) string {
	t.Helper()
	repo, err := git.PlainOpen(filepath.FromSlash(strings.TrimPrefix(url, "file://")))
	if err != nil {
		t.Fatal(err)
	}
	tree, err := repo.Worktree()
	if err != nil {
		t.Fatal(err)
	}
	h, err := tree.Commit("the next one", &git.CommitOptions{AllowEmptyCommits: true, Author: &object.Signature{Name: "t", Email: "t@example.com", When: time.Now()}})
	if err != nil {
		t.Fatal(err)
	}
	if tag != "" {
		if _, err := repo.CreateTag(tag, h, nil); err != nil {
			t.Fatal(err)
		}
	}
	return h.String()
}

// rejected gives a status a commit whose deployment a person rejected, or a
// newer version replaced.
func rejected(st *gitops.BindingStatus, commit, reason string) {
	st.ApprovalCommit = commit
	st.Rejected(reason)
}

// An apply leaves out a binding that is paused, at a rejected version or outside
// its change window, says why, and runs the ones after it. It asks for the
// secrets of a binding that it leaves out only when a new commit may run.
func TestDeployGitOpsLeavesOutAHeldBinding(t *testing.T) {
	url, key, commit := signedStackRepo(t)
	status := func(set func(*gitops.BindingStatus)) gitops.BindingStatus {
		st := gitops.BindingStatus{Binding: "platform"}
		set(&st)
		return st
	}
	const notHere = "          auth_secret: \"!file:not-on-this-machine\"\n"
	for name, tc := range map[string]struct {
		st      gitops.BindingStatus
		secret  string
		window  string
		says    string // "" when the binding runs
		webhook bool
	}{
		"paused": {st: status(func(st *gitops.BindingStatus) { st.Pause("incident") }), secret: notHere,
			says: "it is paused: incident; gitops resume ends the pause"},
		"destroyed": {st: status((*gitops.BindingStatus).Destroyed), secret: notHere,
			says: "it is paused: destroyed by gitops destroy: gitops resume lets it install again; gitops resume ends the pause"},
		"rolled back": {st: status(func(st *gitops.BindingStatus) { st.RolledBack("a1a1a1", commit) }),
			says: "it is paused: rolled back to a1a1a1 by gitops rollback: paused until a commit other than " + commit + "; a new commit or gitops resume ends the pause"},
		"rolled back, then a new commit": {st: status(func(st *gitops.BindingStatus) { st.RolledBack("a1a1a1", "b2b2b2") })},
		"rejected": {st: status(func(st *gitops.BindingStatus) { rejected(st, commit, "Rejected") }),
			says: "a deployment of the commit " + commit[:12] + " was rejected; a new commit runs, and gitops sync or gitops run --force runs this one again"},
		"rejected, then a new commit": {st: status(func(st *gitops.BindingStatus) { rejected(st, "b2b2b2", "Rejected") })},
		"replaced by a newer version": {st: status(func(st *gitops.BindingStatus) { rejected(st, commit, "Superseded") })},
		"outside the window": {window: closedWindow(), secret: notHere,
			says: "it is outside its change window " + closedWindow() + ", which opens at " + time.Now().UTC().AddDate(0, 0, 3).Format("2006-01-02") + "T00:00:00Z"},
		"inside the window": {window: openWindow},
		"a tag that the filters no longer let in": {st: status(func(st *gitops.BindingStatus) { st.FollowedRef = "refs/tags/v2" }), secret: notHere, webhook: true,
			says: "it follows the tag v2, which its webhook filters no longer let in; a push that its webhook filters let in, or gitops sync, ends that"},
	} {
		t.Run(name, func(t *testing.T) {
			policy := ""
			if tc.window != "" {
				policy = "        policy:\n          window: \"" + tc.window + "\"\n"
			}
			if tc.webhook {
				policy = "        webhook:\n          secret_key: s\n          filter_tags: ['rel-*']\n"
			}
			after := "      - name: after\n        namespace: platform\n        region: eu\n" +
				"        forgejo:\n          url: " + url + "\n          subpath: stacks/platform\n" +
				"        verify:\n          public_keys: [\"" + strings.ReplaceAll(strings.TrimSpace(key), "\n", "\\n") + "\"]\n"
			const subpath = "          subpath: stacks/platform\n"
			plan := strings.Replace(gitopsPlan(t, url, key, policy), subpath, subpath+tc.secret, 1) + after
			r, first, api := gitopsRunner(t, plan)
			api.answers[bindingStatusCall] = bindingStatus(t, tc.st)
			api.answers["PUT /v1/rigger/stack/plan"] = "< HTTP/1.1 200 OK\n" + strings.Replace(gitopsPlanAnswer, `"install"`, `"unchanged"`, 1)

			var err error
			out := captureStdout(t, func() { err = r.deployGitOps(first, "token") })
			if err != nil {
				t.Fatal(err)
			}
			left, ran := "GitOps binding platform is left out: "+tc.says+"\n", "[OK] GitOps binding platform: "
			if tc.says == "" {
				left, ran = ran, "GitOps binding platform is left out"
			}
			if !strings.Contains(out, left) || strings.Contains(out, ran) || !strings.Contains(out, "[OK] GitOps binding after: ") {
				t.Errorf("want %q, printed\n%s", left, out)
			}
			for _, call := range api.calls {
				if strings.Contains(call, " /v1/var/") && !strings.HasPrefix(call, "GET ") {
					t.Errorf("a status was written: %s", call)
				}
			}
		})
	}
}

// Nothing else is asked and no value is made for a plan whose only binding is
// left out.
func TestDeployGitOpsWithoutABindingToRun(t *testing.T) {
	url, key, _ := signedStackRepo(t)
	r, first, api := gitopsRunner(t, gitopsPlan(t, url, key, ""))
	var st gitops.BindingStatus
	st.Pause("")
	api.answers[bindingStatusCall] = bindingStatus(t, st)
	if err := r.deployGitOps(first, "token"); err != nil {
		t.Fatal(err)
	}
	if want := []string{bindingStatusCall + "?namespace=platform&region=eu"}; !slices.Equal(api.calls, want) {
		t.Errorf("calls %v, want %v", api.calls, want)
	}
}

// A binding that somebody pauses while an earlier one runs is left out too.
func TestDeployGitOpsABindingPausedMeanwhile(t *testing.T) {
	url, key, _ := signedStackRepo(t)
	second := "      - name: second\n        namespace: platform\n        region: eu\n" +
		"        forgejo:\n          url: " + url + "\n          subpath: stacks/platform\n" +
		"        policy:\n          mode: plan-only\n          poll_interval: 'off'\n"
	r, first, api := gitopsRunner(t, gitopsPlan(t, url, key, "")+second)
	api.answers["PUT /v1/rigger/stack/plan"] = "< HTTP/1.1 200 OK\n" + strings.Replace(gitopsPlanAnswer, `"install"`, `"unchanged"`, 1)
	var st gitops.BindingStatus
	st.Pause("incident")
	const call = "GET /v1/var/gitops/second/status"
	api.queued = map[string][]string{call: {"< HTTP/1.1 404 Not Found\n"}}
	api.answers[call] = bindingStatus(t, st)

	var err error
	out := captureStdout(t, func() { err = r.deployGitOps(first, "token") })
	if err != nil || !strings.Contains(out, "[OK] GitOps binding platform: ") || strings.Contains(out, "[OK] GitOps binding second: ") ||
		strings.Count(out, "GitOps binding second is left out: it is paused: incident") != 1 {
		t.Fatalf("error %v, printed\n%s", err, out)
	}
}

// A binding runs at the tag or branch that a push chose for it, and not at the
// branch of the plan.
func TestDeployGitOpsRunsTheTagThatTheBindingFollows(t *testing.T) {
	url, _, _ := signedStackRepo(t)
	released := commitOnto(t, url, "v2")
	head := commitOnto(t, url, "")
	const policy = "        policy:\n          mode: plan-only\n          poll_interval: 'off'\n"
	for name, tc := range map[string]struct {
		st           gitops.BindingStatus
		commit, says string
	}{
		"a pushed tag":     {gitops.BindingStatus{FollowedRef: "refs/tags/v2"}, released, "/001, tag v2, mode plan-only)"},
		"nothing followed": {gitops.BindingStatus{}, head, "/001, mode plan-only)"},
	} {
		t.Run(name, func(t *testing.T) {
			r, first, api := gitopsRunner(t, gitopsPlan(t, url, "", policy+"        webhook:\n          secret_key: not-a-secret-of-anybody\n          filter_tags: ['v*']\n"))
			api.answers[bindingStatusCall] = bindingStatus(t, tc.st)
			api.answers["PUT /v1/rigger/stack/plan"] = "< HTTP/1.1 200 OK\n" + gitopsPlanAnswer
			var err error
			out := captureStdout(t, func() { err = r.deployGitOps(first, "token") })
			if err != nil || !strings.Contains(out, tc.says) {
				t.Fatalf("error %v, printed\n%s\nwant %q", err, out, tc.says)
			}
			if sent := sentTo(t, api, "PUT /v1/rigger/stack/plan?namespace=platform&region=eu"); sent.Origin["commit"] != tc.commit {
				t.Errorf("sent the commit %s, want %s", sent.Origin["commit"], tc.commit)
			}
		})
	}
}

// The tag that a push chose has the rejected version: the binding is left out,
// and gitops sync, which runs the branch, is not named. The branch may have a
// rejected version too, which does not matter for a binding that follows a tag.
func TestDeployGitOpsARejectedTag(t *testing.T) {
	url, _, _ := signedStackRepo(t)
	released := commitOnto(t, url, "v2")
	head := commitOnto(t, url, "")
	const more = "        policy:\n          mode: plan-only\n          poll_interval: 'off'\n" +
		"        webhook:\n          secret_key: not-a-secret-of-anybody\n          filter_tags: ['v*']\n"
	for name, tc := range map[string]struct{ commit, says string }{
		"the version of the tag": {released, "GitOps binding platform is left out: a deployment of the commit " + released[:12] +
			" was rejected; a new commit runs, and gitops run --force runs this one again\n"},
		"the version of the branch": {head, "/001, tag v2, mode plan-only)"},
	} {
		t.Run(name, func(t *testing.T) {
			r, first, api := gitopsRunner(t, gitopsPlan(t, url, "", more))
			st := gitops.BindingStatus{FollowedRef: "refs/tags/v2"}
			rejected(&st, tc.commit, "Rejected")
			api.answers[bindingStatusCall] = bindingStatus(t, st)
			api.answers["PUT /v1/rigger/stack/plan"] = "< HTTP/1.1 200 OK\n" + gitopsPlanAnswer
			var err error
			out := captureStdout(t, func() { err = r.deployGitOps(first, "token") })
			if err != nil || !strings.Contains(out, tc.says) {
				t.Fatalf("error %v, printed\n%s\nwant %q", err, out, tc.says)
			}
			sent := slices.ContainsFunc(api.calls, func(call string) bool { return strings.HasPrefix(call, "PUT ") })
			if sent != (tc.commit == head) {
				t.Errorf("sent %t: %v", sent, api.calls)
			}
		})
	}
}

// An apply that cannot read a status does not know whether the binding is
// paused: it stops, and no stack is sent.
func TestDeployGitOpsNeedsTheStatus(t *testing.T) {
	url, key, _ := signedStackRepo(t)
	for name, tc := range map[string]struct{ answer, says string }{
		"no right":        {"< HTTP/1.1 403 Forbidden\nPermission denied", "reading the status of the binding platform: HTTP 403"},
		"a broken server": {"< HTTP/1.1 500 Internal Server Error\nno leader", "reading the status of the binding platform: HTTP 500: no leader"},
	} {
		t.Run(name, func(t *testing.T) {
			r, first, api := gitopsRunner(t, gitopsPlan(t, url, key, ""))
			api.answers[bindingStatusCall] = tc.answer
			err := r.deployGitOps(first, "token")
			if err == nil || !strings.Contains(err.Error(), tc.says) {
				t.Fatalf("got %v, want %q", err, tc.says)
			}
			if slices.ContainsFunc(api.calls, func(call string) bool { return strings.HasPrefix(call, "PUT ") }) {
				t.Fatalf("calls %v", api.calls)
			}
		})
	}
}

func TestDeployGitOpsNeedsATokenAndALinuxServer(t *testing.T) {
	url, key, _ := signedStackRepo(t)

	// With ACLs and no management token nothing is run.
	r, first, api := gitopsRunner(t, gitopsPlan(t, url, key, ""))
	if err := r.deployGitOps(first, ""); err != nil {
		t.Fatal(err)
	}
	if len(api.calls) != 0 {
		t.Fatalf("calls %v", api.calls)
	}

	first.node.Platform = "windows"
	err := r.deployGitOps(first, "token")
	if err == nil || !strings.Contains(err.Error(), "Windows") || len(api.calls) != 0 {
		t.Fatalf("got %v, calls %v", err, api.calls)
	}
}

// A rigger section with bindings only has no stack of the plan to apply.
func TestDeployRiggerWithBindingsOnly(t *testing.T) {
	url, key, _ := signedStackRepo(t)
	r, first, api := gitopsRunner(t, gitopsPlan(t, url, key, ""))

	if err := r.deployRigger(first, "token"); err != nil {
		t.Fatal(err)
	}
	if len(api.calls) != 0 {
		t.Fatalf("calls %v", api.calls)
	}
}

// An apply of a binding whose followed tag somebody deleted ends with an error that
// says so, and what ends it. Another failed fetch does not say it.
func TestDeployGitOpsAFollowedTagThatIsGone(t *testing.T) {
	url, key, commit := signedStackRepo(t)
	const (
		filters = "        webhook:\n          secret_key: s\n          filter_tags: ['v*']\n"
		gone    = "; the tag v9, which a push chose, is gone from the repository: gitops sync goes back to the branch of the plan"
	)
	for name, tc := range map[string]struct {
		url string
		set func(*gitops.BindingStatus)
		say bool
	}{
		"at the run":                {url, func(*gitops.BindingStatus) {}, true},
		"at the look at the head":   {url, func(st *gitops.BindingStatus) { rejected(st, commit, "Rejected") }, true},
		"a repository that is gone": {url + "-gone", func(*gitops.BindingStatus) {}, false},
	} {
		t.Run(name, func(t *testing.T) {
			r, first, api := gitopsRunner(t, gitopsPlan(t, tc.url, key, filters))
			st := gitops.BindingStatus{FollowedRef: "refs/tags/v9"}
			tc.set(&st)
			api.answers[bindingStatusCall] = bindingStatus(t, st)
			var err error
			captureStdout(t, func() { err = r.deployGitOps(first, "token") })
			if err == nil || strings.HasSuffix(err.Error(), gone) != tc.say || !strings.HasPrefix(err.Error(), "gitops binding platform: ") {
				t.Fatalf("got %v", err)
			}
		})
	}
}

// waits is a status whose last version waits for approval, and releaseReady the answer of
// the servers for its release.
func waits(commit string) gitops.BindingStatus {
	return gitops.BindingStatus{Binding: "platform", Phase: gitops.PhaseAwaitingApproval, ApprovalCommit: commit,
		AwaitingApproval: []gitops.GatedRelease{{Stack: "demo", Namespace: "production", Release: "cache"}}}
}

func releaseReady(status, reason string) string {
	return "< HTTP/1.1 200 OK\n" + `{"Namespace":"production","Name":"cache","Status":{"phase":"deployed","conditions":[{"type":"Ready","status":"` + status + `","reason":"` + reason + `"}]}}`
}

// An apply asks the servers whether the last version was rejected: no daemon may have
// looked since.
func TestDeployGitOpsARejectionThatTheStatusDoesNotHave(t *testing.T) {
	url, key, commit := signedStackRepo(t)
	for name, tc := range map[string]struct {
		release, says string
		runs          bool
	}{
		"rejected": {releaseReady("False", "Rejected"), "is left out: a deployment of the commit " + commit[:12] + " was rejected", false},
		"it waits": {releaseReady("Unknown", "AwaitingApproval"), "[OK] GitOps binding platform", true},
		"no answer": {"< HTTP/1.1 500 Internal Server Error\nno leader",
			"[WARN] GitOps binding platform: the deployments that wait for approval were not looked at: ", true},
	} {
		t.Run(name, func(t *testing.T) {
			r, first, api := gitopsRunner(t, gitopsPlan(t, url, key, ""))
			api.answers[bindingStatusCall] = bindingStatus(t, waits(commit))
			api.answers["GET /v1/release/cache"] = tc.release
			api.answers["PUT /v1/rigger/stack/plan"] = "< HTTP/1.1 200 OK\n" + strings.Replace(gitopsPlanAnswer, `"install"`, `"unchanged"`, 1)
			var err error
			out := captureStdout(t, func() { err = r.deployGitOps(first, "token") })
			if err != nil || !strings.Contains(out, tc.says) || strings.Contains(out, "[OK] GitOps binding platform") != tc.runs {
				t.Fatalf("error %v, printed\n%s", err, out)
			}
		})
	}
}
