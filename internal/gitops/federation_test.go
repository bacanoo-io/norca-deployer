// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	rigger "github.com/bacanoo-io/norca/rigger"
	"github.com/bacanoo-io/norca/rigger/fedpackage"
	"github.com/bacanoo-io/norca/rigger/sign"

	"github.com/bacanoo-io/norca-deployer/internal/fedverify"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// fedRegionValues is the values file of the region eu in the packages of
// the tests.
const fedRegionValues = "team = \"eu-team\"\n"

// fedStackFiles is a configuration package of the tests: the stack
// federation of norca-system with a local module that makes a namespace, a
// variable, and the values file of the region eu. note tells packages apart.
func fedStackFiles(note string) fstest.MapFS {
	return fstest.MapFS{
		"stack.hcl": {Data: []byte("# " + note + "\nrigger {\n  name      = \"federation\"\n  namespace = \"norca-system\"\n}\n\n" +
			"module \"ns\" {\n  source = \"./modules/ns\"\n}\n")},
		"variables.hcl":                 {Data: []byte("variable \"team\" {\n  default = \"none\"\n}\n")},
		"regions/eu.vars.hcl":           {Data: []byte(fedRegionValues)},
		"modules/ns/metadata.hcl":       {Data: []byte("module {\n  name    = \"ns\"\n  version = \"1.0.0\"\n}\n")},
		"modules/ns/team.namespace.hcl": {Data: []byte("namespace \"team\" {\n  description = \"the team\"\n}\n")},
	}
}

// testEngine is a Rigger engine of the tests, which loads the stacks.
func testEngine(t *testing.T) *rigger.Engine {
	t.Helper()

	eng, err := rigger.New(rigger.WithLogger(slog.New(slog.DiscardHandler)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = eng.Close() })

	return eng
}

// packedStack is the digest and the archive of a stack at the root of the
// files.
func packedStack(t *testing.T, files fstest.MapFS) (digest string, archive []byte) {
	t.Helper()

	st, diags := testEngine(t).LoadStack(t.Context(), files, ".")
	if diags.HasErrors() {
		t.Fatal(diags.Error())
	}

	digest, err := st.Digest()
	if err != nil {
		t.Fatal(err)
	}

	archive, err = st.Archive()
	if err != nil {
		t.Fatal(err)
	}

	return digest, archive
}

// The lineages of the tests: the one the fake cluster reports of its
// config unless a test sets another, and the one of a config made again.
const (
	fedLineage      = "6f1c0c1e-5a0b-4d0e-9d3a-0a1b2c3d4e5f"
	fedOtherLineage = "0b7e4c52-91aa-4f6d-8c11-7d2e5f3a9b60"
)

// fedKey is a signing key of the tests and the PEM of its public key.
type fedKey struct {
	key       *ecdsa.PrivateKey
	publicPEM string
}

func newFedKey(t *testing.T) fedKey {
	t.Helper()

	key, err := sign.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}

	pub, err := sign.MarshalPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}

	return fedKey{key: key, publicPEM: string(pub)}
}

// fedPackage is a package as the servers of a region hold it: the pointer
// that names it and its envelope.
type fedPackage struct {
	pointer  federationPointer
	envelope []byte
}

// signedPackage is the package epoch.version of the files, signed by key
// for the version signedFor ("" for its own pair).
func signedPackage(t *testing.T, key fedKey, epoch, version uint64, files fstest.MapFS, signedFor string) fedPackage {
	t.Helper()

	digest, archive := packedStack(t, files)

	return envelopeOf(t, key, epoch, version, digest, archive, signedFor)
}

// signedPackageIn is the package epoch.version of the files, signed by key
// for its pair in the config of lineage ("" signs a statement without one).
func signedPackageIn(t *testing.T, key fedKey, lineage string, epoch, version uint64, files fstest.MapFS) fedPackage {
	t.Helper()

	digest, archive := packedStack(t, files)

	return envelopeIn(t, key, lineage, epoch, version, digest, archive, "")
}

// envelopeOf packs the archive and a signature by key of digest for the
// version signedFor ("" for the pair) and the lineage of the fake cluster
// as the package epoch.version of digest.
func envelopeOf(t *testing.T, key fedKey, epoch, version uint64, digest string, archive []byte, signedFor string) fedPackage {
	t.Helper()

	return envelopeIn(t, key, fedLineage, epoch, version, digest, archive, signedFor)
}

// envelopeIn is envelopeOf with the signature made for lineage; "" signs a
// statement that names none.
func envelopeIn(t *testing.T, key fedKey, lineage string, epoch, version uint64, digest string, archive []byte, signedFor string) fedPackage {
	t.Helper()

	pair := fmt.Sprintf("%d.%d", epoch, version)
	if signedFor == "" {
		signedFor = pair
	}

	var (
		sig sign.Signature
		err error
	)

	if lineage == "" {
		sig, err = sign.Sign(key.key, digest, "federation", signedFor)
	} else {
		sig, err = sign.ForLineage(key.key, digest, "federation", signedFor, lineage)
	}

	if err != nil {
		t.Fatal(err)
	}

	envelope, err := fedpackage.Write(archive, []sign.Signature{sig})
	if err != nil {
		t.Fatal(err)
	}

	return fedPackage{
		pointer:  federationPointer{Epoch: epoch, Version: version, Digest: digest, Object: pair + "-" + digest},
		envelope: envelope,
	}
}

// revisionOf is the revision of a binding for a package: e<epoch>.v<version>
// and the first 12 hex digits of its digest.
func revisionOf(p fedPackage) string {
	return fmt.Sprintf("e%d.v%d-%s", p.pointer.Epoch, p.pointer.Version, strings.TrimPrefix(p.pointer.Digest, "sha256:")[:12])
}

// fedNorca is the fake cluster of the region eu whose federation runs the
// last of the packages; it holds them all.
func fedNorca(pkgs ...fedPackage) *fakeNorca {
	f := &fakeNorca{region: "eu", packages: map[string][]byte{}}
	for _, p := range pkgs {
		f.packages[p.pointer.Object] = p.envelope
	}

	if len(pkgs) > 0 {
		p := pkgs[len(pkgs)-1].pointer
		f.pointer = &p
	}

	return f
}

// federationBinding is the federation binding of norca-gitops that trusts
// the keys.
func federationBinding(adopt bool, keys ...string) *config.GitOpsBinding {
	return &config.GitOpsBinding{
		Name: "norca-system.federation", Namespace: config.SystemNamespace,
		Federation: &config.GitOpsFederation{TrustedKeys: keys, Adopt: adopt},
		Policy:     &config.GitOpsPolicy{Mode: config.GitOpsModeApply},
	}
}

// federationRunner is a runner of norca-gitops on the cluster.
func federationRunner(api APIClient) *Runner {
	return &Runner{Client: api, Federation: fedverify.Verify}
}

// sentNothing fails the test when the cluster was sent a stack, or asked
// for a package when fetched is false.
func sentNothing(t *testing.T, api *fakeNorca, fetched bool) {
	t.Helper()

	if n := api.count(planCall) + api.count(applyCall); n != 0 {
		t.Fatalf("%d plans and applies were sent: %v", n, api.called())
	}

	if n := api.count("GET /v1/federation/package/"); !fetched && n != 0 {
		t.Fatalf("the package was fetched %d times: %v", n, api.called())
	}
}

func TestParseFederationRevision(t *testing.T) {
	for _, tc := range []struct {
		rev            string
		epoch, version uint64
		ok             bool
	}{
		{rev: "e1.v2-0123456789ab", epoch: 1, version: 2, ok: true},
		{rev: "e18446744073709551615.v7-abcdefabcdef", epoch: 18446744073709551615, version: 7, ok: true},
		{rev: "e18446744073709551616.v7-abcdefabcdef"},
		{rev: "e01.v2-0123456789ab"},
		{rev: "e1.v2-0123456789AB"},
		{rev: "e1.v2-0123456789a"},
		{rev: "e1.v2-0123456789abc"},
		{rev: "1.2-sha256:0123456789ab"},
		{rev: "7f8b91a24d8c910283e5891d1209384bcdaef190"},
		{rev: ""},
	} {
		t.Run(tc.rev, func(t *testing.T) {
			epoch, version, ok := ParseFederationRevision(tc.rev)
			if ok != tc.ok || epoch != tc.epoch || version != tc.version {
				t.Fatalf("ParseFederationRevision(%q) = %d, %d, %v; want %d, %d, %v", tc.rev, epoch, version, ok, tc.epoch, tc.version, tc.ok)
			}
		})
	}
}

