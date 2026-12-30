// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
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

	"github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/object"

	"github.com/bacanoo-io/norca-deployer/internal/gitops"
	"github.com/bacanoo-io/norca-deployer/internal/state"
)

// writeFiles writes files, by their slash separated names, under dir.
func writeFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()

	for name, data := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(p, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// testStackHCL is the stack.hcl writeStack writes.
const testStackHCL = "rigger {\n  name      = \"platform\"\n  namespace = \"platform\"\n}\n"

// writeStack writes a stack.hcl into the directory dir next to the plan,
// and returns the directory.
func writeStack(t *testing.T, r *Runner, dir string) string {
	t.Helper()

	dir = filepath.Join(r.plan.BaseDir(), dir)
	writeFiles(t, dir, map[string]string{"stack.hcl": testStackHCL})

	return dir
}

// registryRepo is the repository of a registry with the module api 1.0.0,
// tagged as a registry tags a version (api/v1.0.0). It returns its file://
// address.
func registryRepo(t *testing.T) string {
	t.Helper()

	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"modules/api/metadata.hcl":  "module {\n  name    = \"api\"\n  version = \"1.0.0\"\n}\n",
		"modules/api/variables.hcl": "variable \"replicas\" {\n  default = 1\n}\n",
	})

	repo, err := git.PlainInit(dir, false)
	if err != nil {
		t.Fatal(err)
	}

	w, err := repo.Worktree()
	if err != nil {
		t.Fatal(err)
	}

	if err := w.AddWithOptions(&git.AddOptions{All: true}); err != nil {
		t.Fatal(err)
	}

	h, err := w.Commit("api 1.0.0", &git.CommitOptions{Author: &object.Signature{Name: "t", Email: "t@example.com", When: time.Now()}})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := repo.CreateTag("api/v1.0.0", plumbing.NewHash(h.String()), nil); err != nil {
		t.Fatal(err)
	}

	p := filepath.ToSlash(dir)
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}

	return "file://" + p
}

// archiveFiles are the files of a package by name.
func archiveFiles(t *testing.T, archive []byte) map[string]string {
	t.Helper()

	gz, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		t.Fatal(err)
	}

	tr := tar.NewReader(gz)
	files := map[string]string{}

	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return files
		}

		if err != nil {
			t.Fatal(err)
		}

		data, err := io.ReadAll(tr)
		if err != nil {
			t.Fatal(err)
		}

		files[h.Name] = string(data)
	}
}

// riggerAnswers has the fake servers of the region eu plan the install of
// one release and apply it as an operation that succeeds.
func riggerAnswers(api *apiRecorder) {
	api.answers[regionsCall] = "< HTTP/1.1 200 OK\n" + `["eu"]`
	api.answers["PUT /v1/rigger/stack/plan"] = "< HTTP/1.1 200 OK\n" + gitopsPlanAnswer
	api.answers["PUT /v1/rigger/stack/apply"] = "< HTTP/1.1 200 OK\n" +
		`{"namespace":"platform","name":"` + gitopsOperation + `","spec":{"stack":"platform","action":"apply"},"status":{"phase":"Running"}}`
	api.answers["GET /v1/rigger/operation/"+gitopsOperation+"/log"] = "< HTTP/1.1 200 OK\n" +
		`{"Lines":[{"Seq":1,"Line":{"level":"INFO","msg":"done","release":"cache"}}],"Phase":"Succeeded","Finished":true}`
	api.answers["GET /v1/object/rigger.norca.io/Operation/"+gitopsOperation] = "< HTTP/1.1 200 OK\n" +
		`{"Name":"` + gitopsOperation + `","Status":{"phase":"Succeeded","outcomes":[{"namespace":"platform","release":"cache","action":"install","revision":1}]}}`
}

