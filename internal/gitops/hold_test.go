// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// A run by hand waits as the daemon does: for gitops resume, for a new commit
// after a rollback or a rejection, and for the change window.
func TestBindingStatus_Held(t *testing.T) {
	t.Parallel()
	const (
		paused = "it is paused: incident; gitops resume ends the pause"
		again  = "it is paused: rolled back to a1a1a1 by gitops rollback: paused until a commit other than b2b2b2; a new commit or gitops resume ends the pause"
		window = "it is outside its change window Mon-Fri 07:00-19:00 UTC, which opens at 2026-12-07T07:00:00Z"
		reject = "a deployment of the commit b2b2b2b2b2b2 was rejected; a new commit runs"
		bad    = "b2b2b2b2b2b2b2b2"
	)
	weekday, weekend := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC), time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	local := weekend.Local()
	yesterday := time.Date(local.Year(), local.Month(), local.Day()-1, 0, 0, 0, 0, time.Local)
	errGit := errors.New("the Git host does not answer")
	byHand := func(st *BindingStatus) { st.Pause("incident") }
	rollback := func(st *BindingStatus) { st.RolledBack("a1a1a1", "b2b2b2") }
	rejected := func(st *BindingStatus) { rejects(st, bad, reasonRejected) }

	for name, tc := range map[string]struct {
		set    func(*BindingStatus)
		window string
		mode   string
		source bool
		now    time.Time
		head   string
		err    error
		fails  bool // also with ErrNoHead
		held   bool // whatever the head is
		want   string
		asked  bool // the head
	}{
		"no status":                                     {now: weekday},
		"paused":                                        {set: byHand, now: weekday, want: paused},
		"paused without a reason":                       {set: func(st *BindingStatus) { st.Pause("") }, now: weekday, want: "it is paused; gitops resume ends the pause"},
		"destroyed":                                     {set: (*BindingStatus).Destroyed, now: weekday, want: "it is paused: destroyed by gitops destroy: gitops resume lets it install again; gitops resume ends the pause"},
		"paused, outside the window":                    {set: byHand, window: "Mon-Fri 07:00-19:00 UTC", now: weekend, want: paused + "; and " + window},
		"paused, only plans":                            {set: byHand, mode: config.GitOpsModePlanOnly, now: weekday, want: paused},
		"rolled back":                                   {set: rollback, now: weekday, head: "b2b2b2", want: again, asked: true},
		"rolled back, a new commit":                     {set: rollback, now: weekday, head: "c3c3c3", asked: true},
		"rolled back, the start of an ID":               {set: rollback, now: weekday, head: "B2b2", want: again, asked: true},
		"rolled back, another start":                    {set: rollback, now: weekday, head: "b2b3", asked: true},
		"rolled back, no commit":                        {set: rollback, now: weekday, head: "", want: again, asked: true},
		"rolled back, the tag is gone":                  {set: rollback, now: weekday, err: ErrNoHead, want: again, asked: true},
		"rolled back, no answer":                        {set: rollback, now: weekday, err: errGit, asked: true},
		"rolled back, outside the window":               {set: rollback, window: "Mon-Fri 07:00-19:00 UTC", now: weekend, head: "b2b2b2", want: window + "; and " + again, asked: true},
		"rolled back, a new commit, outside the window": {set: rollback, window: "Mon-Fri 07:00-19:00 UTC", now: weekend, head: "c3c3c3", want: window, asked: true},
		// Held in any case, so an unknown head stops nothing, and nobody misses a reason.
		"rolled back, no answer, outside the window": {set: rollback, window: "Mon-Fri 07:00-19:00 UTC", now: weekend, err: errGit, held: true, want: window + "; and " + again, asked: true},
		"rejected, no answer, paused":                {set: func(st *BindingStatus) { rejected(st); byHand(st) }, now: weekday, err: errGit, held: true, want: paused + "; and " + reject, asked: true},
		"rolled back and rejected, outside the window": {set: func(st *BindingStatus) { rejected(st); st.RolledBack("a1a1a1", bad) }, window: "Mon-Fri 07:00-19:00 UTC", now: weekend, head: bad,
			want: window + "; and it is paused: rolled back to a1a1a1 by gitops rollback: paused until a commit other than " + bad + "; a new commit or gitops resume ends the pause; and " + reject, asked: true},
		// A version is no hash: 1.2.1 is another one than 1.2.10.
		"rolled back, a published stack": {set: func(st *BindingStatus) { st.RolledBack("1.2.0", "1.2.10") }, source: true, now: weekday, head: "1.2.1", asked: true},
		"rejected":                       {set: rejected, now: weekday, head: bad, want: reject, asked: true},
		"rejected, a new commit":         {set: rejected, now: weekday, head: "c3c3c3", asked: true},
		"rejected, the start of an ID":   {set: rejected, now: weekday, head: "B2b2b2", want: reject, asked: true},
		"rejected, another start":        {set: rejected, now: weekday, head: "b2b3", asked: true},
		"rejected, no commit":            {set: rejected, now: weekday, asked: true},
		"rejected, the tag is gone":      {set: rejected, now: weekday, err: ErrNoHead, fails: true, asked: true},
		"rejected, no answer":            {set: rejected, now: weekday, err: errGit, asked: true},
		"rejected, then paused":          {set: func(st *BindingStatus) { rejected(st); byHand(st) }, now: weekday, head: bad, want: paused + "; and " + reject, asked: true},
		"rejected, outside the window":   {set: rejected, window: "Mon-Fri 07:00-19:00 UTC", now: weekend, head: bad, want: window + "; and " + reject, asked: true},
		"replaced by a newer version":    {set: func(st *BindingStatus) { rejects(st, bad, reasonSuperseded) }, now: weekday},
		"rejected, then a later failure": {set: func(st *BindingStatus) { rejected(st); st.Failed("c3c3c3", errGit, 1, weekday) }, now: weekday, head: "c3c3c3", asked: true},
		// The version that the rollback brought back was rejected as well.
		"rolled back to a rejected one, the head": {set: func(st *BindingStatus) { rejected(st); st.RolledBack("a1a1a1", "c3c3c3") }, now: weekday, head: "c3c3c3",
			want: "it is paused: rolled back to a1a1a1 by gitops rollback: paused until a commit other than c3c3c3; a new commit or gitops resume ends the pause", asked: true},
		"rolled back to a rejected one, that one": {set: func(st *BindingStatus) { rejected(st); st.RolledBack("a1a1a1", "c3c3c3") }, now: weekday, head: bad, want: reject, asked: true},
		"rolled back to a replaced one, that one": {set: func(st *BindingStatus) { rejects(st, bad, reasonSuperseded); st.RolledBack("a1a1a1", "c3c3c3") }, now: weekday, head: bad, asked: true},
		"a rejected version of a published stack": {set: func(st *BindingStatus) { rejects(st, "1.2.10", reasonRejected) }, source: true, now: weekday, head: "1.2.10",
			want: "a deployment of the commit 1.2.10 was rejected; a new commit runs", asked: true},
		"another version of a published stack": {set: func(st *BindingStatus) { rejects(st, "1.2.10", reasonRejected) }, source: true, now: weekday, head: "1.2.1", asked: true},
		"outside the window":                   {window: "Mon-Fri 07:00-19:00 UTC", now: weekend, want: window},
		"outside a window without a zone": {window: yesterday.Format("Mon") + " 00:00-00:01", now: weekend,
			want: "it is outside its change window " + yesterday.Format("Mon") + " 00:00-00:01 (in the local time of this machine, " + weekend.Local().Format("MST -07:00") +
				"), which opens at " + yesterday.AddDate(0, 0, 7).UTC().Format(time.RFC3339)},
		"inside the window":              {window: "Mon-Fri 07:00-19:00 UTC", now: weekday},
		"the window opens":               {window: "Mon-Fri 07:00-19:00 UTC", now: time.Date(2026, 12, 7, 7, 0, 0, 0, time.UTC)},
		"outside the window, only plans": {window: "Mon-Fri 07:00-19:00 UTC", mode: config.GitOpsModePlanOnly, now: weekend},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			b := &config.GitOpsBinding{Name: "b", Forgejo: &config.RepoConfig{URL: "https://git.example/o/r.git"},
				Policy: &config.GitOpsPolicy{Mode: tc.mode, Window: tc.window}}
			if tc.source {
				b.Forgejo, b.Source = nil, "acme/shop"
			}
			st := &BindingStatus{}
			if tc.set != nil {
				tc.set(st)
			}
			asked, wantAsked := 0, 0
			if tc.asked {
				wantAsked = 1
			}
			got, err := st.Held(b, tc.now, false, func() (string, error) {
				asked++
				return tc.head, tc.err
			})
			wantErr := tc.err
			if tc.held || (errors.Is(tc.err, ErrNoHead) && !tc.fails) {
				wantErr = nil
			}
			if got != tc.want || !errors.Is(err, wantErr) || (err != nil) != (wantErr != nil) || asked != wantAsked {
				t.Fatalf("held %q, error %v, asked for the head %d times\nwant %q, error %v, %d", got, err, asked, tc.want, wantErr, wantAsked)
			}
		})
	}
}

