// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package operator

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/controller/fake"

	"github.com/bacanoo-io/norca-deployer/internal/gitops"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// fedToken is the token of the Binding federation in the tests.
const fedToken = "fed-token"

// fedSecrets are the secrets of norca-system in the tests: the token of the
// Binding federation.
func fedSecrets() map[string]map[string]string {
	return map[string]map[string]string{config.FederationTokenSecret: {"token": fedToken}}
}

// fedDigest is a digest of a package of the tests: sha256 and 64 times c.
func fedDigest(c string) string { return "sha256:" + strings.Repeat(c, 64) }

// fedTestLineage is the lineage of the config the test servers report.
const fedTestLineage = "6f1c0c1e-5a0b-4d0e-9d3a-0a1b2c3d4e5f"

// fedCurrent is the answer of GET /v1/federation/current of servers of
// eu-1 whose pointer names the package epoch.version of digest, published
// at that pair; rev is the revision of a binding that applies it.
func fedCurrent(t *testing.T, epoch, version uint64, digest string) (body, rev string) {
	t.Helper()

	pair := fmt.Sprintf("%d.%d", epoch, version)

	raw, err := json.Marshal(map[string]any{
		"Region":  "eu-1",
		"Lineage": fedTestLineage,
		"Pointer": map[string]any{
			"epoch": epoch, "version": version, "digest": digest, "object": pair + "-" + digest,
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	return string(raw), fmt.Sprintf("e%d.v%d-%s", epoch, version, strings.TrimPrefix(digest, "sha256:")[:12])
}

// federationDoc is the spec of the Binding federation with the policy.
func federationDoc(t *testing.T, policy map[string]any, paused bool) string {
	t.Helper()

	spec := map[string]any{
		"federation": map[string]any{"trusted_keys": []string{federationKeyPEM(t)}},
		"tokens":     map[string]any{"default": config.FederationTokenSecret},
		"policy":     policy,
	}
	if paused {
		spec["paused"], spec["pause_reason"] = true, "no run in this test"
	}

	doc, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}

	return string(doc)
}

// federationStreams is the backend of the tests that tells when the
// operator subscribes to the topic Federation.
type federationStreams struct {
	*fake.Backend

	// subscribed gets a value when a subscription to the topic is accepted.
	subscribed chan struct{}
	// asked counts the subscriptions to the topic asked for, the refused
	// ones too.
	asked atomic.Int32
}

func newFederationStreams(backend *fake.Backend) *federationStreams {
	return &federationStreams{Backend: backend, subscribed: make(chan struct{}, 1)}
}

func (b *federationStreams) Stream(ctx context.Context, namespace string, topics map[api.Topic][]string, index uint64, exact bool) (<-chan *api.Events, error) {
	ch, err := b.Backend.Stream(ctx, namespace, topics, index, exact)
	if _, ok := topics[api.TopicFederation]; ok {
		b.asked.Add(1)

		if err == nil {
			select {
			case b.subscribed <- struct{}{}:
			default:
			}
		}
	}

	return ch, err
}

// publishFederation publishes an event of the topic Federation of the type.
func publishFederation(backend *fake.Backend, typ string) {
	backend.Publish(api.Event{Topic: api.TopicFederation, Type: typ, Key: "eu-1"})
}

// waitWithin waits at most d until cond holds.
func waitWithin(t *testing.T, d time.Duration, what string, cond func() bool) {
	t.Helper()

	deadline := time.Now().Add(d)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("%s did not happen within %s", what, d)
		}

		time.Sleep(10 * time.Millisecond)
	}
}

// An event of the pointer of the federation, or of the move of its origin,
// polls the Binding federation at once: the poll reads the pointer with the
// binding's token and records the revision it names. Without a Binding
// federation the poll is skipped. The binding is paused, so that the poll
// starts no run, and has no poll interval, so that only the events poll it.
func TestFederationWatch_TriggersPoll(t *testing.T) {
	t.Parallel()

	backend := fake.New()
	streams := newFederationStreams(backend)
	h := newHarness(t, backend, config.SystemNamespace, fedSecrets(), func(cfg *controllerConfig) { cfg.Backend = streams })
	h.start()

	select {
	case <-streams.subscribed:
	case <-time.After(30 * time.Second):
		t.Fatal("the operator did not subscribe to the topic Federation")
	}

	// No Binding federation yet: the poll an event asks for reads nothing.
	h.running()
	h.c.pollFederation(t.Context())

	if got := h.cluster.asked("/v1/federation/"); len(got) != 0 {
		t.Fatalf("without a Binding federation the servers were asked %+v", got)
	}

	putBinding(t, backend, config.SystemNamespace, config.FederationBinding,
		federationDoc(t, map[string]any{"poll_interval": config.GitOpsPollOff, "drift_interval": "off"}, true))
	waitStatus(t, backend, config.SystemNamespace, config.FederationBinding, "the Binding federation registered and paused", func(s Status) bool {
		return s.Paused
	})

	steps := []struct {
		event   string
		version uint64
		digest  string
	}{
		{event: "FederationPointerChanged", version: 1, digest: fedDigest("a")},
		{event: "FederationOriginPromoted", version: 2, digest: fedDigest("b")},
	}

	for _, step := range steps {
		body, rev := fedCurrent(t, 1, step.version, step.digest)
		h.cluster.set(func(c *testCluster) { c.federation = body })

		since := time.Now()
		publishFederation(backend, step.event)

		waitWithin(t, 2*time.Second, "the poll of the Binding federation after "+step.event, func() bool {
			s, ok := statusOf(t, backend, config.SystemNamespace, config.FederationBinding)
			return ok && s.LastSeenCommit == rev && !s.LastPoll.Before(since)
		})
	}

	asked := h.cluster.asked("/v1/federation/current")
	if len(asked) != len(steps) {
		t.Fatalf("the pointer was read %d times, want once per event of the Binding federation: %+v", len(asked), asked)
	}

	for _, r := range asked {
		if r.Token != fedToken {
			t.Errorf("the pointer was read with the token %q, want the binding's", r.Token)
		}
	}

	if got := h.cluster.asked("/v1/federation/package/"); len(got) != 0 {
		t.Fatalf("a paused binding fetched a package: %+v", got)
	}
}