// The stack of the plan goes to the servers as the package of the Rigger
// library, through the API of the first server: a stack written in the
// plan is synced first, its lock file kept in the state, and the module of
// its registry is in the package as it was fetched, which the servers load
// without fetching anything.
func TestDeployRigger_UploadsPackage(t *testing.T) {
	registry := registryRepo(t)
	r, first, api := bootstrapRunner(t, bootstrapPlan+`
rigger:
  sync_registries: [acme]
  stack: |
    rigger {
      name      = "platform"
      namespace = "platform"

      registry "acme" {
        source = "`+registry+`"
      }
    }

    module "api" {
      source  = "acme/api"
      version = "~> 1.0"
    }
`)
	riggerAnswers(api)

	if err := r.deployRigger(first, "token"); err != nil {
		t.Fatal(err)
	}

	// The servers answer first; the registry is synced before the stack
	// is sent.
	want := []string{
		regionsCall,
		"PUT /v1/rigger/registry/acme/sync",
		"PUT /v1/rigger/stack/plan?namespace=platform",
		"PUT /v1/rigger/stack/apply?namespace=platform",
		"GET /v1/rigger/operation/" + gitopsOperation + "/log?namespace=platform&wait=10s",
		"GET /v1/object/rigger.norca.io/Operation/" + gitopsOperation + "?namespace=platform",
		"GET /v1/release/cache?namespace=platform",
	}
	if !slices.Equal(api.calls, want) {
		t.Fatalf("calls:\n%s\nwant:\n%s", strings.Join(api.calls, "\n"), strings.Join(want, "\n"))
	}

	lock, err := os.ReadFile(filepath.Join(r.store.Path("rigger-stack"), riggerLockFile))
	if err != nil || !strings.Contains(string(lock), `"acme/api"`) || !strings.Contains(string(lock), `"1.0.0"`) {
		t.Fatalf("the lock file in the state = %q, %v", lock, err)
	}

	sent := sentTo(t, api, want[3])

	files := archiveFiles(t, sent.Files)
	for _, name := range []string{
		"rigger.package.json", "stack.hcl", riggerLockFile,
		".rigger-sources/modules/acme_api_1.0.0/modules/api/metadata.hcl",
	} {
		if _, ok := files[name]; !ok {
			t.Errorf("the package has no %s: %v", name, slices.Sorted(maps.Keys(files)))
		}
	}

	if files[riggerLockFile] != string(lock) {
		t.Errorf("the lock file of the package is not the one of the state")
	}

	stack, err := gitops.LoadPackage(t.Context(), sent.Files)
	if err != nil {
		t.Fatalf("the servers would refuse the package: %v", err)
	}

	if m := stack.PackageManifest(); len(m.Sources) != 1 || m.Sources[0].Source != "acme/api" {
		t.Errorf("the sources of the package = %+v, want acme/api", m.Sources)
	}

	if sent.ValuesJSON != nil || sent.Prune {
		t.Errorf("values %v, prune %t: the plan gives none", sent.ValuesJSON, sent.Prune)
	}
}