// rejects gives a status a commit whose deployment did not pass the approval.
func rejects(st *BindingStatus, commit, reason string) {
	st.ApprovalCommit = commit
	st.Rejected(reason)
}

// A run by hand and the daemon hold the same commits after a pause, a rollback
// and a rejection.
func TestBindingStatus_HeldAsTheDaemon(t *testing.T) {
	t.Parallel()
	now := time.Now()
	b := &config.GitOpsBinding{Name: "b", Forgejo: &config.RepoConfig{URL: "https://git.example/o/r.git"}}
	for name, set := range map[string]func(*BindingStatus){
		"nothing":     func(*BindingStatus) {},
		"paused":      func(st *BindingStatus) { st.Pause("incident") },
		"rolled back": func(st *BindingStatus) { st.RolledBack("a1a1a1", "b2b2b2") },
		"rejected":    func(st *BindingStatus) { rejects(st, "b2b2b2", reasonRejected) },
		"both":        func(st *BindingStatus) { rejects(st, "a1a1a1", reasonRejected); st.RolledBack("a1a1a1", "b2b2b2") },
	} {
		st := &BindingStatus{}
		set(st)
		for _, commit := range []string{"a1a1a1", "b2b2b2", "c3c3c3"} {
			runs, why := st.ShouldRun(commit, 3, now)
			held, err := st.Held(b, now, false, func() (string, error) { return commit, nil })
			if err != nil || (held == "") != runs {
				t.Errorf("%s, %s: the daemon runs it %t (%s), held %q, %v", name, commit, runs, why, held, err)
			}
		}
	}
}