// The head of a federation binding is the revision of the pointer of its
// region; a region without a valid pointer has none to run.
func TestFederationHead(t *testing.T) {
	key := newFedKey(t)
	pkg := signedPackage(t, key, 1, 2, fedStackFiles("a"), "")
	b := federationBinding(false, key.publicPEM)
	r := NewReconciler(nil, nil, time.Millisecond)
	t.Cleanup(r.Close)

	head, err := r.federationHead(t.Context(), fedNorca(pkg), b)
	if err != nil || head != revisionOf(pkg) {
		t.Fatalf("head %q, %v; want %q", head, err, revisionOf(pkg))
	}

	// A promotion raises the epoch of the pointer over the same object.
	raised := pkg
	raised.pointer.Epoch = 3
	if head, err := r.federationHead(t.Context(), fedNorca(raised), b); err != nil || head != revisionOf(raised) || !strings.HasPrefix(head, "e3.v2-") {
		t.Fatalf("head %q, %v; want %q", head, err, revisionOf(raised))
	}

	for name, change := range map[string]func(*federationPointer){
		"object of another version":  func(p *federationPointer) { p.Version = 3 },
		"object with a leading zero": func(p *federationPointer) { p.Object = "0" + p.Object },
		"object above the epoch":     func(p *federationPointer) { p.Object = "2" + strings.TrimPrefix(p.Object, "1") },
		"object of another digest":   func(p *federationPointer) { p.Object = "1.2-sha256:" + strings.Repeat("0", 64) },
		"object of epoch 0":          func(p *federationPointer) { p.Object = "0" + strings.TrimPrefix(p.Object, "1") },
		"digest without sha256":      func(p *federationPointer) { p.Digest = strings.TrimPrefix(p.Digest, "sha256:") },
		"version 0":                  func(p *federationPointer) { p.Version, p.Object = 0, "1.0-"+p.Digest },
	} {
		t.Run(name, func(t *testing.T) {
			api := fedNorca(pkg)
			change(api.pointer)
			if head, err := r.federationHead(t.Context(), api, b); err == nil {
				t.Fatalf("head %q of the pointer %+v", head, *api.pointer)
			}
		})
	}

	t.Run("no pointer", func(t *testing.T) {
		if head, err := r.federationHead(t.Context(), fedNorca(), b); err == nil || !strings.Contains(err.Error(), "no package") {
			t.Fatalf("head %q, %v", head, err)
		}
	})
}

// A run of a federation binding fetches the package the pointer names,
// verifies it, and has the servers apply its stack as a federation run of
// their region, with the values file of that region and the adopt of the
// spec.
func TestFederationRun_Applies(t *testing.T) {
	key := newFedKey(t)
	pkg := signedPackage(t, key, 1, 2, fedStackFiles("a"), "")

	for _, region := range []string{"eu", "us"} {
		t.Run(region, func(t *testing.T) {
			api := fedNorca(pkg)
			api.region = region
			b := federationBinding(true, key.publicPEM)

			res, err := federationRunner(api).Run(t.Context(), b, FetchOptionsFor(b), nil)
			if err != nil {
				t.Fatal(err)
			}
			if res.Outcome != OutcomeApplied || res.Commit != revisionOf(pkg) {
				t.Fatalf("result %+v; want applied at %s", res, revisionOf(pkg))
			}

			// Only the region eu has a values file.
			values := ""
			if region == "eu" {
				values = fedRegionValues
			}

			asked := api.asked()
			if len(asked) != 2 {
				t.Fatalf("%d requests: %v", len(asked), api.called())
			}

			for _, req := range asked {
				q := mustQuery(t, req.Path)
				if q.Get("region") != region || q.Get("namespace") != config.SystemNamespace {
					t.Fatalf("%s: the query names region %q, namespace %q", req.Path, q.Get("region"), q.Get("namespace"))
				}
				if !req.Federation || req.FederationObject != pkg.pointer.Object || !req.Adopt() || req.PruneGuarded || req.Values != values ||
					req.ValuesJSON != nil || req.Origin != nil {
					t.Fatalf("%s: request %+v", req.Path, req)
				}
				// The servers get the stack that was verified.
				st, diags := testEngine(t).LoadStackFiles(t.Context(), req.Files)
				if diags.HasErrors() {
					t.Fatal(diags.Error())
				}
				if digest, err := st.Digest(); err != nil || digest != pkg.pointer.Digest {
					t.Fatalf("%s: the stack sent has the digest %s (%v), not %s", req.Path, digest, err, pkg.pointer.Digest)
				}
			}
		})
	}

	t.Run("without norca-gitops", func(t *testing.T) {
		api := fedNorca(pkg)
		b := federationBinding(false, key.publicPEM)
		if _, err := (&Runner{Client: api}).Run(t.Context(), b, FetchOptionsFor(b), nil); err == nil || !strings.Contains(err.Error(), "norca-gitops") {
			t.Fatalf("a runner without a verifier: %v", err)
		}
		sentNothing(t, api, false)
	})
}

func mustQuery(t *testing.T, path string) url.Values {
	t.Helper()

	u, err := url.Parse(path)
	if err != nil {
		t.Fatal(err)
	}

	return u.Query()
}

// A package whose pair is not above the applied one is refused before it is
// fetched; the applied package runs again, and a higher pair runs.
func TestFederationRun_RefusesLowerPair(t *testing.T) {
	key := newFedKey(t)
	applied := signedPackage(t, key, 2, 1, fedStackFiles("applied"), "")

	for name, tc := range map[string]struct {
		pkg     fedPackage
		refused bool
	}{
		"a lower pair":            {pkg: signedPackage(t, key, 1, 9, fedStackFiles("lower"), ""), refused: true},
		"another package of it":   {pkg: signedPackage(t, key, 2, 1, fedStackFiles("other"), ""), refused: true},
		"the applied package":     {pkg: applied},
		"a higher version":        {pkg: signedPackage(t, key, 2, 2, fedStackFiles("higher"), "")},
		"a higher epoch, lower v": {pkg: signedPackage(t, key, 3, 1, fedStackFiles("epoch"), "")},
	} {
		t.Run(name, func(t *testing.T) {
			api := fedNorca(tc.pkg)
			b := federationBinding(false, key.publicPEM)
			store := &MemoryStore{}
			if err := store.Save(t.Context(), b, &BindingStatus{Binding: b.Name, Phase: PhaseInSync,
				LastSeenCommit: revisionOf(applied), LastAppliedCommit: revisionOf(applied), LastGoodCommit: revisionOf(applied),
				LastAppliedLineage: fedLineage}); err != nil {
				t.Fatal(err)
			}
			r := NewReconciler(nil, api, time.Millisecond)
			r.SetStore(store)
			r.SetFederationVerifier(fedverify.Verify)
			t.Cleanup(r.Close)
			r.RegisterBinding(*b)

			err := r.ReconcileBinding(t.Context(), b.Name, TriggerManual, nil)
			st, serr := store.Load(t.Context(), b)
			if serr != nil {
				t.Fatal(serr)
			}

			if !tc.refused {
				if err != nil || st.LastAppliedCommit != revisionOf(tc.pkg) || api.count(applyCall) != 1 {
					t.Fatalf("err %v, %d applies, status %+v", err, api.count(applyCall), st)
				}
				return
			}

			if err == nil || !strings.Contains(err.Error(), "not greater than the applied pair") {
				t.Fatalf("err %v", err)
			}
			sentNothing(t, api, false)
			if st.LastGoodCommit != revisionOf(applied) || st.LastAppliedCommit != revisionOf(applied) || st.LastFailedCommit != revisionOf(tc.pkg) {
				t.Fatalf("status %+v", st)
			}
		})
	}
}

// A package that no trusted key signed for its pair is refused, and nothing
// of it is sent; any one of the trusted keys is enough.
func TestFederationRun_BadSignature(t *testing.T) {
	signer, other := newFedKey(t), newFedKey(t)

	for name, tc := range map[string]struct {
		pkg     fedPackage
		trusted []string
		ok      bool
	}{
		"a key not trusted":        {pkg: signedPackage(t, signer, 1, 2, fedStackFiles("a"), ""), trusted: []string{other.publicPEM}},
		"signed for another pair":  {pkg: signedPackage(t, signer, 1, 2, fedStackFiles("a"), "1.3"), trusted: []string{signer.publicPEM}},
		"signed for another epoch": {pkg: signedPackage(t, signer, 2, 2, fedStackFiles("a"), "1.2"), trusted: []string{signer.publicPEM}},
		"one of the trusted keys":  {pkg: signedPackage(t, signer, 1, 2, fedStackFiles("a"), ""), trusted: []string{other.publicPEM, signer.publicPEM}, ok: true},
	} {
		t.Run(name, func(t *testing.T) {
			api := fedNorca(tc.pkg)
			b := federationBinding(false, tc.trusted...)

			_, err := federationRunner(api).Run(t.Context(), b, FetchOptionsFor(b), nil)
			if tc.ok {
				if err != nil || api.count(applyCall) != 1 {
					t.Fatalf("err %v, %d applies", err, api.count(applyCall))
				}
				return
			}

			if err == nil || !strings.Contains(err.Error(), "no signature") {
				t.Fatalf("err %v", err)
			}
			sentNothing(t, api, true)
		})
	}
}

// A package whose stack was changed after it was signed is refused: its
// digest is no longer the one the pointer names and the key signed.
func TestFederationRun_DigestMismatch(t *testing.T) {
	key := newFedKey(t)
	signed, _ := packedStack(t, fedStackFiles("a"))
	edited := fedStackFiles("a")
	edited["modules/ns/team.namespace.hcl"] = &fstest.MapFile{Data: []byte("namespace \"team\" {\n  description = \"edited after the signature\"\n}\n")}
	_, archive := packedStack(t, edited)

	api := fedNorca(envelopeOf(t, key, 1, 2, signed, archive, ""))
	b := federationBinding(false, key.publicPEM)

	_, err := federationRunner(api).Run(t.Context(), b, FetchOptionsFor(b), nil)
	// The signature is good for the digest of the pointer; the stack is not.
	if err == nil || !strings.Contains(err.Error(), "the stack of the package has the digest") {
		t.Fatalf("err %v", err)
	}
	sentNothing(t, api, true)
}

// A federation run is signed: it asks the servers nothing of how they
// evaluate stacks (C7), also unattended, where a stack without a signature
// is sent only to servers that evaluate it in a process of their own.
func TestFederationRun_NoIsolationCheck(t *testing.T) {
	key := newFedKey(t)
	api := fedNorca(signedPackage(t, key, 1, 2, fedStackFiles("a"), ""))
	api.info = &infoInline
	b := federationBinding(false, key.publicPEM)

	runner := federationRunner(api)
	runner.Unattended = true
	if _, err := runner.Run(t.Context(), b, FetchOptionsFor(b), nil); err != nil {
		t.Fatal(err)
	}

	if n := api.count("GET " + infoPath); n != 0 {
		t.Fatalf("the servers were asked %d times how they evaluate stacks", n)
	}
}