// After a restore the stack of a plan waits until the user says it with a flag, once. The mark for
// that is in the cluster, so an apply of every other directory knows it too.
func TestDeployRigger_AfterRestore(t *testing.T) {
	const stack = "\nrigger:\n  stack_dir: stacks/platform\n"
	// The directory of the restore has no stack, and CI has another one.
	home, first, api := bootstrapRunner(t, bootstrapPlan)
	riggerAnswers(api)
	directory := func() *Runner {
		r, _, _ := bootstrapRunner(t, bootstrapPlan+stack)
		writeStack(t, r, "stacks/platform")
		return r
	}
	run := func(r *Runner, token string) (string, error) {
		t.Helper()
		api.calls = nil
		var err error
		out := captureStdout(t, func() { err = r.deployRigger(first, token) })
		return out, err
	}
	begun := time.Date(2026, 12, 30, 9, 15, 0, 0, time.UTC)
	s := &restoreRun{r: home, st: &state.Restore{ID: "0a1b", Region: "eu", Backup: restoredID, BackupTime: begun.Add(-144 * time.Hour), StartedAt: begun}}
	hold := func() {
		t.Helper()
		if err := s.holdStack(t.Context(), remoteAPI{cli: first.cli(home, "token")}); err != nil {
			t.Fatal(err)
		}
	}
	hold()

	// Without the flag nothing is sent, however often an apply runs, and a plan without a stack
	// leaves the mark as it is.
	ci := directory()
	for _, r := range []*Runner{ci, directory(), home, ci} {
		out, err := run(r, "token")
		if err != nil || len(api.calls) > 1 || api.mark == nil {
			t.Fatalf("%v, calls %q, the mark %v", err, api.calls, api.mark)
		}
		if r == home {
			continue
		}
		for _, want := range []string{"The Rigger stack is left out: ", "the restore of 2026-12-30 09:15 UTC", restoredID + " back, taken on 2026-12-24 09:15 UTC", "norca-deployer apply --after-restore"} {
			if !strings.Contains(out, want) {
				t.Fatalf("no %q in\n%s", want, out)
			}
		}
	}

	// Without an answer nobody knows whether the stack may run.
	const get = "GET /v1/var/" + stackMarkPath
	const purge = "norca var purge -region=eu -namespace=default " + stackMarkPath // the way on
	for answer, want := range map[string]string{
		"< HTTP/1.1 403 Forbidden\nPermission denied":                                                    "the token has no right to read the Variable " + stackMarkPath + " in the namespace default",
		"< HTTP/1.1 500 Internal Server Error\nno cluster leader":                                        "HTTP 500: no cluster leader",
		"< HTTP/1.1 500 Internal Server Error\nvariable error: decrypt: no such key \"37f2\" in keyring": purge,
		"< HTTP/1.1 200 OK\n" + `{"Items":{"restore":"{"}}`:                                              purge,
		"< HTTP/1.1 200 OK\n" + `{"Items":{"something":"else"}}`:                                         purge,
	} {
		api.answers[get] = answer
		for _, flag := range []bool{false, true} {
			ci.AfterRestore = flag
			if _, err := run(ci, "token"); err == nil || !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), stackMarkPath) ||
				strings.Contains(err.Error(), purge) != (want == purge) || len(api.calls) > 2 {
				t.Errorf("flag %t: got %v, want %q, calls %q", flag, err, want, api.calls)
			}
		}
	}
	delete(api.answers, get)

	// A run that fails or has no token leaves the next one waiting.
	r := directory()
	r.AfterRestore = true
	if _, err := run(r, ""); err != nil || api.mark == nil {
		t.Fatalf("without a token: %v, the mark %v", err, api.mark)
	}
	api.answers["PUT /v1/rigger/stack/plan"] = "< HTTP/1.1 500 Internal Server Error\nno"
	if _, err := run(r, "token"); err == nil || api.mark == nil {
		t.Fatalf("a refused stack: %v, the mark %v", err, api.mark)
	}

	// The run ends after the stack and before the mark is gone. The next one does both again.
	riggerAnswers(api)
	const remove = "DELETE /v1/var/" + stackMarkPath
	api.answers[remove] = "< HTTP/1.1 500 Internal Server Error\nno leader"
	if _, err := run(r, "token"); err == nil || !strings.Contains(err.Error(), "no leader") || api.mark == nil {
		t.Fatalf("the mark is not removed: %v, %v", err, api.mark)
	}
	delete(api.answers, remove)
	ci.AfterRestore = false
	if out, err := run(ci, "token"); err != nil || !strings.Contains(out, "is left out") {
		t.Fatalf("%v\n%s", err, out)
	}
	const apply = "PUT /v1/rigger/stack/apply?namespace=platform"
	if _, err := run(r, "token"); err != nil || api.mark != nil || !slices.Contains(api.calls, apply) {
		t.Fatalf("%v, the mark %v, calls %q", err, api.mark, api.calls)
	}

	// The flag of one directory was enough for all.
	if out, err := run(ci, "token"); err != nil || strings.Contains(out, "left out") || !slices.Contains(api.calls, apply) {
		t.Fatalf("%v, calls %q\n%s", err, api.calls, out)
	}

	// The mark of a restore that ended meanwhile stays.
	hold()
	mark, err := heldStack(t.Context(), remoteAPI{cli: first.cli(home, "token")}, home.plan)
	if err != nil {
		t.Fatal(err)
	}
	api.mark.ModifyIndex++
	if err := releaseStack(t.Context(), remoteAPI{cli: first.cli(home, "token")}, home.plan, mark); err == nil || api.mark == nil {
		t.Errorf("a later mark: %v, %v", err, api.mark)
	}
}

