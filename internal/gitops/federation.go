// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// A federation binding applies the configuration package of the federation
// of regions. The origin publishes the packages, signed for their pair
// (epoch and version); the servers of each region mirror them, and the
// pointer of their region names the one the federation runs. A poll reads
// the pointer only (federationHead). A run fetches the package the pointer
// names, has it verified against the trusted keys of the binding
// (FederationVerifier), and has the servers apply its stack as a federation
// run of their own region, with the values file of that region. The
// revision of the binding is the pair of the pointer and the start of the
// digest of the package: e<epoch>.v<version>-<12 hex digits>.
//
// Two pairs order the packages. The pair of the pointer is not signed: a
// pointer that is not above the applied one is refused
// (checkFederationOrder). The pair the package was published as, the one of
// its object, is the signed one: a package published as a pair that is not
// above the pair of the applied package is never applied by a run of its own
// (olderFederationPackage), whatever its pointer says.
//
// The pairs order the packages of one config only. A config made fresh
// starts its pairs again at 1.1, so the statement a package is signed with
// also names the lineage, the id of the config it was published in. The
// servers of the region report the lineage of their config
// (federationCurrent.Lineage), the package must be signed for it, and the
// binding keeps the lineage of the package it applied
// (BindingStatus.LastAppliedLineage): a package of another lineage is never
// applied by a run of its own either (otherFederationLineage), as the pairs
// say nothing of it. The status takes the lineage of a package that was
// applied, never of one that was only planned.

const (
	federationCurrentPath = "/v1/federation/current"
	federationPackagePath = "/v1/federation/package/"

	// federationStack is the stack of a federation run, in norca-system.
	federationStack = "federation"

	// federationRegionsDir holds the values file of each region at the root
	// of a package's stack: regions/<region>.vars.hcl. A region without one
	// runs the stack without values.
	federationRegionsDir   = "regions/"
	federationValuesSuffix = ".vars.hcl"

	// digestPrefix starts the digest of a package; the revision takes
	// revisionHexDigits hex digits after it.
	digestPrefix      = "sha256:"
	revisionHexDigits = 12
)

var (
	// federationDigestRe is the digest of a package: sha256 and 64 lowercase
	// hex digits.
	federationDigestRe = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	// federationRevisionRe is a revision of a federation binding, its epoch
	// and version without leading zeros.
	federationRevisionRe = regexp.MustCompile(`^e(0|[1-9][0-9]*)\.v(0|[1-9][0-9]*)-[0-9a-f]{12}$`)
	// federationLineageRe is the lineage of a config, as the servers make
	// one: the 36 characters of a UUID.
	federationLineageRe = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
)

// FederationVerifier checks the envelope of a package of the federation
// before anything of it is used, and returns the files of its stack by their
// paths: a signature by one of trustedKeys (PEM public keys) must sign digest
// for the module federation, the version "<epoch>.<version>" and the
// lineage, and the stack of the envelope, at the root of its files, must
// have that digest.
// norca-gitops sets it (fedverify.Verify), as only it runs federation
// bindings: the verification needs Rigger, which the norca-deployer binary
// does not carry.
type FederationVerifier func(ctx context.Context, envelope []byte, epoch, version uint64, digest, lineage string, trustedKeys []string) (map[string][]byte, error)

// federationPointer names the package the federation runs, as GET
// /v1/federation/current answers it. The pointer is trusted transport: only
// the servers of the origin write it, and a region mirrors it. What protects
// the content is the signature of the package, made for the pair the package
// was published as: the pair of its object. A promotion of a new origin
// writes the pointer again at a raised epoch over the same object (pointer
// 3.5, object 1.5-<digest>), so the pair of the pointer orders the runs and
// names the revision, and the pair of the object is the one the signature
// is checked for.
type federationPointer struct {
	Epoch   uint64 `json:"epoch"`
	Version uint64 `json:"version"`
	// Digest is "sha256:" and 64 lowercase hex digits.
	Digest string `json:"digest"`
	// Object is the name of the package object, "<epoch>.<version>-<digest>".
	Object string `json:"object"`
}