// A run left Applying by a leader that lost its lease is run again by the
// poll of the next leader, once, for the same revision.
func TestFederationRun_FailoverRerun(t *testing.T) {
	key := newFedKey(t)
	before := signedPackage(t, key, 1, 1, fedStackFiles("before"), "")
	pkg := signedPackage(t, key, 1, 2, fedStackFiles("a"), "")
	api := fedNorca(before, pkg)
	b := federationBinding(false, key.publicPEM)

	// What the leader that lost its lease left: the run of 1.2 started.
	store := &MemoryStore{}
	if err := store.Save(t.Context(), b, &BindingStatus{Binding: b.Name, Phase: PhaseApplying, LastSeenCommit: revisionOf(pkg),
		LastAppliedCommit: revisionOf(before), LastGoodCommit: revisionOf(before), LastAppliedLineage: fedLineage}); err != nil {
		t.Fatal(err)
	}

	r := NewReconciler(nil, api, time.Millisecond)
	r.SetStore(store)
	r.SetFederationVerifier(fedverify.Verify)
	t.Cleanup(r.Close)
	r.RegisterBinding(*b)

	r.PollOnce(t.Context(), b.Name)
	waitFor(t, func() bool {
		st, _ := store.Load(t.Context(), b)
		return st.Phase == PhaseInSync && st.LastAppliedCommit == revisionOf(pkg)
	})
	waitIdle(t, r, b.Name)

	// The next poll finds the revision applied.
	r.PollOnce(t.Context(), b.Name)
	waitIdle(t, r, b.Name)
	if n := api.count(applyCall); n != 1 {
		t.Fatalf("%d applies", n)
	}
	for _, req := range api.asked() {
		if req.FederationObject != pkg.pointer.Object {
			t.Fatalf("%s applies the object %q, not %q", req.Path, req.FederationObject, pkg.pointer.Object)
		}
	}

	st, err := store.Load(t.Context(), b)
	if err != nil {
		t.Fatal(err)
	}
	if st.LastGoodCommit != revisionOf(pkg) || st.PreviousAppliedCommit != revisionOf(before) || st.LastPollError != "" ||
		st.LastAppliedDigest != pkg.pointer.Digest {
		t.Fatalf("status %+v", st)
	}
}

// packageAnswer is a cluster whose read of a package answers status and body
// in place of the package, while status is set.
type packageAnswer struct {
	*fakeNorca
	status atomic.Int64
	body   string
}

func (p *packageAnswer) API(ctx context.Context, method, path string, body []byte) (int, string, error) {
	if status := int(p.status.Load()); status != 0 && strings.HasPrefix(path, federationPackagePath) {
		return status, p.body, nil
	}

	return p.fakeNorca.API(ctx, method, path, body)
}

// appliedStatus is the status of a binding that applied the package, in the
// config of the lineage the fake cluster reports.
func appliedStatus(b *config.GitOpsBinding, p fedPackage) *BindingStatus {
	return &BindingStatus{Binding: b.Name, Phase: PhaseInSync, LastSeenCommit: revisionOf(p), LastGoodCommit: revisionOf(p),
		LastAppliedCommit: revisionOf(p), LastAppliedDigest: p.pointer.Digest, LastAppliedObject: p.pointer.Object,
		LastAppliedLineage: fedLineage}
}

// A pointer orders by its own pair, which is not signed; the signature is
// for the pair the package was published as, the pair of its object. A
// pointer of a higher pair over a package published below the applied one
// (2.3 over the object 1.3, when the region applied 1.9: a mirror that was
// behind and became the origin, or a pointer somebody forged with an old
// signed package) would set the region back, and with prune delete what the
// newer packages made. Such a package is only planned, the status names
// both pairs, and only a sync a person asks for after that applies it.
func TestFederationRun_OlderSignedPackage(t *testing.T) {
	key := newFedKey(t)
	applied := signedPackage(t, key, 1, 9, fedStackFiles("applied"), "")
	old := signedPackage(t, key, 1, 3, fedStackFiles("old"), "")
	lagging := old
	lagging.pointer.Epoch = 2 // the pointer 2.3 over the object 1.3

	setup := func(t *testing.T, st *BindingStatus) (*fakeNorca, *config.GitOpsBinding, *MemoryStore, *Reconciler) {
		t.Helper()

		api := fedNorca(applied, lagging)
		b := federationBinding(false, key.publicPEM)
		b.Policy.Prune = true
		store := &MemoryStore{}
		if st == nil {
			st = appliedStatus(b, applied)
		}
		if err := store.Save(t.Context(), b, st); err != nil {
			t.Fatal(err)
		}

		return api, b, store, fedReconciler(t, api, b, store, nil)
	}

	// planned checks that the run of the older package only planned it.
	planned := func(t *testing.T, api *fakeNorca, st *BindingStatus) {
		t.Helper()

		if n := api.count(applyCall); n != 0 {
			t.Fatalf("%d applies of a package published below the applied one: %v", n, api.called())
		}
		if st.LastAppliedCommit != revisionOf(applied) || st.LastAppliedObject != applied.pointer.Object || st.LastGoodCommit != revisionOf(lagging) {
			t.Fatalf("status %+v; want %s still applied and %s planned", st, revisionOf(applied), revisionOf(lagging))
		}
		if st.OlderCommit != revisionOf(lagging) || !strings.Contains(st.Older, "1.3") || !strings.Contains(st.Older, "1.9") ||
			!strings.Contains(st.Older, config.FederationSyncCommand) {
			t.Fatalf("older %q of %q; want both pairs and the command of %s", st.Older, st.OlderCommit, revisionOf(lagging))
		}
	}

	t.Run("is only planned, and a sync applies it", func(t *testing.T) {
		api, b, store, r := setup(t, nil)

		r.PollOnce(t.Context(), b.Name)
		planned(t, api, settledAt(t, r, store, b, PhaseOutOfSync))

		// The next poll starts nothing: the package was planned.
		r.PollOnce(t.Context(), b.Name)
		waitIdle(t, r, b.Name)
		if n := api.count(planCall); n != 1 {
			t.Fatalf("%d plans after the second poll", n)
		}

		req := RunRequest{Sync: "s1"}
		ask(t, r, b, req)

		st := served(t, r, store, b, req)
		if api.count(applyCall) != 1 || st.LastAppliedCommit != revisionOf(lagging) || st.LastAppliedObject != old.pointer.Object ||
			st.Older != "" || st.OlderCommit != "" || st.Phase != PhaseInSync {
			t.Fatalf("%d applies, status %+v; want the older package applied by the sync", api.count(applyCall), st)
		}
	})

	t.Run("is not applied for a request made before it was shown", func(t *testing.T) {
		st := appliedStatus(federationBinding(false), applied)
		st.SyncRequestPending, st.PruneGuardedRequestPending = "s0", "p0"
		api, b, store, r := setup(t, st)

		r.PollOnce(t.Context(), b.Name)
		planned(t, api, served(t, r, store, b, RunRequest{Sync: "s0", PruneGuarded: "p0"}))
	})

	t.Run("is not applied for a prune-guarded request alone", func(t *testing.T) {
		api, b, store, r := setup(t, nil)

		r.PollOnce(t.Context(), b.Name)
		settledAt(t, r, store, b, PhaseOutOfSync)

		req := RunRequest{PruneGuarded: "p1"}
		ask(t, r, b, req)
		planned(t, api, served(t, r, store, b, req))
	})

	t.Run("a status without the applied object compares the applied pair", func(t *testing.T) {
		st := appliedStatus(federationBinding(false), applied)
		st.LastAppliedObject = ""
		api, b, store, r := setup(t, st)

		r.PollOnce(t.Context(), b.Name)

		got := settledAt(t, r, store, b, PhaseOutOfSync)
		if api.count(applyCall) != 0 || got.OlderCommit != revisionOf(lagging) || got.LastAppliedCommit != revisionOf(applied) {
			t.Fatalf("%d applies, status %+v", api.count(applyCall), got)
		}
	})

	t.Run("another package published as the applied pair", func(t *testing.T) {
		other := signedPackage(t, key, 1, 9, fedStackFiles("other"), "")
		other.pointer.Epoch = 2
		api := fedNorca(applied, other)
		b := federationBinding(false, key.publicPEM)
		runner := federationRunner(api)
		runner.Applied, runner.AppliedDigest, runner.AppliedObject = revisionOf(applied), applied.pointer.Digest, applied.pointer.Object
		runner.AppliedLineage = fedLineage

		res, err := runner.Run(t.Context(), b, FetchOptionsFor(b), nil)
		if err != nil || res.Older == "" || api.count(applyCall) != 0 {
			t.Fatalf("result %+v, err %v, %d applies; want only a plan", res, err, api.count(applyCall))
		}
	})

	// The sync was taken while another run was under way, before the status
	// showed the package as older: it is no consent to going back.
	t.Run("is not applied for a sync taken before it was shown, though still pending", func(t *testing.T) {
		st := appliedStatus(federationBinding(false), applied)
		st.Older, st.OlderCommit = "shown by the run that ended after the sync was taken", revisionOf(lagging)
		st.LastSeenCommit = revisionOf(lagging)
		st.SyncRequestPending, st.SyncRequestCommit = "s1", revisionOf(lagging)
		api, b, store, r := setup(t, st)

		r.PollOnce(t.Context(), b.Name)
		planned(t, api, served(t, r, store, b, RunRequest{Sync: "s1"}))
	})

	// A status written before the object of the applied package was kept:
	// another package of the applied pair is not the applied one, whatever
	// the epoch of its pointer.
	t.Run("another package published as the applied pair, a status without the object", func(t *testing.T) {
		other := signedPackage(t, key, 1, 9, fedStackFiles("other"), "")
		other.pointer.Epoch = 2

		for name, digest := range map[string]string{"with the digest": applied.pointer.Digest, "without it": ""} {
			api := fedNorca(applied, other)
			b := federationBinding(false, key.publicPEM)
			runner := federationRunner(api)
			runner.Applied, runner.AppliedDigest, runner.AppliedLineage = revisionOf(applied), digest, fedLineage

			res, err := runner.Run(t.Context(), b, FetchOptionsFor(b), nil)
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			// Without the digest nothing tells the two apart: it applies.
			if planned := res.Older != "" && api.count(applyCall) == 0; planned != (digest != "") {
				t.Fatalf("%s: result %+v, %d applies", name, res, api.count(applyCall))
			}
		}
	})

	t.Run("a package published above the applied one applies", func(t *testing.T) {
		newer := signedPackage(t, key, 1, 10, fedStackFiles("newer"), "")
		newer.pointer.Epoch = 2 // promoted since
		api := fedNorca(applied, newer)
		b := federationBinding(false, key.publicPEM)
		runner := federationRunner(api)
		runner.Applied, runner.AppliedDigest, runner.AppliedObject = revisionOf(applied), applied.pointer.Digest, applied.pointer.Object
		runner.AppliedLineage = fedLineage

		res, err := runner.Run(t.Context(), b, FetchOptionsFor(b), nil)
		if err != nil || res.Outcome != OutcomeApplied || res.Older != "" || res.Object != newer.pointer.Object {
			t.Fatalf("result %+v, err %v; want applied", res, err)
		}
	})
}