// The values of a stack directory are those of the values files, the
// nodes of the inventory and vars, a later one winning: a text of vars
// stays a text for a string, a number and a bool, which the servers
// convert, and is an expression for another type, as norca rigger reads a
// --var.
func TestDeployRigger_Values(t *testing.T) {
	r, first, api := bootstrapRunner(t, bootstrapPlan+`
rigger:
  stack_dir: stacks/platform
  values: [stacks/platform/values/prod.vars.hcl, site/prod.vars.hcl]
  vars: {count: "3", tags: '["a", "b"]', name: "007", label: "1e3"}
  pass_nodes: true
  prune: true
`)
	dir := writeStack(t, r, "stacks/platform")
	writeFiles(t, dir, map[string]string{
		"variables.hcl": "variable \"count\" {\n  type = number\n}\n\nvariable \"tags\" {\n  type = list(string)\n}\n\n" +
			"variable \"name\" {\n  type = string\n}\n\nvariable \"label\" {\n  default = \"x\"\n}\n\n" +
			"variable \"region_size\" {\n  type = number\n}\n\nvariable \"deployer_nodes\" {\n  type = any\n}\n",
		"values/prod.vars.hcl": "count = 1\nregion_size = 1\n",
		// The local state of a stack and the secrets of a working directory
		// are no files of a stack.
		".rigger/generated": "secret",
		".env":              "TOKEN=x",
	})
	writeFiles(t, r.plan.BaseDir(), map[string]string{"site/prod.vars.hcl": "region_size = 2\n"})
	riggerAnswers(api)
	api.answers["PUT /v1/rigger/stack/plan"] = "< HTTP/1.1 200 OK\n" + strings.Replace(gitopsPlanAnswer, `"install"`, `"unchanged"`, 1)

	if err := r.deployRigger(first, "token"); err != nil {
		t.Fatal(err)
	}

	if want := []string{regionsCall, "PUT /v1/rigger/stack/plan?namespace=platform"}; !slices.Equal(api.calls, want) {
		t.Fatalf("calls %v, want %v", api.calls, want)
	}

	// The servers were asked first whether the stack changed; the fake
	// cannot tell, and the stack is sent.
	if api.checks != 1 {
		t.Errorf("%d checks, want 1", api.checks)
	}

	sent := sentTo(t, api, api.calls[1])
	if !sent.Prune {
		t.Error("prune was not sent")
	}

	nodes, err := json.Marshal(sent.ValuesJSON["deployer_nodes"])
	if err != nil {
		t.Fatal(err)
	}

	delete(sent.ValuesJSON, "deployer_nodes")

	got, err := json.Marshal(sent.ValuesJSON)
	if err != nil {
		t.Fatal(err)
	}

	if want := `{"count":"3","label":"1e3","name":"007","region_size":2,"tags":["a","b"]}`; string(got) != want {
		t.Errorf("values %s, want %s", got, want)
	}

	if want := `{"s1":{"address":"10.0.0.1","client":false,"datacenter":"dc1","host":"10.0.0.1","hostname":"s1",` +
		`"meta":{},"node_class":"","node_pool":"","role":"voter","server":true}}`; string(nodes) != want {
		t.Errorf("deployer_nodes %s, want %s", nodes, want)
	}

	files := archiveFiles(t, sent.Files)
	if _, ok := files[".env"]; ok {
		t.Error("a hidden file of the stack directory is in the package")
	}

	if _, ok := files["values/prod.vars.hcl"]; !ok {
		t.Error("the values directory of the stack is not in the package")
	}
}

// The stack is sent once the servers answer: their API is read again until
// the health timeout of the plan, and a cluster whose servers never answer
// fails the stage with what the stack waits for.
func TestDeployRigger_WaitsForServers(t *testing.T) {
	old := healthPollInterval
	healthPollInterval = time.Millisecond
	t.Cleanup(func() { healthPollInterval = old })

	t.Run("answered late", func(t *testing.T) {
		r, first, api := bootstrapRunner(t, bootstrapPlan+"\nrigger:\n  stack_dir: stacks/platform\n")
		writeStack(t, r, "stacks/platform")
		riggerAnswers(api)
		api.queued[regionsCall] = []string{"< HTTP/1.1 502 Bad Gateway\nno leader", "< HTTP/1.1 500 Internal Server Error\nno leader"}

		if err := r.deployRigger(first, "token"); err != nil {
			t.Fatal(err)
		}

		n := slices.Index(api.calls, "PUT /v1/rigger/stack/plan?namespace=platform")
		if n != 3 || !slices.Equal(api.calls[:3], []string{regionsCall, regionsCall, regionsCall}) {
			t.Fatalf("calls %v, want the regions read three times before the plan", api.calls)
		}
	})

	t.Run("never answered", func(t *testing.T) {
		r, first, api := bootstrapRunner(t, bootstrapPlan+"\nupgrade: {health_timeout: 1}\nrigger:\n  stack_dir: stacks/platform\n")
		writeStack(t, r, "stacks/platform")
		api.answers[regionsCall] = "< HTTP/1.1 502 Bad Gateway\nno leader"

		err := r.deployRigger(first, "token")
		if want := "the servers did not answer within 1s: the Rigger stack runs after the cluster is up"; err == nil || err.Error() != want {
			t.Fatalf("got %v, want %q", err, want)
		}

		if slices.ContainsFunc(api.calls, func(c string) bool { return c != regionsCall }) {
			t.Errorf("calls %v: the stack was sent to servers that did not answer", api.calls)
		}
	})
}