// Without the event stream, the poll interval of the binding still finds a
// new pointer. Its run fails to read the package (the servers do not have it
// yet): a failure that is retried, and the good revision stays.
func TestFederationWatch_FallsBackToPoll(t *testing.T) {
	t.Parallel()

	backend := fake.New()
	backend.SetStreamForbidden(true)

	streams := newFederationStreams(backend)
	h := newHarness(t, backend, config.SystemNamespace, fedSecrets(), func(cfg *controllerConfig) { cfg.Backend = streams })

	_, rev1 := fedCurrent(t, 1, 1, fedDigest("a"))
	body2, rev2 := fedCurrent(t, 1, 2, fedDigest("b"))
	h.cluster.set(func(c *testCluster) { c.federation = body2 })

	// The binding applied the package 1.1 and its spec is the one it was
	// registered with: only a poll runs it.
	doc := federationDoc(t, map[string]any{"poll_interval": config.MinGitOpsPollInterval.String(), "drift_interval": "off"}, false)
	putBinding(t, backend, config.SystemNamespace, config.FederationBinding, doc)
	seedStatus(t, backend, config.SystemNamespace, config.FederationBinding, doc, gitops.BindingStatus{
		Binding: BindingName(config.SystemNamespace, config.FederationBinding), Phase: gitops.PhaseInSync,
		LastSeenCommit: rev1, LastAppliedCommit: rev1, LastGoodCommit: rev1, LastAppliedDigest: fedDigest("a"),
	})

	h.start()

	st := waitStatus(t, backend, config.SystemNamespace, config.FederationBinding, "the run of the pointer the poll found", func(s Status) bool {
		return s.LastFailedCommit == rev2 && !s.LastPoll.IsZero()
	})

	if st.Phase != gitops.PhaseFailed || !st.Retryable || st.NextRetry.IsZero() {
		t.Errorf("phase %s, retryable %v, next retry %v: want a failure that is retried", st.Phase, st.Retryable, st.NextRetry)
	}

	if st.LastGoodCommit != rev1 || st.LastAppliedCommit != rev1 {
		t.Errorf("good %q, applied %q: want both %q", st.LastGoodCommit, st.LastAppliedCommit, rev1)
	}

	if !strings.Contains(st.LastError, "fetching the package 1.2") {
		t.Errorf("last error %q, want the failed read of the package", st.LastError)
	}

	if streams.asked.Load() == 0 {
		t.Error("the operator never asked for the topic Federation")
	}

	fetched := h.cluster.asked("/v1/federation/package/")
	if len(fetched) == 0 || fetched[0].Token != fedToken {
		t.Fatalf("package reads %+v, want them with the binding's token", fetched)
	}
}

// seedStatus writes the status of the Binding namespace/name of the spec doc
// as a run before this operator left it: the binding's status, and the hash
// of the spec it was registered with.
func seedStatus(t *testing.T, backend *fake.Backend, namespace, name, doc string, bs gitops.BindingStatus) {
	t.Helper()

	var spec BindingSpec
	if err := json.Unmarshal([]byte(doc), &spec); err != nil {
		t.Fatal(err)
	}

	raw, err := json.Marshal(Status{BindingStatus: bs, SpecHash: specHash(&spec)})
	if err != nil {
		t.Fatal(err)
	}

	var status map[string]any
	if err := json.Unmarshal(raw, &status); err != nil {
		t.Fatal(err)
	}

	obj := backend.GetObject(Kind, namespace, name)
	if _, err := backend.UpdateObjectStatus(t.Context(), Kind, namespace, name, status, obj.ModifyIndex); err != nil {
		t.Fatal(err)
	}
}