// The pointer of a region can come before its package (after a move of the
// origin every region makes its mirrors again): the servers answer that they
// have no such package, or that their streams cannot be used now. The run is
// retried with the backoff for as long as it takes, the error stays in the
// status, and the wait never makes the binding Degraded, whatever
// max_failures says. The package applies when it arrived.
func TestFederationRun_PackageComesAfterThePointer(t *testing.T) {
	for name, status := range map[string]int{"not found": 0, "the streams cannot be used": http.StatusServiceUnavailable} {
		t.Run(name, func(t *testing.T) {
			key := newFedKey(t)
			before := signedPackage(t, key, 1, 1, fedStackFiles("before"), "")
			pkg := signedPackage(t, key, 1, 2, fedStackFiles("a"), "")
			fake := fedNorca(before, pkg)
			delete(fake.packages, pkg.pointer.Object)
			api := &packageAnswer{fakeNorca: fake, body: "the federation streams can't be used now"}
			api.status.Store(int64(status))

			b := federationBinding(false, key.publicPEM)
			maxFailures := 3
			b.Policy.MaxFailures = &maxFailures
			store := &MemoryStore{}
			if err := store.Save(t.Context(), b, appliedStatus(b, before)); err != nil {
				t.Fatal(err)
			}
			r := fedReconciler(t, api, b, store, nil)
			clock := &testClock{}
			r.now = clock.now

			var st *BindingStatus
			for i := range 2 * maxFailures {
				clock.ahead.Add(int64(time.Hour))
				r.PollOnce(t.Context(), b.Name)
				waitFor(t, func() bool {
					st, _ = store.Load(t.Context(), b)
					return st.Waits == i+1 && !r.active(b.Name)
				})

				if st.Phase != PhaseFailed || !st.Retryable || st.ConsecutiveFailures != 0 || st.LastError == "" ||
					st.LastAppliedCommit != revisionOf(before) {
					t.Fatalf("after %d retries: status %+v; want a failure that is retried and not counted", i+1, st)
				}
				if wait := st.NextRetry.Sub(st.LastRun); wait != backoff(i+1) {
					t.Fatalf("after %d retries the next one waits %s, want %s", i+1, wait, backoff(i+1))
				}
			}

			fake.arrive(pkg)
			api.status.Store(0)
			clock.ahead.Add(int64(time.Hour))
			r.PollOnce(t.Context(), b.Name)

			st = settledAt(t, r, store, b, PhaseInSync)
			if st.LastAppliedCommit != revisionOf(pkg) || st.Waits != 0 || st.LastError != "" {
				t.Fatalf("status %+v; want %s applied", st, revisionOf(pkg))
			}
		})
	}
}

// The servers can report a pointer while the lineage key of their config
// holds no lineage: the origin writes the key again on its next pass. The
// run waits for it as for a package: it is retried with the backoff, the
// status says what is awaited, the wait is no failure of max_failures, and
// the package applies when the lineage is back.
func TestFederationRun_LineageComesAfterThePointer(t *testing.T) {
	key := newFedKey(t)
	before := signedPackage(t, key, 1, 1, fedStackFiles("before"), "")
	pkg := signedPackage(t, key, 1, 2, fedStackFiles("a"), "")
	api := fedNorca(before, pkg)
	api.setLineage("none")

	b := federationBinding(false, key.publicPEM)
	maxFailures := 2
	b.Policy.MaxFailures = &maxFailures
	store := &MemoryStore{}
	if err := store.Save(t.Context(), b, appliedStatus(b, before)); err != nil {
		t.Fatal(err)
	}
	r := fedReconciler(t, api, b, store, nil)
	clock := &testClock{}
	r.now = clock.now

	var st *BindingStatus
	for i := range 2 * maxFailures {
		clock.ahead.Add(int64(time.Hour))
		r.PollOnce(t.Context(), b.Name)
		waitFor(t, func() bool {
			st, _ = store.Load(t.Context(), b)
			return st.Waits+st.ConsecutiveFailures == i+1 && !r.active(b.Name)
		})

		if st.Phase != PhaseFailed || !st.Retryable || st.ConsecutiveFailures != 0 || st.Waits != i+1 ||
			st.LastAppliedCommit != revisionOf(before) {
			t.Fatalf("after %d runs: status %+v; want a wait that is retried and not counted as a failure", i+1, st)
		}
		if !strings.Contains(st.LastError, "the lineage of the config of the federation") || !strings.Contains(st.LastError, "awaited") {
			t.Fatalf("after %d runs the status does not say what is awaited: %q", i+1, st.LastError)
		}
	}
	sentNothing(t, api, false)

	api.setLineage("")
	clock.ahead.Add(int64(time.Hour))
	r.PollOnce(t.Context(), b.Name)

	st = settledAt(t, r, store, b, PhaseInSync)
	if st.LastAppliedCommit != revisionOf(pkg) || st.Waits != 0 || st.LastError != "" {
		t.Fatalf("status %+v; want %s applied", st, revisionOf(pkg))
	}
}

// A read of the package the servers refuse, or answer without a package, is
// a failure of the run as any other: it is not retried, it counts, and the
// binding waits for a new pointer.
func TestFederationRun_PackageRefused(t *testing.T) {
	for name, tc := range map[string]struct {
		status int
		body   string
	}{
		"forbidden":     {http.StatusForbidden, "Permission denied"},
		"a bad request": {http.StatusBadRequest, "invalid federation object name"},
		"empty":         {http.StatusOK, ""},
	} {
		t.Run(name, func(t *testing.T) {
			key := newFedKey(t)
			before := signedPackage(t, key, 1, 1, fedStackFiles("before"), "")
			pkg := signedPackage(t, key, 1, 2, fedStackFiles("a"), "")
			api := &packageAnswer{fakeNorca: fedNorca(before, pkg), body: tc.body}
			api.status.Store(int64(tc.status))

			b := federationBinding(false, key.publicPEM)
			store := &MemoryStore{}
			if err := store.Save(t.Context(), b, appliedStatus(b, before)); err != nil {
				t.Fatal(err)
			}
			r := fedReconciler(t, api, b, store, nil)

			err := r.ReconcileBinding(t.Context(), b.Name, triggerPoll, nil)
			st, serr := store.Load(t.Context(), b)
			if serr != nil {
				t.Fatal(serr)
			}

			if err == nil || IsTransient(err) || st.Phase != PhaseFailed || st.Retryable || st.ConsecutiveFailures != 1 || st.Waits != 0 {
				t.Fatalf("err %v, status %+v; want a failure that counts and is not retried", err, st)
			}
			sentNothing(t, api.fakeNorca, true)
		})
	}
}

// waitIdle waits until the binding has no run in progress or scheduled: a
// run a poll scheduled is over.
func waitIdle(t *testing.T, r *Reconciler, name string) {
	t.Helper()

	waitFor(t, func() bool { return !r.active(name) })
}