// apply --adopt reaches the rigger stage for that apply: the request takes
// over. Without it the servers' refusal of a take-over names the flag of
// apply, the command that ran.
func TestDeployRigger_Adopt(t *testing.T) {
	refusal := "< HTTP/1.1 409 Conflict\n" + "release platform/cache takes over namespace apps, which exists and no release owns: " +
		"it is taken over only when asked to (adopt; the flag --adopt)"

	for _, tt := range []struct {
		name  string
		adopt bool
	}{
		{"with --adopt", true},
		{"without", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r, first, api := bootstrapRunner(t, bootstrapPlan+"\nrigger:\n  stack_dir: stacks/platform\n")
			writeStack(t, r, "stacks/platform")
			riggerAnswers(api)
			r.Adopt = tt.adopt
			if !tt.adopt {
				api.answers["PUT /v1/rigger/stack/apply"] = refusal
			}

			err := r.deployRigger(first, "token")
			if tt.adopt {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || !strings.Contains(err.Error(), "take it over with norca-deployer apply --adopt, for this run only") {
				t.Fatalf("got %v, want the refusal that names norca-deployer apply --adopt", err)
			}

			var sent struct{ Adopt bool }
			if err := json.Unmarshal([]byte(api.bodies["PUT /v1/rigger/stack/apply?namespace=platform"]), &sent); err != nil {
				t.Fatal(err)
			}
			if sent.Adopt != tt.adopt {
				t.Fatalf("the apply took over: %t, want %t", sent.Adopt, tt.adopt)
			}
		})
	}
}

// Without a management token the stack is not applied: the servers refuse
// every request of it.
func TestDeployRigger_WithoutToken(t *testing.T) {
	r, first, api := bootstrapRunner(t, bootstrapPlan+"\nrigger:\n  stack_dir: stacks/platform\n")
	writeStack(t, r, "stacks/platform")

	if err := r.deployRigger(first, ""); err != nil || len(api.calls) != 0 {
		t.Fatalf("got %v, calls %v", err, api.calls)
	}
}

// The stack goes through the CLI of the first server as the bindings do,
// which a Windows server does not take.
func TestDeployRigger_RefusesWindowsServer(t *testing.T) {
	r, first, api := bootstrapRunner(t, bootstrapPlan+"\nrigger:\n  stack_dir: stacks/platform\n")
	writeStack(t, r, "stacks/platform")
	first.node.Platform = "windows"

	err := r.deployRigger(first, "token")
	if err == nil || !strings.Contains(err.Error(), "Windows server") || len(api.calls) != 0 {
		t.Fatalf("got %v, calls %v", err, api.calls)
	}
}

// A stack of stack_dir may use modules beside it (../modules): it is
// packed from the directory of the plan, and only its files and the
// modules it uses are in the package.
func TestDeployRigger_ModulesBesideTheStack(t *testing.T) {
	r, first, api := bootstrapRunner(t, bootstrapPlan+"\nrigger:\n  stack_dir: stacks/platform\n")
	dir := writeStack(t, r, "stacks/platform")
	writeFiles(t, dir, map[string]string{"stack.hcl": testStackHCL + "\nmodule \"db\" {\n  source = \"../../modules/db\"\n}\n"})
	writeFiles(t, r.plan.BaseDir(), map[string]string{
		"modules/db/metadata.hcl":    "module {\n  name    = \"db\"\n  version = \"1.0.0\"\n}\n",
		"modules/other/metadata.hcl": "module {\n  name    = \"other\"\n  version = \"1.0.0\"\n}\n",
	})
	riggerAnswers(api)

	if err := r.deployRigger(first, "token"); err != nil {
		t.Fatal(err)
	}

	names := slices.Sorted(maps.Keys(archiveFiles(t, sentTo(t, api, "PUT /v1/rigger/stack/plan?namespace=platform").Files)))
	if !slices.ContainsFunc(names, func(n string) bool { return strings.HasSuffix(n, "modules/db/metadata.hcl") }) {
		t.Fatalf("the package has no module db: %v", names)
	}
	for _, n := range names {
		if strings.Contains(n, "other") || strings.HasPrefix(n, "certs/") || strings.Contains(n, "plan") {
			t.Errorf("the package has %s, which the stack does not use", n)
		}
	}
}