// What an apply says of a rejected version names only the commands that run it
// again. gitops sync goes back to the branch of the plan, which is another
// version when the binding follows a tag.
func TestBindingStatus_LeftOut(t *testing.T) {
	t.Parallel()
	const rejected = "a deployment of the commit b2b2b2 was rejected; a new commit runs, and "
	filters := &config.WebhookConfig{FilterTags: []string{"v*"}, FilterBranches: []string{"release-*"}}
	for name, tc := range map[string]struct {
		webhook *config.WebhookConfig
		set     func(*BindingStatus)
		head    string
		want    string
	}{
		"rejected":                       {head: "b2b2b2", want: rejected + "gitops sync or gitops run --force runs this one again"},
		"rejected, the branch of a push": {webhook: filters, set: func(st *BindingStatus) { st.FollowedRef = "refs/heads/release-1" }, head: "b2b2b2", want: rejected + "gitops run --force runs this one again"},
		"rejected, a tag":                {webhook: filters, set: func(st *BindingStatus) { st.FollowedRef = "refs/tags/v2" }, head: "b2b2b2", want: rejected + "gitops run --force runs this one again"},
		"rejected, the plan's branch":    {webhook: filters, set: func(st *BindingStatus) { st.FollowedRef = "refs/heads/main" }, head: "b2b2b2", want: rejected + "gitops sync or gitops run --force runs this one again"},
		// Neither command runs it when another reason is left.
		"rejected, and paused": {set: func(st *BindingStatus) { st.Pause("incident") }, head: "b2b2b2",
			want: "it is paused: incident; gitops resume ends the pause; and " + strings.TrimSuffix(rejected, ", and ")},
		"a new commit": {head: "c3c3c3"},
		"paused":       {set: func(st *BindingStatus) { st.Pause("incident") }, want: "it is paused: incident; gitops resume ends the pause"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			b := &config.GitOpsBinding{Name: "b", Webhook: tc.webhook, Forgejo: &config.RepoConfig{URL: "https://git.example/o/r.git", Branch: "main"}}
			st := &BindingStatus{}
			rejects(st, "b2b2b2", reasonRejected)
			if tc.set != nil {
				tc.set(st)
			}
			if got, err := st.LeftOut(b, time.Now(), func() (string, error) { return tc.head, nil }); err != nil || got != tc.want {
				t.Errorf("got %q, %v\nwant %q", got, err, tc.want)
			}
		})
	}
}