// A promotion of a new origin writes the pointer again at a raised epoch
// over the same object (pointer 3.5, object 1.5): the signature is checked
// for the pair of the object, the revision and the order take the pair of
// the pointer, and the package the region applied is only recorded under its
// new pair.
func TestFederationRun_Promotion(t *testing.T) {
	key := newFedKey(t)

	// raise is the package as a promotion to the epoch leaves it.
	raise := func(p fedPackage, epoch uint64) fedPackage {
		p.pointer.Epoch = epoch
		return p
	}

	pkg := signedPackage(t, key, 1, 5, fedStackFiles("a"), "")
	promoted := raise(pkg, 3)

	t.Run("applies the package at the raised pair", func(t *testing.T) {
		api := fedNorca(promoted)
		b := federationBinding(false, key.publicPEM)

		res, err := federationRunner(api).Run(t.Context(), b, FetchOptionsFor(b), nil)
		if err != nil {
			t.Fatal(err)
		}
		if res.Outcome != OutcomeApplied || res.Commit != revisionOf(promoted) || !strings.HasPrefix(res.Commit, "e3.v5-") {
			t.Fatalf("result %+v; want applied at %s", res, revisionOf(promoted))
		}
		for _, req := range api.asked() {
			if req.FederationObject != pkg.pointer.Object || !strings.HasPrefix(req.FederationObject, "1.5-") {
				t.Fatalf("%s applies the object %q", req.Path, req.FederationObject)
			}
		}
	})

	t.Run("records the applied package", func(t *testing.T) {
		api := fedNorca(promoted)
		b := federationBinding(false, key.publicPEM)
		store := &MemoryStore{}
		if err := store.Save(t.Context(), b, &BindingStatus{Binding: b.Name, Phase: PhaseInSync,
			LastSeenCommit: revisionOf(pkg), LastAppliedCommit: revisionOf(pkg), LastAppliedDigest: pkg.pointer.Digest,
			LastGoodCommit: revisionOf(pkg)}); err != nil {
			t.Fatal(err)
		}
		r := NewReconciler(nil, api, time.Millisecond)
		r.SetStore(store)
		r.SetFederationVerifier(fedverify.Verify)
		t.Cleanup(r.Close)
		r.RegisterBinding(*b)

		r.PollOnce(t.Context(), b.Name)
		waitFor(t, func() bool {
			st, _ := store.Load(t.Context(), b)
			return st.LastAppliedCommit == revisionOf(promoted)
		})

		st, err := store.Load(t.Context(), b)
		if err != nil {
			t.Fatal(err)
		}
		if st.Phase != PhaseInSync || st.LastGoodCommit != revisionOf(promoted) || st.LastError != "" ||
			st.LastAppliedDigest != pkg.pointer.Digest {
			t.Fatalf("status %+v", st)
		}
		// Nothing fetched, nothing sent: the package was verified when it
		// was applied.
		sentNothing(t, api, false)
		waitIdle(t, r, b.Name)

		// The next poll finds the new revision recorded.
		r.PollOnce(t.Context(), b.Name)
		waitIdle(t, r, b.Name)
		sentNothing(t, api, false)
	})

	// After a move of the origin the pointer of the new origin reaches a
	// region before the package does, which the region applied long ago: the
	// run needs no package to record the new pair.
	t.Run("records the applied package the region does not hold yet", func(t *testing.T) {
		api := fedNorca(promoted)
		api.packages = map[string][]byte{}
		b := federationBinding(false, key.publicPEM)
		store := &MemoryStore{}
		if err := store.Save(t.Context(), b, appliedStatus(b, pkg)); err != nil {
			t.Fatal(err)
		}
		r := fedReconciler(t, api, b, store, nil)

		if err := r.ReconcileBinding(t.Context(), b.Name, triggerPoll, nil); err != nil {
			t.Fatal(err)
		}

		st, err := store.Load(t.Context(), b)
		if err != nil {
			t.Fatal(err)
		}
		if st.Phase != PhaseInSync || st.LastAppliedCommit != revisionOf(promoted) || st.LastAppliedDigest != pkg.pointer.Digest {
			t.Fatalf("status %+v; want %s recorded", st, revisionOf(promoted))
		}
		sentNothing(t, api, false)
	})

	// Only the whole digest and the version of the applied package make the
	// run a record: the revision keeps 12 hex digits of the digest.
	hex := strings.TrimPrefix(pkg.pointer.Digest, "sha256:")
	last := "0"
	if hex[63] == '0' {
		last = "1"
	}
	sameHead := "sha256:" + hex[:63] + last // the same 12 hex digits

	for _, tc := range []struct {
		name          string
		applied       string
		appliedDigest string
		record        bool
		older         bool
	}{
		{"the same digest and version at a raised epoch", revisionOf(pkg), pkg.pointer.Digest, true, false},
		// Another package published as the applied pair is no newer one: it
		// is only planned.
		{"the same 12 hex digits of another digest", revisionOf(pkg), sameHead, false, true},
		{"the same digest at another version", fmt.Sprintf("e1.v4-%s", hex[:12]), pkg.pointer.Digest, false, false},
		{"a status without the whole digest", revisionOf(pkg), "", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := fedNorca(promoted)
			b := federationBinding(false, key.publicPEM)
			runner := federationRunner(api)
			runner.Applied, runner.AppliedDigest, runner.AppliedLineage = tc.applied, tc.appliedDigest, fedLineage

			res, err := runner.Run(t.Context(), b, FetchOptionsFor(b), nil)
			if err != nil {
				t.Fatal(err)
			}
			if res.Commit != revisionOf(promoted) || res.Digest != pkg.pointer.Digest {
				t.Fatalf("result %+v; want %s of %s", res, revisionOf(promoted), pkg.pointer.Digest)
			}

			if tc.record {
				if res.Outcome != OutcomeInSync || !res.Recorded {
					t.Fatalf("result %+v; want recorded", res)
				}
				sentNothing(t, api, false)

				return
			}

			if tc.older {
				if res.Older == "" || res.Recorded || api.count(applyCall) != 0 {
					t.Fatalf("result %+v after %v; want only planned, as older", res, api.called())
				}

				return
			}

			if res.Outcome != OutcomeApplied || res.Recorded || api.count(applyCall) != 1 {
				t.Fatalf("result %+v after %v; want applied once", res, api.called())
			}
		})
	}

	t.Run("a lower pair after the promotion", func(t *testing.T) {
		older := signedPackage(t, key, 2, 9, fedStackFiles("older"), "")
		api := fedNorca(older)
		b := federationBinding(false, key.publicPEM)
		runner := federationRunner(api)
		runner.Applied, runner.AppliedLineage = revisionOf(promoted), fedLineage

		if _, err := runner.Run(t.Context(), b, FetchOptionsFor(b), nil); err == nil || !strings.Contains(err.Error(), "not greater than the applied pair") {
			t.Fatalf("err %v", err)
		}
		sentNothing(t, api, false)
	})

	t.Run("signed for the raised pair", func(t *testing.T) {
		api := fedNorca(raise(signedPackage(t, key, 1, 5, fedStackFiles("a"), "3.5"), 3))
		b := federationBinding(false, key.publicPEM)

		if _, err := federationRunner(api).Run(t.Context(), b, FetchOptionsFor(b), nil); err == nil || !strings.Contains(err.Error(), "no signature") {
			t.Fatalf("err %v", err)
		}
		sentNothing(t, api, true)
	})

	t.Run("an object above the epoch of the pointer", func(t *testing.T) {
		api := fedNorca(raise(signedPackage(t, key, 3, 5, fedStackFiles("a"), ""), 1))
		b := federationBinding(false, key.publicPEM)

		if _, err := federationRunner(api).Run(t.Context(), b, FetchOptionsFor(b), nil); err == nil || !strings.Contains(err.Error(), "at an epoch of at most 1") {
			t.Fatalf("err %v", err)
		}
		sentNothing(t, api, false)
	})
}

// fedPlanAnswer is the answer of a plan of the stack federation of
// norca-system with one release, ns, of the action and the members of its
// plan.
func fedPlanAnswer(t *testing.T, action string, members map[string]any) fakeAnswer {
	t.Helper()

	rp := map[string]any{
		"release": map[string]string{"namespace": config.SystemNamespace, "name": "ns"},
		"action":  action,
		"module":  map[string]string{"name": "ns", "version": "1.0.0"},
	}
	maps.Copy(rp, members)

	body, err := json.Marshal(map[string]any{"Plan": map[string]any{"stack": "federation", "region": "eu", "releases": []any{rp}, "outputs": []any{}}})
	if err != nil {
		t.Fatal(err)
	}

	return fakeAnswer{status: http.StatusOK, body: string(body)}
}

// A federation run without adopt does not apply a plan that takes over
// resources no release owns: the error says what it takes over and names the
// adopt of the Binding. A run that only plans keeps what the apply would take
// over in its result; one with adopt applies it.
func TestFederationRun_TakeOver(t *testing.T) {
	key := newFedKey(t)
	pkg := signedPackage(t, key, 1, 2, fedStackFiles("a"), "")

	for _, tc := range []struct {
		name, takesOver, text string
	}{
		{name: "resources", takesOver: "resources no release owns: namespace/team",
			text: "an apply takes over resources no release owns: namespace/team"},
		{name: "a release and resources", takesOver: "the stack norca-system/old; resources no release owns: namespace/team",
			text: "an apply takes it over from the stack norca-system/old and takes over resources no release owns: namespace/team"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plan := fedPlanAnswer(t, "install", map[string]any{"takes_over": tc.takesOver})

			api := fedNorca(pkg)
			api.plans = []fakeAnswer{plan}
			_, err := federationRunner(api).Run(t.Context(), federationBinding(false, key.publicPEM), FetchOptionsFor(federationBinding(false, key.publicPEM)), nil)
			if err == nil || !strings.Contains(err.Error(), "the release norca-system/ns ("+tc.text+"): ") ||
				!strings.Contains(err.Error(), "federation.adopt") || !strings.Contains(err.Error(), config.FederationSyncCommand) ||
				strings.Contains(err.Error(), "rigger stack apply") {
				t.Fatalf("err %v", err)
			}
			if n := api.count(applyCall); n != 0 {
				t.Fatalf("%d applies", n)
			}

			api = fedNorca(pkg)
			api.plans = []fakeAnswer{plan}
			b := federationBinding(false, key.publicPEM).WithMode(config.GitOpsModePlanOnly)
			res, err := federationRunner(api).Run(t.Context(), b, FetchOptionsFor(b), nil)
			if err != nil || res.Outcome != OutcomePlanned || res.TakesOver != "norca-system/ns: "+tc.text {
				t.Fatalf("plan only: %+v, %v", res, err)
			}

			api = fedNorca(pkg)
			api.plans = []fakeAnswer{plan}
			b = federationBinding(true, key.publicPEM)
			res, err = federationRunner(api).Run(t.Context(), b, FetchOptionsFor(b), nil)
			if err != nil || res.Outcome != OutcomeApplied || res.TakesOver != "" || api.count(applyCall) != 1 {
				t.Fatalf("with adopt: %+v, %v", res, err)
			}
		})
	}
}