// A stack the servers would refuse fails before anything is sent: here one
// whose lock file does not pin its module.
func TestDeployRigger_StackNotPacked(t *testing.T) {
	r, first, api := bootstrapRunner(t, bootstrapPlan+"\nrigger:\n  stack_dir: stacks/platform\n")
	dir := writeStack(t, r, "stacks/platform")
	writeFiles(t, dir, map[string]string{"stack.hcl": testStackHCL + "\nmodule \"api\" {\n  source  = \"acme/api\"\n  version = \"1.0.0\"\n}\n"})
	riggerAnswers(api)

	err := r.deployRigger(first, "token")
	if err == nil || !strings.Contains(err.Error(), "the stack was not packed") || !strings.Contains(err.Error(), "rigger.lock.hcl") {
		t.Fatalf("got %v", err)
	}

	if !api.asked(regionsCall) {
		t.Errorf("calls %v: a stack that was not packed was sent", api.calls)
	}
}

// Everything in the directory of a stack goes to the servers: the
// directory of the plan, with the keys of the cluster in certs/, is never
// the stack or inside it.
func TestDeployRiggerRefusesStackAroundThePlan(t *testing.T) {
	r, first, api := bootstrapRunner(t, bootstrapPlan+"\nrigger:\n  stack_dir: .\n")
	writeStack(t, r, ".")
	riggerAnswers(api)

	err := r.deployRigger(first, "token")
	if err == nil || !strings.Contains(err.Error(), "directory of its own") {
		t.Fatalf("deployRigger of a stack in the directory of the plan = %v, want an error", err)
	}

	if !api.asked(regionsCall) {
		t.Errorf("calls %v: want nothing sent", api.calls)
	}
}

// A stack directory that is missing is named in the error, before
// anything is packed or sent.
func TestDeployRiggerRefusesMissingStackDirectory(t *testing.T) {
	r, first, api := bootstrapRunner(t, bootstrapPlan+"\nrigger:\n  stack_dir: stacks/platform\n")
	riggerAnswers(api)

	err := r.deployRigger(first, "token")
	if err == nil || !strings.Contains(err.Error(), "stack.hcl") || !strings.Contains(err.Error(), filepath.Join("stacks", "platform")) {
		t.Fatalf("deployRigger of a missing stack directory = %v, want an error that names the directory and stack.hcl", err)
	}

	if !api.asked(regionsCall) {
		t.Fatalf("calls %v: want nothing sent for a missing stack directory", api.calls)
	}
}

// The plan of "apply -c plan.yaml" has relative paths: the directory of the
// stack is an absolute one, whatever the working directory.
func TestRiggerStackDirIsAbsolute(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)

	plan := `
metadata: {name: dev, region: eu}
release: {version: v0.2.0}
rigger:
  stack_dir: stacks/platform
inventory:
  masters:
    - {host: 10.0.0.1, hostname: s1}
`
	if err := os.WriteFile("plan.yaml", []byte(plan), 0o600); err != nil {
		t.Fatal(err)
	}

	p := loadPlanFile(t, "plan.yaml")
	r := NewRunner(p, nil)

	var err error
	if r.store, err = state.Open(p, nil); err != nil {
		t.Fatal(err)
	}

	want := writeStack(t, r, "stacks/platform")
	if want, err = filepath.Abs(want); err != nil {
		t.Fatal(err)
	}

	got, err := r.riggerStackDir(p.Rigger.StackDir, "")
	if err != nil || got != want {
		t.Fatalf("riggerStackDir = %q, %v, want %q", got, err, want)
	}

	got, err = r.riggerStackDir("", testStackHCL)
	if err != nil || !filepath.IsAbs(got) {
		t.Fatalf("riggerStackDir of a stack written in the plan = %q, %v, want an absolute directory", got, err)
	}
}
