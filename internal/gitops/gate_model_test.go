// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// gatedNorca are servers on which each apply leaves a new deployment that waits for its
// approval.
type gatedNorca struct{ *fakeNorca }

func (g gatedNorca) API(ctx context.Context, method, path string, body []byte) (int, string, error) {
	if strings.HasPrefix(path, "/v1/rigger/stack/apply") {
		g.setRelease("cache", awaiting)
	}
	return g.fakeNorca.API(ctx, method, path, body)
}

// submitted is what a binding asked the servers to deploy.
type submitted struct {
	version string
	value   int
}

// gateModel is what a person expects of a binding whose deployments wait for an approval.
// It knows what the person did and what the servers have, and nothing of the status.
type gateModel struct {
	chosen string // the tag of the last push, "" for the branch of the plan
	value  int
	paused bool
	last   submitted   // what the servers have
	says   *fakeAnswer // the release of it: it waits, or it was approved or rejected
	may    bool        // a person asked for a sync, and nothing was applied since
	must   bool        // and no push came after it
}

func (m *gateModel) want() submitted {
	if m.chosen == "" {
		return submitted{branchHead, m.value}
	}
	return submitted{m.chosen, m.value}
}

// ran tells why the binding may not apply a version now, "" when it may.
func (m *gateModel) ran(version string) string {
	now := submitted{version, m.value}
	switch {
	case m.paused:
		return "it is paused"
	case m.may:
	case now != m.want():
		return "it follows " + m.want().version
	case now == m.last && m.says == &rejected:
		return "it was rejected"
	}
	m.last, m.says, m.may, m.must = now, &awaiting, false, false
	return ""
}

// Only the servers know of a rejection and of an approval, and two daemons with clocks that
// differ look at them. Random sequences of those with pushes, syncs, pauses, changed values
// and poll intervals, outages and killed daemons never apply a rejected version again,
// except for a person who asks for it, nor does an apply by hand. At the end the servers
// have the version and the values that count, and each sync ran.
func TestGate_RandomSequences(t *testing.T) {
	repo := newReleaseRepo(t)
	for seed := range uint64(24) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			gateSequence(t, repo, rand.New(rand.NewPCG(seed, 11)))
		})
	}
}