// federationCurrent is the part of GET /v1/federation/current a binding
// reads: the region of the servers, the pointer (nil when there is none or
// it does not validate), the lineage of the servers' copy of the config and
// the warnings. The lineage is not signed here: the statement of the
// package must name it (FederationVerifier), and the binding compares it
// with the lineage of the package it applied.
type federationCurrent struct {
	Region   string
	Pointer  *federationPointer
	Lineage  string
	Warnings []string
}

// check checks a pointer as the servers validate one: a pair of at least
// 1.1, a sha256 digest, and an object "<epoch>.<version>-<digest>" of the
// pointer's version and digest whose epoch is at most the pointer's (a
// promotion raises the pointer's epoch only).
func (p *federationPointer) check() error {
	if p.Epoch < 1 || p.Version < 1 {
		return fmt.Errorf("the pointer of the federation names the pair %d.%d: an epoch and a version start at 1", p.Epoch, p.Version)
	}

	if !federationDigestRe.MatchString(p.Digest) {
		return fmt.Errorf("the pointer of the federation names the digest %q, not sha256 and 64 lowercase hex digits", p.Digest)
	}

	epoch, version, digest, ok := parseFederationObject(p.Object)
	if !ok || version != p.Version || digest != p.Digest || epoch < 1 || epoch > p.Epoch {
		return fmt.Errorf("the pointer %d.%d of the federation names the object %q, not a package of version %d, of the digest %s, at an epoch of at most %d",
			p.Epoch, p.Version, p.Object, p.Version, p.Digest, p.Epoch)
	}

	return nil
}

// objectEpoch is the epoch of the object of a checked pointer: the epoch the
// package was published, and signed, at.
func (p *federationPointer) objectEpoch() uint64 {
	epoch, _, _, _ := parseFederationObject(p.Object)
	return epoch
}

// parseFederationObject splits an object name "<epoch>.<version>-<digest>"
// at the first dash; the epoch and the version have no leading zeros.
func parseFederationObject(name string) (epoch, version uint64, digest string, ok bool) {
	pair, digest, found := strings.Cut(name, "-")
	e, v, dot := strings.Cut(pair, ".")
	if !found || !dot {
		return 0, 0, "", false
	}

	epoch, eok := canonicalUint(e)
	version, vok := canonicalUint(v)

	return epoch, version, digest, eok && vok
}

// canonicalUint parses a decimal number written without sign or leading
// zero.
func canonicalUint(s string) (uint64, bool) {
	n, err := strconv.ParseUint(s, 10, 64)
	return n, err == nil && strconv.FormatUint(n, 10) == s
}

// revision is the revision of a binding that applies the package.
func (p *federationPointer) revision() string {
	return fmt.Sprintf("e%d.v%d-%s", p.Epoch, p.Version, strings.TrimPrefix(p.Digest, digestPrefix)[:revisionHexDigits])
}

// ParseFederationRevision returns the pair of a revision of a federation
// binding, e<epoch>.v<version>-<12 hex digits>; ok is false for any other
// text.
func ParseFederationRevision(rev string) (epoch, version uint64, ok bool) {
	m := federationRevisionRe.FindStringSubmatch(rev)
	if m == nil {
		return 0, 0, false
	}

	epoch, err := strconv.ParseUint(m[1], 10, 64)
	if err != nil {
		return 0, 0, false
	}

	version, err = strconv.ParseUint(m[2], 10, 64)
	if err != nil {
		return 0, 0, false
	}

	return epoch, version, true
}

