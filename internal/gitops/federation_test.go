// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"crypto/ecdsa"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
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

// envelopeOf packs the archive and a signature by key of digest for the
// version signedFor ("" for the pair) as the package epoch.version of
// digest.
func envelopeOf(t *testing.T, key fedKey, epoch, version uint64, digest string, archive []byte, signedFor string) fedPackage {
	t.Helper()

	pair := fmt.Sprintf("%d.%d", epoch, version)
	if signedFor == "" {
		signedFor = pair
	}

	sig, err := sign.Sign(key.key, digest, "federation", signedFor)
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
				LastSeenCommit: revisionOf(applied), LastAppliedCommit: revisionOf(applied), LastGoodCommit: revisionOf(applied)}); err != nil {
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
		LastAppliedCommit: revisionOf(before), LastGoodCommit: revisionOf(before)}); err != nil {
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
		// Verified, and nothing sent.
		if n := api.count("GET /v1/federation/package/"); n != 1 {
			t.Fatalf("the package was fetched %d times", n)
		}
		sentNothing(t, api, true)
		waitIdle(t, r, b.Name)

		// The next poll finds the new revision recorded.
		r.PollOnce(t.Context(), b.Name)
		waitIdle(t, r, b.Name)
		if n := api.count("GET /v1/federation/package/"); n != 1 {
			t.Fatalf("the package was fetched %d times after the second poll", n)
		}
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
	}{
		{"the same digest and version at a raised epoch", revisionOf(pkg), pkg.pointer.Digest, true},
		{"the same 12 hex digits of another digest", revisionOf(pkg), sameHead, false},
		{"the same digest at another version", fmt.Sprintf("e1.v4-%s", hex[:12]), pkg.pointer.Digest, false},
		{"a status without the whole digest", revisionOf(pkg), "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := fedNorca(promoted)
			b := federationBinding(false, key.publicPEM)
			runner := federationRunner(api)
			runner.Applied, runner.AppliedDigest = tc.applied, tc.appliedDigest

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
				sentNothing(t, api, true)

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
		runner.Applied = revisionOf(promoted)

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

// A release whose plan changes nothing but what it holds, for the reasons it
// holds it, is no change of a federation run without PruneGuarded: the run is
// in sync, applies nothing, and names what is held. A plan that holds a new
// resource, or a run with PruneGuarded, applies.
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
			outcome: OutcomeApplied, held: []string{held}},
		{name: "a new hold", action: "upgrade", members: map[string]any{"changes": []any{heldDelete}},
			outcome: OutcomeApplied, held: []string{held}},
		{name: "a hold and a change", action: "upgrade", members: map[string]any{"held": []string{held}, "holding": true,
			"changes": []any{heldDelete, map[string]any{"kind": "variable", "namespace": "norca-system", "name": "v", "action": "update"}}},
			outcome: OutcomeApplied, held: []string{held}},
		{name: "a hold and a drift to heal", action: "upgrade", members: map[string]any{"changes": []any{heldDelete}, "held": []string{held}, "holding": true,
			"drift": []any{map[string]any{"kind": "job", "name": "web", "detail": "modified"}}},
			outcome: OutcomeApplied, held: []string{held}},
		{name: "a hold for another reason", action: "upgrade", members: map[string]any{"changes": []any{heldDelete}, "held": []string{"namespace/team: node pool"}, "holding": true},
			outcome: OutcomeApplied, held: []string{held}},
		{name: "prune-guarded", action: "upgrade", pruneGuarded: true,
			members: map[string]any{"changes": []any{map[string]any{"kind": "namespace", "name": "team", "action": "delete"}}, "held": []string{held}, "holding": true},
			outcome: OutcomeApplied},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := fedNorca(pkg)
			api.plans = []fakeAnswer{fedPlanAnswer(t, tc.action, tc.members)}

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

func TestBindingSource_Federation(t *testing.T) {
	if got := BindingSource(federationBinding(false, "a", "b")); got != "the federation package (2 trusted keys)" {
		t.Fatalf("source %q", got)
	}
}