// The line of an outcome names what a federation run kept of a release:
// after a change of it, and in place of "done" for a release it left as it
// is or kept with only what it holds.
func TestOutcomeLine_Held(t *testing.T) {
	const holds = "namespace/team: namespace"

	for name, tc := range map[string]struct {
		outcome operationRelease
		want    string
	}{
		"an upgrade that holds": {
			outcome: operationRelease{Namespace: "norca-system", Release: "base", Action: "upgrade", Revision: 4, Held: true, Holds: []string{holds}},
			want:    "upgrade norca-system/base: done (revision 4); it keeps " + holds,
		},
		"an upgrade not made again": {
			outcome: operationRelease{Namespace: "norca-system", Release: "base", Action: "upgrade", Held: true, Holds: []string{holds}},
			want:    "upgrade norca-system/base: held, it keeps " + holds,
		},
		"a removal kept": {
			outcome: operationRelease{Namespace: "norca-system", Release: "old", Action: "remove", Revision: 3, Held: true, Holds: []string{holds}},
			want:    "remove norca-system/old: held, it keeps " + holds,
		},
		"a removal": {
			outcome: operationRelease{Namespace: "norca-system", Release: "old", Action: "remove"},
			want:    "remove norca-system/old: done (revision 0)",
		},
		"unchanged": {outcome: operationRelease{Namespace: "norca-system", Release: "base", Action: "unchanged"}},
	} {
		t.Run(name, func(t *testing.T) {
			got, ok := outcomeLine(tc.outcome)
			if got != tc.want || ok != (tc.want != "") {
				t.Fatalf("outcomeLine = %q, %v; want %q", got, ok, tc.want)
			}
		})
	}
}

// A release whose plan changes nothing but what it holds, for the reasons it
// holds it, is no change of a federation run without PruneGuarded: the run is
// in sync, applies nothing, and names what is held. A plan that holds a new
// resource, or a run with PruneGuarded, applies. After an apply what is held
// is what the outcomes of the operation name, not what the plan showed: the
// servers decide a hold when they delete.
func TestFederationRun_HeldOnly(t *testing.T) {
	key := newFedKey(t)
	pkg := signedPackage(t, key, 1, 2, fedStackFiles("a"), "")

	const held = "namespace/team: namespace"

	heldDelete := map[string]any{"kind": "namespace", "name": "team", "action": "delete", "held": true, "held_reason": "namespace"}
	heldVar := map[string]any{"kind": "variable", "namespace": "norca-system", "name": "v", "action": "delete", "held": true, "held_reason": "deleting it stops work"}

	for _, tc := range []struct {
		name         string
		action       string
		members      map[string]any
		mode         string
		prune        bool
		pruneGuarded bool
		applyHolds   []string
		outcome      string
		held         []string
	}{
		{name: "an upgrade that only holds", action: "upgrade", members: map[string]any{"changes": []any{heldDelete}, "held": []string{held}, "holding": true},
			outcome: OutcomeInSync, held: []string{held}},
		{name: "an upgrade that only holds, plan only", action: "upgrade", members: map[string]any{"changes": []any{heldDelete}, "held": []string{held}, "holding": true},
			mode: config.GitOpsModePlanOnly, outcome: OutcomeInSync, held: []string{held}},
		{name: "a remove that only holds", action: "remove", members: map[string]any{"changes": []any{heldDelete}, "held": []string{held}},
			prune: true, outcome: OutcomeInSync, held: []string{held}},
		{name: "a resource of a namespace held", action: "upgrade", members: map[string]any{"changes": []any{heldVar},
			"held": []string{"variable/norca-system/v: deleting it stops work"}, "holding": true},
			outcome: OutcomeInSync, held: []string{"variable/norca-system/v: deleting it stops work"}},
		// A new module version of a holding release whose resources stay as
		// they are: the servers plan an upgrade of new content, not
		// Holding, and it is applied.
		{name: "a new version whose resources stay", action: "upgrade", members: map[string]any{"changes": []any{heldDelete}, "held": []string{held}},
			applyHolds: []string{held}, outcome: OutcomeApplied, held: []string{held}},
		{name: "a new hold", action: "upgrade", members: map[string]any{"changes": []any{heldDelete}},
			applyHolds: []string{held}, outcome: OutcomeApplied, held: []string{held}},
		{name: "a hold and a change", action: "upgrade", members: map[string]any{"held": []string{held}, "holding": true,
			"changes": []any{heldDelete, map[string]any{"kind": "variable", "namespace": "norca-system", "name": "v", "action": "update"}}},
			applyHolds: []string{held}, outcome: OutcomeApplied, held: []string{held}},
		{name: "a hold and a drift to heal", action: "upgrade", members: map[string]any{"changes": []any{heldDelete}, "held": []string{held}, "holding": true,
			"drift": []any{map[string]any{"kind": "job", "name": "web", "detail": "modified"}}},
			applyHolds: []string{held}, outcome: OutcomeApplied, held: []string{held}},
		{name: "a hold for another reason", action: "upgrade", members: map[string]any{"changes": []any{heldDelete}, "held": []string{"namespace/team: node pool"}, "holding": true},
			applyHolds: []string{held}, outcome: OutcomeApplied, held: []string{held}},
		// The plan showed a plain delete, and the servers held it when
		// they deleted: the resource had changed meanwhile.
		{name: "a hold only the apply decided", action: "upgrade", prune: true,
			members:    map[string]any{"changes": []any{map[string]any{"kind": "namespace", "name": "team", "action": "delete"}}},
			applyHolds: []string{"namespace/team: changed while the run deleted it", "job/norca-system/a: changed while the run deleted it"},
			outcome:    OutcomeApplied,
			held:       []string{"job/norca-system/a: changed while the run deleted it", "namespace/team: changed while the run deleted it"}},
		// The plan showed a hold the apply did not need to make: the work
		// that held it was gone by then.
		{name: "a hold of the plan the apply did not make", action: "upgrade", members: map[string]any{"changes": []any{heldDelete}},
			outcome: OutcomeApplied},
		{name: "prune-guarded", action: "upgrade", pruneGuarded: true,
			members: map[string]any{"changes": []any{map[string]any{"kind": "namespace", "name": "team", "action": "delete"}}, "held": []string{held}, "holding": true},
			outcome: OutcomeApplied},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := fedNorca(pkg)
			api.plans = []fakeAnswer{fedPlanAnswer(t, tc.action, tc.members)}
			api.outcomeHolds = tc.applyHolds

			b := federationBinding(false, key.publicPEM)
			b.Policy.Prune = tc.prune
			if tc.mode != "" {
				b = b.WithMode(tc.mode)
			}

			runner := federationRunner(api)
			runner.PruneGuarded = tc.pruneGuarded

			res, err := runner.Run(t.Context(), b, FetchOptionsFor(b), nil)
			if err != nil {
				t.Fatal(err)
			}
			if res.Outcome != tc.outcome || !slices.Equal(res.Held, tc.held) {
				t.Fatalf("result %+v; want %s, held %v", res, tc.outcome, tc.held)
			}

			applies := 0
			if tc.outcome == OutcomeApplied {
				applies = 1
			}
			if n := api.count(applyCall); n != applies {
				t.Fatalf("%d applies, want %d", n, applies)
			}
			for _, req := range api.asked() {
				if req.PruneGuarded != tc.pruneGuarded || !req.Federation {
					t.Fatalf("%s: request %+v", req.Path, req)
				}
			}
		})
	}
}