// readFederationCurrent reads the pointer of the region of the servers the
// client asks, and their region; a region without a valid pointer has no
// package to run. The lineage the servers report is not checked here
// (checkLineage).
func readFederationCurrent(ctx context.Context, client APIClient) (*federationCurrent, error) {
	var cur federationCurrent
	if err := getAPI(ctx, client, federationCurrentPath, &cur); err != nil {
		return nil, fmt.Errorf("reading the pointer of the federation: %w", err)
	}

	// The region names the values file of the package.
	if cur.Region == "" || cur.Region == "." || cur.Region == ".." || strings.ContainsAny(cur.Region, `/\`) {
		return nil, fmt.Errorf("reading the pointer of the federation: the servers name the region %q", cur.Region)
	}

	if cur.Pointer == nil {
		why := ""
		if len(cur.Warnings) > 0 {
			why = " (" + strings.Join(cur.Warnings, "; ") + ")"
		}

		return nil, fmt.Errorf("the federation has no package to run in region %s: no valid pointer%s", cur.Region, why)
	}

	if err := cur.Pointer.check(); err != nil {
		return nil, err
	}

	return &cur, nil
}

// checkLineage tells a run that the lineage the servers report of their
// config is none. A pointer in such a config is one no package can be
// checked for. The servers give a config its lineage before its first
// version, and the origin writes a lineage key that holds another value
// again on its next pass: the run waits for it (ErrAwaited), as for a
// package the region does not hold yet. What the servers report in its
// place is quoted clipped.
func (c *federationCurrent) checkLineage() error {
	if federationLineageRe.MatchString(c.Lineage) {
		return nil
	}

	return fmt.Errorf("the lineage of the config of the federation, which the origin writes by itself, "+
		"is not there yet (the servers of region %s name %.40q, not an id of 36 characters), "+
		"and the package of the pointer can't be checked without it: %w", c.Region, c.Lineage, ErrAwaited)
}

// federationHead is what a poll of a federation binding sees: the revision
// of the package the pointer of the servers' region names. The poll does
// not look at the lineage: the run of the pointer does, and waits for it
// (checkLineage).
func (r *Reconciler) federationHead(ctx context.Context, client APIClient, b *config.GitOpsBinding) (string, error) {
	cur, err := readFederationCurrent(ctx, client)
	if err != nil {
		return "", fmt.Errorf("gitops binding %s: %w", b.Name, err)
	}

	return cur.Pointer.revision(), nil
}

// runFederation is a run of a federation binding. It reads the pointer of
// the servers' region, refuses a package whose pair is not above the one the
// binding applied (Runner.Applied) unless it is that package. The package
// the binding applied, under the raised epoch of a promotion, is only
// recorded (Result.Recorded), without a read of it. Any other package it
// fetches, waiting for one the servers do not hold yet (ErrAwaited), and has
// verified (Runner.Federation) for the pair of its object and the lineage
// the servers report. A package published as a pair that is not above the
// one of the applied package is then only planned (Result.Older), unless a
// person asked to apply that revision (Runner.OlderAllowed). So is a package
// of another lineage than the applied one (Runner.AppliedLineage): its pair
// is not compared, nothing of it is recorded without a read, and the sync
// of a person applies it and makes its lineage the applied one. Any other the servers plan and apply, as
// the policy says, as a federation run (a run that applies and finds nothing
// to do makes the package the applied one, Result.AsApplied): the stack federation of
// norca-system, in their region, with the values file of that region and
// the package object it applies. A signature vouches for the stack, so the
// servers are not asked how they evaluate it.
func (r *Runner) runFederation(ctx context.Context, b *config.GitOpsBinding, opts *FetchOptions) (*Result, error) {
	if r.Federation == nil {
		return nil, fmt.Errorf("gitops binding %s: a federation binding is run by norca-gitops, which verifies its packages", b.Name)
	}

	cur, err := readFederationCurrent(ctx, r.Client)
	if err != nil {
		return nil, fmt.Errorf("gitops binding %s: %w", b.Name, err)
	}

	p := cur.Pointer
	rev := p.revision()
	what := fmt.Sprintf("the package %d.%d of the federation", p.Epoch, p.Version)
	details := fmt.Sprintf("region %s runs %s (%s)", cur.Region, what, p.Digest)

	if opts.CommitSHA != "" && opts.CommitSHA != rev {
		details += "; the pointer named " + opts.CommitSHA + " when the run was started"
	}

	r.report(Event{Phase: PhaseFetch, Commit: rev, Details: details})

	if err := cur.checkLineage(); err != nil {
		return nil, fmt.Errorf("gitops binding %s: %w", b.Name, err)
	}

	// The pairs of another lineage say nothing of the applied package: a
	// config made fresh starts them again. Its package is neither refused
	// for its pair nor taken for the applied one; it is read and verified,
	// and then only planned.
	older := otherFederationLineage(p, rev, cur, r.Applied, r.AppliedDigest, r.AppliedObject, r.AppliedLineage)
	if older == "" {
		if err := checkFederationOrder(rev, p, r.Applied); err != nil {
			return nil, fmt.Errorf("gitops binding %s: %w", b.Name, err)
		}

		// A promotion wrote the pointer again over the package the region
		// applied: its new pair is recorded, and nothing is fetched or sent.
		// The package was verified when it was applied, and after a move of
		// the origin the pointer reaches a region before the package does.
		if promotedFederationPackage(p, rev, r.Applied, r.AppliedDigest, r.AppliedObject) {
			r.report(Event{Phase: PhasePlan, Commit: rev,
				Details: fmt.Sprintf("%s is the package applied as %s: its pair is recorded, nothing is applied", what, r.Applied)})

			return &Result{Outcome: OutcomeInSync, Stack: federationStack, Commit: rev, Recorded: true, Digest: p.Digest, Object: p.Object}, nil
		}

		// The package may be older than the applied one though its pointer
		// is above: the pair it was published as decides.
		older = olderFederationPackage(p, rev, r.Applied, r.AppliedDigest, r.AppliedObject)
	}

	// The pointer of a region can come before the package, which the
	// servers mirror on their own: they then answer that they have no such
	// package, or that their streams cannot be used now. The run waits for
	// it (ErrAwaited). Any other failure of the read is a failure of the run.
	envelope, err := fetchFederationPackage(ctx, r.Client, p.Object)
	if awaitedFederationPackage(err) {
		return nil, fmt.Errorf("gitops binding %s: fetching %s, which the servers of region %s do not serve yet: %w: %w", b.Name, what, cur.Region, ErrAwaited, err)
	}

	if err != nil {
		return nil, fmt.Errorf("gitops binding %s: fetching %s: %w", b.Name, what, err)
	}

	// The signature is made for the pair the package was published as, that
	// of its object; a promotion may have raised the pointer's epoch since.
	objectEpoch := p.objectEpoch()

	// And for the lineage of the config the servers of the region hold:
	// what they report is not signed, the statement is.
	files, err := r.Federation(ctx, envelope, objectEpoch, p.Version, p.Digest, cur.Lineage, b.Federation.TrustedKeys)
	if err != nil {
		return nil, fmt.Errorf("gitops binding %s: %s is refused: %w", b.Name, what, err)
	}

	r.report(Event{Phase: PhaseVerify, Commit: rev,
		Details: fmt.Sprintf("%s is signed by a trusted key for its pair %d.%d of the lineage %s and has the digest of the pointer",
			what, objectEpoch, p.Version, cur.Lineage)})

	// The requests of a person count for the package they were asked for:
	// the pointer may name another one by now.
	pruneGuarded, olderAllowed := r.PruneGuarded, r.OlderAllowed
	if r.Request != nil {
		asked, dropped := r.Request.forPackage(rev, p.Object)
		if dropped.asks() {
			r.report(Event{Phase: "TRIGGER", Commit: rev,
				Details: dropped.String() + " was asked for another package than " + rev + ": this run neither applies nor prunes for it"})
		}

		b = federationMode(b, r.Applied, asked, func(phase, details string, _ error) {
			r.report(Event{Phase: phase, Commit: rev, Details: details})
		})

		pruneGuarded = asked.PruneGuarded != ""
		if r.Request.allowsOlder(rev) {
			olderAllowed = rev
		}
	}

	switch {
	case older == "":
	case rev == olderAllowed:
		// With the apply the lineage of the package becomes the applied one.
		r.report(Event{Phase: PhasePlan, Commit: rev, Details: older + ": a person asked to apply it after the status showed it"})

		older = ""
	default:
		older += ": it is not applied by itself, the run only plans it; " + config.FederationSyncCommand + " applies it"
		b = b.WithMode(config.GitOpsModePlanOnly)

		r.report(Event{Phase: PhasePlan, Commit: rev, Details: older})
	}

	if err := r.syncRegistries(ctx, b); err != nil {
		return nil, fmt.Errorf("gitops binding %s: %w", b.Name, err)
	}

	res, err := r.syncAndTest(ctx, b, &StackRun{
		Binding:          b.Name,
		Sensitive:        b.SecretValues,
		Namespace:        b.Namespace,
		Region:           cur.Region,
		Files:            files,
		ValuesFile:       string(files[federationRegionsDir+cur.Region+federationValuesSuffix]),
		Adopt:            r.Adopt || b.Federation.Adopt,
		Prune:            b.Prune(),
		PlanOnly:         b.PlanOnly(),
		Commit:           rev,
		Federation:       true,
		PruneGuarded:     pruneGuarded,
		FederationObject: p.Object,
	})
	if res != nil {
		res.Digest, res.Object, res.Older, res.Lineage = p.Digest, p.Object, older, cur.Lineage
		// Nothing to do in a run that would have applied: the region runs
		// this package, also when the plan shows only what it holds, which
		// is all an apply leaves of it too.
		res.AsApplied = res.Outcome == OutcomeInSync && !b.PlanOnly()
	}

	return res, err
}

// federationMode is the binding as a federation run runs it. A binding that
// applied no package yet only plans, whatever its policy says: the plan
// shows what the package would take over (BindingStatus.TakesOver) before
// anything of the region changes, and a person applies it with gitops sync.
// A run a person asked to apply (req, the requests that count for the
// package of the run) applies, also while the policy only plans. Every other
// run follows the policy.
func federationMode(b *config.GitOpsBinding, applied string, req RunRequest, log func(phase, details string, err error)) *config.GitOpsBinding {
	asked := req.asks()

	switch {
	case asked && b.PlanOnly():
		log("TRIGGER", "A person asked to apply the package ("+config.FederationSyncCommand+"), though the policy of the binding only plans", nil)
		return b.WithMode(config.GitOpsModeApply)
	case !asked && applied == "" && !b.PlanOnly():
		log("TRIGGER", "The binding applied no package yet: its first run only plans, and "+config.FederationSyncCommand+" applies it", nil)
		return b.WithMode(config.GitOpsModePlanOnly)
	}

	return b
}

// checkFederationOrder refuses the package of the pointer p, of the revision
// rev, unless its pair is above the pair of the applied revision, or it is
// the applied package: a package of a lower pair, or another package of the
// same pair, would set the region back. A binding that applied nothing, or
// whose applied revision is not one of a package, has no pair to compare.
func checkFederationOrder(rev string, p *federationPointer, applied string) error {
	epoch, version, ok := ParseFederationRevision(applied)
	if !ok || rev == applied {
		return nil
	}

	if p.Epoch > epoch || (p.Epoch == epoch && p.Version > version) {
		return nil
	}

	return fmt.Errorf("the package %d.%d of the pointer (%s) is not greater than the applied pair %d.%d (%s): it is not applied",
		p.Epoch, p.Version, rev, epoch, version, applied)
}

// otherFederationLineage says, when the config the servers of the region
// hold (cur) is of another lineage than the package the binding applied
// (appliedLineage), which the two lineages are: the config of the federation
// was made again, its pairs start again, and the package of its pointer p,
// of the revision rev, is not one the applied package can be compared with.
// It returns "" for the same lineage and for a binding that applied
// nothing.
//
// A status that knows no lineage of the applied package (one written before
// it was kept) can't tell either: a config made fresh over the applied one
// has pairs below the applied pair and, later, above it, and nothing else
// the status holds says which config a pair is of. So it says that the
// lineage is not known for every package but the applied one itself (the
// same revision), which is the only one a run then applies or finds applied
// by itself, and whose lineage the status takes. Any other is only planned
// until a person syncs it, as a package of another lineage is.
func otherFederationLineage(p *federationPointer, rev string, cur *federationCurrent, applied, appliedDigest, appliedObject, appliedLineage string) string {
	if applied == "" || cur.Lineage == appliedLineage {
		return ""
	}

	if appliedLineage == "" {
		if rev == applied || promotedFederationPackage(p, rev, applied, appliedDigest, appliedObject) {
			return ""
		}

		return fmt.Sprintf("the package of the pointer %d.%d (%s) is of the lineage %s, the config of the federation the servers of region %s hold, "+
			"and the status has no lineage of the applied package (%s), so it can't be told whether the config was made again since",
			p.Epoch, p.Version, rev, cur.Lineage, cur.Region, applied)
	}

	return fmt.Sprintf("the package of the pointer %d.%d (%s) is of the lineage %s, the config of the federation the servers of region %s hold, "+
		"and the applied package (%s) is of the lineage %s: the config was made again, and its pairs do not order the two",
		p.Epoch, p.Version, rev, cur.Lineage, cur.Region, applied, appliedLineage)
}

// promotedFederationPackage reports whether the pointer p, of the revision
// rev, names the applied package (the revision applied, whose object is
// appliedObject and whose whole digest is appliedDigest) at the epoch a
// promotion raised: the same object under a higher epoch. A status without
// the object (one written before it was kept) is compared by the whole
// digest and the version; one without the whole digest either says nothing,
// and the package is applied again.
func promotedFederationPackage(p *federationPointer, rev, applied, appliedDigest, appliedObject string) bool {
	epoch, version, ok := ParseFederationRevision(applied)
	if !ok || rev == applied || p.Version != version || p.Epoch <= epoch {
		return false
	}

	if appliedObject != "" {
		return p.Object == appliedObject
	}

	return appliedDigest != "" && p.Digest == appliedDigest
}

// olderFederationPackage says, when the package of the pointer p, of the
// revision rev, was published as a pair that is not above the pair the
// applied package was published as (the pair of appliedObject), which the
// two pairs are: such a package would set the region back, and a pointer
// alone, which nothing signs, does not make it newer. It returns "" for the
// applied package itself, for a package published above it, and for a
// binding that applied nothing. A status without the object of the applied
// package (one written before it was kept) is compared by the pair of the
// applied revision, which is at or above the pair of its object: a package
// published below that one is older, and so is another package published as
// that very pair (its digest is not appliedDigest). Only a status that has
// no digest either cannot tell such a package from the applied one, and
// lets it pass.
func olderFederationPackage(p *federationPointer, rev, applied, appliedDigest, appliedObject string) string {
	if rev == applied || p.Object == appliedObject {
		return ""
	}

	epoch, version, _, known := parseFederationObject(appliedObject)
	if !known {
		if epoch, version, known = ParseFederationRevision(applied); !known {
			return ""
		}
	}

	objectEpoch := p.objectEpoch()

	above := objectEpoch > epoch || (objectEpoch == epoch && p.Version > version)
	// A status without the object and the digest of the applied package
	// knows only its pair: a package published as that pair may be it.
	unknown := appliedObject == "" && (appliedDigest == "" || appliedDigest == p.Digest)
	if above || (unknown && objectEpoch == epoch && p.Version == version) {
		return ""
	}

	return fmt.Sprintf("the package of the pointer %d.%d (%s) was published as %d.%d, which is not above %d.%d, the pair the applied package (%s) was published as",
		p.Epoch, p.Version, rev, objectEpoch, p.Version, epoch, version, applied)
}

// awaitedFederationPackage reports whether a failed read of a package may
// pass by itself: the servers have no such package yet (404), or they or
// their streams could not be reached (a failure IsTransient names, such as
// 503). A read they refuse (403, 400) and an answer without a package are
// not: the same read fails again.
func awaitedFederationPackage(err error) bool {
	if err == nil {
		return false
	}

	if e, ok := errors.AsType[*apiError](err); ok && e.Status == http.StatusNotFound {
		return true
	}

	return IsTransient(err)
}

// fetchFederationPackage reads the envelope of a package object from the
// servers.
func fetchFederationPackage(ctx context.Context, client APIClient, object string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()

	status, body, err := client.API(ctx, http.MethodGet, federationPackagePath+url.PathEscape(object), nil)
	if err != nil {
		return nil, err
	}

	if status != http.StatusOK {
		return nil, &apiError{Status: status, Body: body}
	}

	if body == "" {
		return nil, errors.New("the servers answered an empty package")
	}

	return []byte(body), nil
}