func gateSequence(t *testing.T, repo *releaseRepo, rnd *rand.Rand) {
	t.Helper()
	first := newFollowerOf(t, repo)
	second := &follower{repo: repo, b: first.b, norca: first.norca, store: first.store, clock: first.now()}
	second.start(t)
	both := []*follower{first, second}
	skew := time.Duration(rnd.IntN(3)-1) * 40 * time.Second
	later := func(d time.Duration) {
		now := first.now().Add(d)
		first.at(now)
		second.at(now.Add(skew))
	}

	var away atomic.Bool // the Git host and the secrets
	errAway := errors.New("nothing answers")
	reach := func(f *follower) {
		head := f.head
		f.head = func(ctx context.Context, opts *FetchOptions) (string, error) {
			if away.Load() {
				return "", errAway
			}
			return head(ctx, opts)
		}
		f.SetPreparer(func(_ context.Context, b config.GitOpsBinding) (*RunSetup, error) {
			if away.Load() {
				return nil, errAway
			}
			return &RunSetup{Binding: b, Client: gatedNorca{f.norca}}, nil
		})
	}
	for _, f := range both {
		reach(f)
	}

	var (
		m    gateModel
		log  []string
		seen int
	)
	fail := func(what string) {
		t.Helper()
		t.Fatalf("%s\n%q\nthe model %+v\nthe status %+v", what, log, m, first.status(t))
	}
	commits := map[string]string{"v1": repo.v1, "v2": repo.v2, branchHead: repo.head}
	check := func(op string, args ...any) {
		t.Helper()
		log = append(log, fmt.Sprintf(op, args...))
		applied := first.applied()
		for _, version := range applied[seen:] {
			if why := m.ran(version); why != "" {
				fail("applied " + version + ", but " + why)
			}
		}
		seen = len(applied)
		if m.says != &rejected || m.last != m.want() || m.paused {
			return
		}
		by := &Runner{Client: gatedNorca{first.norca}}
		st, err := by.AsDecided(t.Context(), &first.b, first.status(t))
		if err != nil {
			t.Fatal(err)
		}
		// A sync that did not run yet has the binding at the branch already.
		held, err := st.LeftOut(&first.b, first.now(), func() (string, error) { return commits[m.last.version], nil })
		if held == "" || err != nil {
			fail(fmt.Sprintf("an apply runs the rejected version: %v", err))
		}
	}
	decide := func(says *fakeAnswer, op string) {
		if m.says == &awaiting {
			m.says = says
			first.norca.setRelease("cache", *says)
			check("%s", op)
		}
	}
	pause := func(f *follower, paused bool) {
		if m.paused = paused; paused {
			m.may, m.must = false, false
		}
		if _, err := f.SetPaused(t.Context(), "b", paused, "x"); err != nil {
			t.Fatal(err)
		}
	}

	// Everything answers for some hours, so the version that counts is there.
	calm := func(f *follower) {
		t.Helper()
		away.Store(false)
		for range 3 {
			later(time.Hour)
			f.poll(t)
			check("an hour later")
		}
		if m.must {
			fail("a sync is lost")
		}
		if m.last != m.want() {
			fail(fmt.Sprintf("the servers have %+v, want %+v", m.last, m.want()))
		}
	}

	for range 30 {
		i := rnd.IntN(2)
		f := both[i]
		later(time.Duration(1+rnd.IntN(90)) * time.Second)
		switch rnd.IntN(18) {
		case 0, 1:
			m.chosen, m.must = fmt.Sprintf("v%d", 1+rnd.IntN(2)), false
			f.push(t, m.chosen)
			check("daemon %d: push %s", i, m.chosen)
		case 2, 3:
			f.poll(t)
			check("daemon %d: poll", i)
		case 4:
			f.CheckApproval(t.Context(), "b")
			check("daemon %d: a look at the approval", i)
		case 5, 6:
			decide(&rejected, "rejected")
		case 7:
			decide(&deployed, "approved")
		case 8:
			if !m.paused {
				m.may, m.must, m.chosen = true, true, ""
			}
			f.sync(t)
			check("daemon %d: sync", i)
		case 9:
			pause(f, !m.paused)
			check("daemon %d: paused %t", i, m.paused)
		case 10, 11:
			b := first.b
			if rnd.IntN(2) == 0 {
				m.value++
				b.Values = map[string]any{"count": m.value}
			} else {
				policy := *b.Policy
				policy.PollInterval = fmt.Sprintf("%dm", 2+len(log))
				b.Policy = &policy
			}
			for _, d := range both {
				d.b = b
				d.RegisterBinding(b)
			}
			f.changed(t)
			f.settle(t)
			check("daemon %d: changed, value %d", i, m.value)
		case 12:
			away.Store(!away.Load())
			check("away %t", away.Load())
		case 13:
			f.kill()
			f.start(t)
			reach(f)
			check("daemon %d: killed", i)
		case 14, 15:
			// Only a poll sees this push.
			pause(f, true)
			m.chosen, m.must = fmt.Sprintf("v%d", 1+rnd.IntN(2)), false
			f.push(t, m.chosen)
			pause(f, false)
			check("daemon %d: push %s in a pause", i, m.chosen)
			calm(f)
			if rnd.IntN(2) == 0 {
				decide(&deployed, "approved")
			}
		case 16, 17:
			if m.paused {
				break
			}
			away.Store(true)
			m.may, m.must, m.chosen = true, true, ""
			f.sync(t)
			check("daemon %d: sync while nothing answers", i)
			calm(f)
			if rnd.IntN(2) == 0 {
				decide(&rejected, "rejected")
			}
		}
	}

	if m.paused {
		pause(first, false)
	}
	calm(first)
	for _, f := range both {
		f.Close()
	}
}