// A federation run that would have applied and found nothing to do makes its
// package the applied one: the region is as that package makes it, but for
// what it holds. The status then names the pair the region runs, and the
// next packages are compared with it. A run that only plans (the policy, the
// first package before its sync, a package older than the applied one)
// records nothing: nobody let it apply.
func TestFederationRun_InSyncIsApplied(t *testing.T) {
	key := newFedKey(t)
	before := signedPackage(t, key, 1, 1, fedStackFiles("before"), "")
	pkg := signedPackage(t, key, 1, 2, fedStackFiles("a"), "")
	older := signedPackage(t, key, 1, 1, fedStackFiles("older"), "")
	older.pointer.Epoch = 2 // the pointer 2.1 over the object 1.1

	const held = "namespace/team: namespace"

	unchanged := fedPlanAnswer(t, "unchanged", nil)
	holds := fedPlanAnswer(t, "upgrade", map[string]any{"holding": true, "held": []string{held},
		"changes": []any{map[string]any{"kind": "namespace", "name": "team", "action": "delete", "held": true, "held_reason": "namespace"}}})

	for _, tc := range []struct {
		name     string
		applied  *fedPackage // the package the binding applied before; nil: none
		pointer  fedPackage
		plan     fakeAnswer
		mode     string
		sync     bool
		recorded bool
	}{
		{name: "a package that changes nothing", applied: &before, pointer: pkg, plan: unchanged, recorded: true},
		{name: "a package whose plan only holds", applied: &before, pointer: pkg, plan: holds, recorded: true},
		{name: "a policy that only plans", applied: &before, pointer: pkg, plan: unchanged, mode: config.GitOpsModePlanOnly},
		{name: "a sync under a policy that only plans", applied: &before, pointer: pkg, plan: unchanged, mode: config.GitOpsModePlanOnly, sync: true, recorded: true},
		{name: "the first package by itself", pointer: pkg, plan: unchanged},
		{name: "the first package synced", pointer: pkg, plan: unchanged, sync: true, recorded: true},
		{name: "a package older than the applied one", applied: &pkg, pointer: older, plan: unchanged},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := fedNorca(tc.pointer)
			api.plans = []fakeAnswer{tc.plan}

			b := federationBinding(false, key.publicPEM)
			if tc.mode != "" {
				b = b.WithMode(tc.mode)
			}

			store := &MemoryStore{}
			was := &BindingStatus{Binding: b.Name}
			if tc.applied != nil {
				was = appliedStatus(b, *tc.applied)
			}
			if tc.sync {
				// Asked when the status showed the pointer.
				was.SyncRequestPending, was.SyncRequestCommit = "s1", revisionOf(tc.pointer)
			}
			if err := store.Save(t.Context(), b, was); err != nil {
				t.Fatal(err)
			}
			r := fedReconciler(t, api, b, store, nil)

			if err := r.ReconcileBinding(t.Context(), b.Name, triggerPoll, nil); err != nil {
				t.Fatal(err)
			}

			st, err := store.Load(t.Context(), b)
			if err != nil {
				t.Fatal(err)
			}
			if st.Phase != PhaseInSync || api.count(applyCall) != 0 {
				t.Fatalf("status %+v, %d applies; want InSync without an apply", st, api.count(applyCall))
			}

			if !tc.recorded {
				if st.LastAppliedCommit != was.LastAppliedCommit || st.LastAppliedObject != was.LastAppliedObject || st.LastAppliedDigest != was.LastAppliedDigest {
					t.Fatalf("status %+v; want the applied package as it was (%q)", st, was.LastAppliedCommit)
				}

				return
			}

			if st.LastAppliedCommit != revisionOf(tc.pointer) || st.LastAppliedObject != tc.pointer.pointer.Object ||
				st.LastAppliedDigest != tc.pointer.pointer.Digest || st.PreviousAppliedCommit != was.LastAppliedCommit {
				t.Fatalf("status %+v; want %s recorded as applied after %q", st, revisionOf(tc.pointer), was.LastAppliedCommit)
			}
			if tc.plan == holds && !slices.Equal(st.Held, []string{held}) {
				t.Fatalf("held %v", st.Held)
			}
		})
	}
}

func TestBindingSource_Federation(t *testing.T) {
	if got := BindingSource(federationBinding(false, "a", "b")); got != "the federation package (2 trusted keys)" {
		t.Fatalf("source %q", got)
	}
}

// The pairs of a federation start again when its config is made again, in
// a new lineage: the package 1.6 of the fresh config says nothing of the
// 1.5 the region applied in the old one, and its 1.1 is not "below" it. A
// package of another lineage than the applied one is verified for the
// lineage the servers report and then only planned; the status names both
// lineages, and a sync a person asks for after that applies it, which makes
// its lineage the applied one.
func TestFederationRun_OtherLineage(t *testing.T) {
	key := newFedKey(t)
	applied := signedPackage(t, key, 1, 5, fedStackFiles("applied"), "")

	for name, fresh := range map[string]fedPackage{
		"a pair above the applied one": signedPackageIn(t, key, fedOtherLineage, 1, 6, fedStackFiles("fresh")),
		"a pair below the applied one": signedPackageIn(t, key, fedOtherLineage, 1, 1, fedStackFiles("fresh")),
	} {
		setup := func(t *testing.T, st *BindingStatus) (*fakeNorca, *config.GitOpsBinding, *MemoryStore, *Reconciler) {
			t.Helper()

			api := fedNorca(applied, fresh)
			api.lineage = fedOtherLineage
			b := federationBinding(false, key.publicPEM)
			b.Policy.Prune = true
			store := &MemoryStore{}

			if st == nil {
				st = appliedStatus(b, applied)
			}

			if err := store.Save(t.Context(), b, st); err != nil {
				t.Fatal(err)
			}

			return api, b, store, fedReconciler(t, api, b, store, nil)
		}

		// planned checks that the run of the package only planned it.
		planned := func(t *testing.T, api *fakeNorca, st *BindingStatus) {
			t.Helper()

			if n := api.count(applyCall); n != 0 {
				t.Fatalf("%d applies of a package of another lineage: %v", n, api.called())
			}

			if st.LastAppliedCommit != revisionOf(applied) || st.LastAppliedLineage != fedLineage || st.LastError != "" {
				t.Fatalf("status %+v; want %s of the lineage %s still applied", st, revisionOf(applied), fedLineage)
			}

			if st.OlderCommit != revisionOf(fresh) || !strings.Contains(st.Older, fedLineage) || !strings.Contains(st.Older, fedOtherLineage) ||
				!strings.Contains(st.Older, config.FederationSyncCommand) {
				t.Fatalf("older %q of %q; want both lineages and the command of %s", st.Older, st.OlderCommit, revisionOf(fresh))
			}
		}

		t.Run(name+" is only planned, and a sync applies it and takes its lineage", func(t *testing.T) {
			api, b, store, r := setup(t, nil)

			r.PollOnce(t.Context(), b.Name)
			planned(t, api, settledAt(t, r, store, b, PhaseOutOfSync))

			req := RunRequest{Sync: "s1"}
			ask(t, r, b, req)

			st := served(t, r, store, b, req)
			if api.count(applyCall) != 1 || st.LastAppliedCommit != revisionOf(fresh) || st.LastAppliedLineage != fedOtherLineage ||
				st.Older != "" || st.OlderCommit != "" || st.Phase != PhaseInSync {
				t.Fatalf("%d applies, status %+v; want the package applied by the sync and its lineage taken", api.count(applyCall), st)
			}
		})

		t.Run(name+" is not applied for a request made before it was shown", func(t *testing.T) {
			st := appliedStatus(federationBinding(false), applied)
			st.SyncRequestPending = "s0"
			api, b, store, r := setup(t, st)

			r.PollOnce(t.Context(), b.Name)
			planned(t, api, served(t, r, store, b, RunRequest{Sync: "s0"}))
		})
	}
}

// The statement of a package names the lineage of the config it was
// published in, and the run checks it against the lineage the servers of
// the region report, which is not signed: a package signed in another
// config, or by a statement without a lineage, is refused and nothing of it
// is sent, and so is every package while the servers report no lineage.
func TestFederationRun_StatementLineage(t *testing.T) {
	key := newFedKey(t)

	for name, tc := range map[string]struct {
		pkg      fedPackage
		reported string
		want     string
		fetched  bool
		awaited  bool
	}{
		"signed in another config": {
			pkg: signedPackage(t, key, 1, 2, fedStackFiles("a"), ""), reported: fedOtherLineage,
			want: "they name the lineage " + fedLineage, fetched: true,
		},
		"a statement without a lineage": {
			pkg:  signedPackageIn(t, key, "", 1, 2, fedStackFiles("a")),
			want: "none of them names a lineage", fetched: true,
		},
		"the servers report no lineage": {
			pkg: signedPackage(t, key, 1, 2, fedStackFiles("a"), ""), reported: "none",
			want: "not an id of 36 characters", awaited: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			api := fedNorca(tc.pkg)
			api.lineage = tc.reported
			b := federationBinding(false, key.publicPEM)

			_, err := federationRunner(api).Run(t.Context(), b, FetchOptionsFor(b), nil)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err %v; want one with %q", err, tc.want)
			}

			// A package that is refused is not waited for; a lineage the
			// servers do not report yet is.
			if errors.Is(err, ErrAwaited) != tc.awaited {
				t.Fatalf("err %v; awaited %t, want %t", err, !tc.awaited, tc.awaited)
			}

			sentNothing(t, api, tc.fetched)
		})
	}
}