// The fetch of a run by hand takes the tag or branch that the binding follows.
func TestFollowOptions(t *testing.T) {
	t.Parallel()
	filters := &config.WebhookConfig{FilterTags: []string{"v*"}, FilterBranches: []string{"release-*"}}
	for name, tc := range map[string]struct {
		webhook     *config.WebhookConfig
		ref         string
		tag, branch string
		says        string
	}{
		"nothing chosen": {webhook: filters, branch: "main"},
		"a tag":          {webhook: filters, ref: "refs/tags/v2", tag: "v2", says: "tag v2"},
		"a branch":       {webhook: filters, ref: "refs/heads/release-1", branch: "release-1", says: "branch release-1"},
		"the plan's":     {webhook: filters, ref: "refs/heads/main", branch: "main"},
		"no filters now": {ref: "refs/tags/v2", branch: "main"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			b := &config.GitOpsBinding{Name: "b", Webhook: tc.webhook, Forgejo: &config.RepoConfig{URL: "https://git.example/o/r.git", Branch: "main"}}
			st := &BindingStatus{FollowedRef: tc.ref}
			opts := FollowOptions(b, st)
			if opts.Tag != tc.tag || opts.Branch != tc.branch || opts.URL != b.Forgejo.URL {
				t.Errorf("tag %q, branch %q of %s", opts.Tag, opts.Branch, opts.URL)
			}
			if says := Following(b, st); says != tc.says {
				t.Errorf("says %q, want %q", says, tc.says)
			}
			if may := MayFollow(b); may != (tc.webhook != nil) {
				t.Errorf("may follow another one: %t", may)
			}
		})
	}
}

// statusAnswers is a cluster of the region eu that answers a read of a status.
type statusAnswers struct {
	code  int
	body  string
	calls []string
}

func (s *statusAnswers) API(_ context.Context, method, path string, _ []byte) (int, string, error) {
	s.calls = append(s.calls, method+" "+path)
	if path == "/v1/regions" {
		return http.StatusOK, `["eu"]`, nil
	}
	return s.code, s.body, nil
}