// A status written before the lineage of the applied package was kept
// names none, so a run can't tell whether the package of the pointer is of
// the config the applied one was published in: a config made fresh over it
// has pairs below and, later, above the applied pair. No such package is
// applied by a run of its own, whatever its pair: it is verified and only
// planned, which records no lineage, and the sync of a person applies it
// and records its lineage. Only the applied package itself, found as the
// region runs it, gives the status its lineage without a person.
func TestFederationRun_StatusWithoutLineage(t *testing.T) {
	key := newFedKey(t)
	applied := signedPackage(t, key, 1, 5, fedStackFiles("applied"), "")

	setup := func(t *testing.T, pkgs ...fedPackage) (*fakeNorca, *config.GitOpsBinding, *MemoryStore, *Reconciler) {
		t.Helper()

		api := fedNorca(pkgs...)
		b := federationBinding(false, key.publicPEM)
		store := &MemoryStore{}

		legacy := appliedStatus(b, applied)
		legacy.LastAppliedLineage = ""

		if err := store.Save(t.Context(), b, legacy); err != nil {
			t.Fatal(err)
		}

		return api, b, store, fedReconciler(t, api, b, store, nil)
	}

	for name, next := range map[string]fedPackage{
		"a pair above the applied one": signedPackage(t, key, 1, 6, fedStackFiles("next"), ""),
		"a pair below the applied one": signedPackage(t, key, 1, 1, fedStackFiles("next"), ""),
	} {
		t.Run(name+" is only planned, and a sync applies it and records its lineage", func(t *testing.T) {
			api, b, store, r := setup(t, applied, next)

			r.PollOnce(t.Context(), b.Name)

			st := settledAt(t, r, store, b, PhaseOutOfSync)
			if n := api.count(applyCall); n != 0 {
				t.Fatalf("%d applies of a package whose config can't be told: %v", n, api.called())
			}

			if st.LastAppliedCommit != revisionOf(applied) || st.LastAppliedLineage != "" || st.LastError != "" {
				t.Fatalf("status %+v; want %s still applied and no lineage taken from a plan", st, revisionOf(applied))
			}

			if st.OlderCommit != revisionOf(next) || !strings.Contains(st.Older, "no lineage") || !strings.Contains(st.Older, fedLineage) ||
				!strings.Contains(st.Older, config.FederationSyncCommand) {
				t.Fatalf("older %q of %q; want the missing lineage, the lineage of the pointer and the command", st.Older, st.OlderCommit)
			}

			req := RunRequest{Sync: "s1"}
			ask(t, r, b, req)

			st = served(t, r, store, b, req)
			if api.count(applyCall) != 1 || st.LastAppliedCommit != revisionOf(next) || st.LastAppliedLineage != fedLineage ||
				st.Older != "" || st.Phase != PhaseInSync {
				t.Fatalf("%d applies, status %+v; want the package applied by the sync and its lineage recorded", api.count(applyCall), st)
			}
		})
	}

	t.Run("the applied package gives its lineage", func(t *testing.T) {
		_, b, store, r := setup(t, applied)

		// A poll starts no run of the applied package; a heal does.
		if err := r.ReconcileBinding(t.Context(), b.Name, triggerPoll, nil); err != nil {
			t.Fatal(err)
		}

		st := settledAt(t, r, store, b, PhaseInSync)
		if st.LastAppliedCommit != revisionOf(applied) || st.LastAppliedLineage != fedLineage || st.Older != "" {
			t.Fatalf("status %+v; want the lineage %s of the applied package", st, fedLineage)
		}
	})
}

// The status takes the lineage of a package that was applied, or found as
// the region runs it, and never that of a package a run only planned.
func TestBindingStatus_LineageOnlyOfAnAppliedPackage(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)

	const applied, next = "e1.v5-aaaaaaaaaaaa", "e1.v6-bbbbbbbbbbbb"

	for name, tc := range map[string]struct {
		res  Result
		want string
	}{
		"planned":             {Result{Outcome: OutcomePlanned, Commit: next, Lineage: fedOtherLineage}, ""},
		"planned as older":    {Result{Outcome: OutcomePlanned, Commit: next, Lineage: fedOtherLineage, Older: "older"}, ""},
		"the applied planned": {Result{Outcome: OutcomePlanned, Commit: applied, Lineage: fedOtherLineage}, ""},
		"in sync by a plan":   {Result{Outcome: OutcomeInSync, Commit: next, Lineage: fedOtherLineage}, ""},
		"recorded":            {Result{Outcome: OutcomeInSync, Commit: "e2.v5-aaaaaaaaaaaa", Recorded: true}, ""},
		"applied":             {Result{Outcome: OutcomeApplied, Commit: next, Lineage: fedLineage}, fedLineage},
		"as applied":          {Result{Outcome: OutcomeInSync, Commit: applied, AsApplied: true, Lineage: fedLineage}, fedLineage},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			st := &BindingStatus{LastAppliedCommit: applied, LastAppliedObject: "1.5-" + strings.Repeat("a", 64)}
			st.Succeeded(&tc.res, now)

			if st.LastAppliedLineage != tc.want {
				t.Fatalf("the status has the lineage %q after a run %+v, want %q", st.LastAppliedLineage, tc.res, tc.want)
			}
		})
	}
}

// What the status says of an older package stays through a run that failed
// before it read the pointer; a wait for a package is counted and dated
// until a run of the binding ends otherwise.
func TestBindingStatus_FailedKeepsOlderAndDatesTheWait(t *testing.T) {
	now := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)

	st := &BindingStatus{Older: "older", OlderCommit: "e2.v3-aaaaaaaaaaaa"}
	st.Failed("", errors.New("the token was refused"), 3, now)
	if st.Older != "older" || st.OlderCommit != "e2.v3-aaaaaaaaaaaa" {
		t.Fatalf("status %+v; want older kept by a run that read no pointer", st)
	}
	st.Failed("e2.v4-bbbbbbbbbbbb", errors.New("refused"), 3, now)
	if st.Older != "" || st.OlderCommit != "" {
		t.Fatalf("status %+v; want older cleared by a run of another package", st)
	}

	st = &BindingStatus{}
	awaited := fmt.Errorf("fetching: %w", ErrAwaited)
	st.Failed("e1.v2-aaaaaaaaaaaa", awaited, 3, now)
	st.Failed("e1.v2-aaaaaaaaaaaa", awaited, 3, now.Add(time.Minute))
	if st.Waits != 2 || !st.WaitSince.Equal(now) {
		t.Fatalf("status %+v; want 2 waits since %s", st, now)
	}
	if got := st.Waiting(); !strings.Contains(got, "2 runs") || !strings.Contains(got, "2026-12-13T10:00:00Z") {
		t.Fatalf("waiting %q", got)
	}
	st.Succeeded(&Result{Outcome: OutcomeInSync, Commit: "e1.v2-aaaaaaaaaaaa"}, now.Add(time.Hour))
	if st.Waits != 0 || !st.WaitSince.IsZero() || st.Waiting() != "" {
		t.Fatalf("status %+v; want no wait after a run that succeeded", st)
	}
}

// The revision of a pending sync: the pointer the status showed when it was
// taken; for one taken before any, the first pointer the status shows; for
// one of a status without the revision, the pointer that status shows. A
// prune-guarded request has no revision: it is for the object of a package
// whose plan the status showed, or for none.
func TestBindingStatus_RequestBoundWhereTheRevisionIsSeen(t *testing.T) {
	t.Parallel()

	req := RunRequest{Sync: "s1"}

	t.Run("taken before any pointer", func(t *testing.T) {
		st := &BindingStatus{}
		st.takeRequest(req, true)
		if asked, _ := st.boundRequest().forPackage("r2", "o2"); asked != req {
			t.Fatalf("asked %v for the first pointer; want %v", asked, req)
		}

		st.sees("r2", true)
		st.sees("r3", true)
		if st.LastSeenCommit != "r3" || st.SyncRequestCommit != "r2" {
			t.Fatalf("status %+v; want the sync bound to r2", st)
		}
		if asked, dropped := st.boundRequest().forPackage("r3", "o3"); asked.asks() || dropped != req {
			t.Fatalf("asked %v, dropped %v for r3; want all dropped", asked, dropped)
		}
	})

	t.Run("a status without the revision", func(t *testing.T) {
		both := RunRequest{Sync: "s1", PruneGuarded: "p1"}
		st := &BindingStatus{LastSeenCommit: "r2", SyncRequestPending: "s1", PruneGuardedRequestPending: "p1"}
		if asked, dropped := st.boundRequest().forPackage("r3", "o3"); asked.asks() || dropped != both {
			t.Fatalf("asked %v, dropped %v for r3; want all dropped", asked, dropped)
		}
		// The sync is for the pointer shown; the prune-guarded request is
		// for no package the status names.
		if asked, dropped := st.boundRequest().forPackage("r2", "o2"); asked != req || dropped != (RunRequest{PruneGuarded: "p1"}) {
			t.Fatalf("asked %v, dropped %v for r2; want the sync asked and the prune dropped", asked, dropped)
		}

		st.sees("r3", true)
		if st.SyncRequestCommit != "r2" || st.PruneGuardedRequestObject != "" {
			t.Fatalf("status %+v; want the sync bound to r2", st)
		}
	})

	t.Run("no binding of revisions", func(t *testing.T) {
		st := &BindingStatus{}
		st.takeRequest(RunRequest{Sync: "s1", PruneGuarded: "p1"}, false)
		st.sees("c1", false)
		if st.LastSeenCommit != "c1" || st.SyncRequestCommit != "" || st.PruneGuardedRequestPending != "p1" {
			t.Fatalf("status %+v; want the requests of a binding of a repository pending as they are", st)
		}
	})

	t.Run("the revision of a pointer and the object of a package", func(t *testing.T) {
		object := "1.2-sha256:47ae989adcb7ffff"
		for rev, want := range map[string]bool{
			"e1.v2-47ae989adcb7": true,
			"e2.v2-47ae989adcb7": true, // a promotion
			"e1.v3-47ae989adcb7": false,
			"e1.v2-0c1f6b2a9d11": false,
			"":                   false,
			"e1.v2-":             false,
		} {
			if got := revisionOfObject(rev, object); got != want {
				t.Fatalf("revisionOfObject(%q) = %v; want %v", rev, got, want)
			}
		}
		if revisionOfObject("e1.v2-47ae989adcb7", "") {
			t.Fatal("a revision is of no object")
		}
	})
}

// The wait reads the same wherever it is shown, with one run too.
func TestBindingStatus_WaitingWording(t *testing.T) {
	t.Parallel()

	since := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	for waits, want := range map[int]string{
		1: "1 run waited for the package since 2026-12-13T10:00:00Z",
		6: "6 runs waited for the package since 2026-12-13T10:00:00Z",
	} {
		if got := (&BindingStatus{Waits: waits, WaitSince: since}).Waiting(); got != want {
			t.Fatalf("Waiting() = %q; want %q", got, want)
		}
	}
}