func TestRunner_LoadStatus(t *testing.T) {
	t.Parallel()
	const read = "GET /v1/var/gitops/b/status?namespace=shop&region="
	for name, tc := range map[string]struct {
		region string
		code   int
		body   string
		status int
		says   string // of the error
		calls  []string
	}{
		"a status":               {region: "eu", code: http.StatusOK, body: `{"Items":{"status":"{\"binding\":\"b\",\"paused\":true}"}}`, calls: []string{read + "eu"}},
		"no status":              {region: "eu", code: http.StatusNotFound, calls: []string{read + "eu"}},
		"no right":               {region: "eu", code: http.StatusForbidden, status: http.StatusForbidden, says: "reading the status of the binding b: HTTP 403", calls: []string{read + "eu", "GET /v1/regions"}},
		"a broken server":        {region: "eu", code: http.StatusInternalServerError, status: http.StatusInternalServerError, says: "HTTP 500", calls: []string{read + "eu", "GET /v1/regions"}},
		"another region":         {region: "us", code: http.StatusInternalServerError, body: "No path to region", says: "region us is not the region of the servers (eu)", calls: []string{read + "us", "GET /v1/regions"}},
		"a status like no other": {region: "eu", code: http.StatusOK, body: `{"Items":{"status":"no JSON"}}`, says: "is not readable", calls: []string{read + "eu", "GET /v1/regions"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			servers := &statusAnswers{code: tc.code, body: tc.body}
			b := &config.GitOpsBinding{Name: "b", Namespace: "shop", Region: tc.region}
			st, err := (&Runner{Client: servers}).LoadStatus(t.Context(), b)
			if tc.says == "" {
				if err != nil || st.Paused != (tc.code == http.StatusOK) {
					t.Fatalf("status %+v, error %v", st, err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.says) || StatusOf(err) != tc.status {
				t.Fatalf("got %v (HTTP %d), want %q (HTTP %d)", err, StatusOf(err), tc.says, tc.status)
			}
			if strings.Join(servers.calls, "\n") != strings.Join(tc.calls, "\n") {
				t.Fatalf("calls %q, want %q", servers.calls, tc.calls)
			}
		})
	}
	if right := StatusRight(&config.GitOpsBinding{Name: "b"}); right != "to read the Variable gitops/b/status in the namespace default" {
		t.Errorf("the right is %q", right)
	}
}

// The head that a run by hand asks for is the one that the poll sees.
func TestRunner_Head(t *testing.T) {
	repo := newReleaseRepo(t)
	b := &config.GitOpsBinding{Name: "b", Webhook: &config.WebhookConfig{FilterTags: []string{"v*"}},
		Forgejo: &config.RepoConfig{URL: "file://" + filepath.ToSlash(repo.dir), Branch: repo.branch}}
	r := &Runner{}
	if head, err := r.Head(t.Context(), b, FollowOptions(b, &BindingStatus{FollowedRef: "refs/tags/v2"})); err != nil || head != repo.v2 {
		t.Errorf("the head of the tag: %s, %v", repo.name(head), err)
	}
	if head, err := r.Head(t.Context(), b, FollowOptions(b, &BindingStatus{})); err != nil || head != repo.head {
		t.Errorf("the head of the branch: %s, %v", repo.name(head), err)
	}

	// A published stack: the version of the binding, or the one that a flag names.
	registry := &registryNorca{fakeNorca: &fakeNorca{}, version: "1.2.7"}
	stack := sourceBinding()
	stack.SyncRegistries = []string{"global"}
	r = &Runner{Client: registry}
	opts := FetchOptionsFor(stack)
	if head, err := r.Head(t.Context(), stack, opts); err != nil || head != "1.2.7" || registry.synced != 1 {
		t.Errorf("the version: %s, %v, %d syncs", head, err, registry.synced)
	}
	opts.CommitSHA = "1.2.3"
	if head, err := r.Head(t.Context(), stack, opts); err != nil || head != "1.2.3" {
		t.Errorf("the version of a flag: %s, %v", head, err)
	}
}

// The servers know of a rejection before the status does. A run by hand goes by a copy
// of the status: one with the rejection, and the given one as long as nobody decided.
func TestRunner_AsDecided(t *testing.T) {
	t.Parallel()
	b := &config.GitOpsBinding{Name: "web", Namespace: "production"}
	for name, tc := range map[string]struct {
		release fakeAnswer
		reason  string // "" for the given status
		fails   bool
	}{
		"it waits":  {release: awaiting},
		"approved":  {release: deployed},
		"rejected":  {release: rejected, reason: reasonRejected},
		"replaced":  {release: releaseAnswer("False", reasonSuperseded, ""), reason: reasonSuperseded},
		"no answer": {release: fakeAnswer{status: http.StatusInternalServerError, body: "no leader"}, fails: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			api := &fakeNorca{}
			api.setRelease("cache", tc.release)
			st := &BindingStatus{Phase: PhaseAwaitingApproval, ApprovalCommit: sha, ApprovalSpec: "a1", AwaitingApproval: []GatedRelease{waitingCache}}
			before := *st
			got, err := (&Runner{Client: api}).AsDecided(t.Context(), b, st)
			if (err != nil) != tc.fails || !reflect.DeepEqual(*st, before) {
				t.Fatalf("error %v, the given status is %+v", err, st)
			}
			if tc.reason == "" {
				if got != st {
					t.Fatalf("status %+v, want the given one", got)
				}
				return
			}
			if got.RejectedCommit != sha || got.RejectedReason != tc.reason || got.RejectedSpec != "a1" || len(got.AwaitingApproval) != 0 {
				t.Fatalf("status %+v", got)
			}
		})
	}
}

// A rejection counts, also when another release of the version is not read. Without one the
// error names each release that was not read, and the right that the token lacks.
func TestRunner_AsDecided_NotEachReleaseIsRead(t *testing.T) {
	t.Parallel()
	b := &config.GitOpsBinding{Name: "web", Namespace: "production"}
	api := &fakeNorca{}
	api.setRelease("web", fakeAnswer{status: http.StatusForbidden, body: "Permission denied"})
	api.setRelease("db", fakeAnswer{status: http.StatusInternalServerError, body: "no leader"})
	var waits []GatedRelease
	for _, name := range []string{"web", "cache", "db"} {
		waits = append(waits, GatedRelease{Stack: "demo", Namespace: "production", Release: name})
	}
	st := &BindingStatus{Phase: PhaseAwaitingApproval, ApprovalCommit: sha, AwaitingApproval: waits}

	api.setRelease("cache", rejected)
	if got, err := (&Runner{Client: api}).AsDecided(t.Context(), b, st); err != nil || got.RejectedCommit != sha {
		t.Errorf("rejected: status %+v, error %v", got, err)
	}

	// One that a newer version replaced says nothing about the ones that were not read.
	for name, release := range map[string]fakeAnswer{"it waits": awaiting, "replaced": releaseAnswer("False", reasonSuperseded, "")} {
		api.setRelease("cache", release)
		got, err := (&Runner{Client: api}).AsDecided(t.Context(), b, st)
		if got != st || err == nil {
			t.Fatalf("%s: status %+v, error %v", name, got, err)
		}
		for _, want := range []string{"the release production/web: the token has no right to read it", "the release production/db: HTTP 500: no leader"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%s: the error %q does not say %q", name, err, want)
			}
		}
	}
}

// The daemon writes nothing down while a release is not read: neither a rejection nor the
// success of the others.
func TestReconciler_CheckApproval_NotEachReleaseIsRead(t *testing.T) {
	f := newFollower(t)
	f.norca.setRelease("web", fakeAnswer{status: http.StatusForbidden, body: "Permission denied"})
	for name, release := range map[string]fakeAnswer{"approved": deployed, "rejected": rejected} {
		f.norca.setRelease("cache", release)
		if _, err := f.store.Change(t.Context(), &f.b, func(st *BindingStatus) {
			st.Phase, st.ApprovalCommit = PhaseAwaitingApproval, f.repo.v2
			st.AwaitingApproval = []GatedRelease{waitingCache, {Stack: "demo", Namespace: "production", Release: "web"}}
		}); err != nil {
			t.Fatal(err)
		}
		f.CheckApproval(t.Context(), "b")
		if st := f.status(t); st.Phase != PhaseAwaitingApproval || len(st.AwaitingApproval) != 2 {
			t.Errorf("%s: status %+v", name, st)
		}
	}
}
