// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/bacanoo-io/norca/norca/api/mtls/linkca"

	"github.com/bacanoo-io/norca-deployer/internal/crypto"
	"github.com/bacanoo-io/norca-deployer/internal/gitops"
	"github.com/bacanoo-io/norca-deployer/internal/state"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// The link CA API of the servers (operator read for the status, operator
// write for a request and an install).
const (
	linkCAStatusPath  = "/v1/mtls/link-ca/status"
	linkCARequestPath = "/v1/mtls/link-ca/request"
	linkCAInstallPath = "/v1/mtls/link-ca"
	linkCATrustPath   = "/v1/mtls/link-ca/trust"
)

// linkIntermediateYears is the lifetime of a link intermediate as linkca
// signs it (two years, cut at the end of the root). The status gives the
// start and the end of the installed intermediate; a server that gives no
// start (an older one) has the lifetime counted back from the end with it.
const linkIntermediateYears = 2

// Why the step installs an intermediate (LinkCAResult.Reason).
const (
	linkReasonFirst    = "the region had none"
	linkReasonPending  = "a request was pending"
	linkReasonExpired  = "the installed one had expired"
	linkReasonLifetime = "less than a third of the lifetime of the installed one was left"
	linkReasonSwitch   = "the region switches to the next link root"
	linkReasonReplace  = "a one-step rotation replaced the link root of the region"
)

// LinkCAOptions are the options of EnsureLinkCA.
type LinkCAOptions struct {
	// MayCreateRoot lets the step create the link root of AUTO_GENERATE
	// when ca_dir holds none and the region has no intermediate, and
	// encrypt a root key it finds in the clear once a master key is
	// available: apply. gitops run and gitops daemon never write the root.
	MayCreateRoot bool
	// ReportOnly has the step check and report only: it requests, signs
	// and installs nothing, and says when an intermediate is due (gitops
	// run in plan-only mode). It never creates or rewrites the root either, and it
	// leaves ca_dir alone in every case.
	ReportOnly bool
	// Plan, with ReportOnly, has the step stop where an apply does: it reads the
	// root key too. A switch of the root that an earlier run began is the error
	// errUnfinishedSwitch then, and a replacement errUnfinishedReplacement.
	Plan bool
	// Now is the time the step signs at; zero is time.Now.
	Now time.Time
	// Vault is the master key of the deployer: a new root key is written
	// encrypted with it, and an encrypted one is read with it. Without one
	// a new key is written in the clear.
	Vault *crypto.Vault
}

// LinkCAResult is what EnsureLinkCA found and did. The zero value is the
// result of a plan without security.region_links.
type LinkCAResult struct {
	// Region and TrustDomain are the region of the plan and its link
	// trust domain (<lowered region>.link).
	Region      string
	TrustDomain string
	// RootCert and RootKey are the files of the link root, RootFingerprint
	// the SHA-256 fingerprint of its certificate.
	RootCert        string
	RootKey         string
	RootFingerprint string
	// RootCreated reports that the step created the root.
	RootCreated bool
	// KeysEncrypted are the files of root keys that the step found in the
	// clear and encrypted, KeysInTheClear those of ca_dir that stay in the
	// clear: the key of the root, and that of the next root.
	KeysEncrypted, KeysInTheClear []string
	// Installed reports that the step installed a new intermediate, and
	// Reason why. Due is the reason of an intermediate that is due but was
	// not installed (LinkCAOptions.ReportOnly).
	Installed bool
	Reason    string
	Due       string
	// NotAfter is the end of the intermediate the region has now; zero
	// when it has none.
	NotAfter time.Time
	// Warning is about the end of a link root that the deployer does not
	// rotate: one whose files security.region_links.ca names.
	Warning string

	// Rotation lists the steps of a rotation of the link root that the
	// step did, RotationDue those it would do (LinkCAOptions.ReportOnly).
	// CADirChanged reports that it wrote ca_dir, which the operator
	// commits for the plans of the other regions. TrustWarning is about a
	// next root of the region that ca_dir does not hold.
	Rotation     []string
	RotationDue  []string
	CADirChanged bool
	TrustWarning string
	// NextRootWaits is why the step made no next root although one is due: it cannot read
	// the key of the root, which is encrypted, so it could not encrypt the one of the next
	// root with the same master key.
	NextRootWaits string
	// SwitchWaits is why ca_dir or the region stays with its root although the switch to the
	// next one is due: the step cannot read the key of the next root, and could sign nothing
	// with it. It says how long the present root is good.
	SwitchWaits string
}

// Changed reports whether the step created or rewrote the root, installed
// an intermediate or did a step of a rotation.
func (r LinkCAResult) Changed() bool {
	return r.RootCreated || len(r.KeysEncrypted) > 0 || r.Installed || len(r.Rotation) > 0
}

// String says what the step did and what the region has, on one line, and
// the warnings on lines of their own.
func (r LinkCAResult) String() string {
	if r.Region == "" {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "[OK] Link CA of region %s (%s): ", r.Region, r.TrustDomain)
	if r.RootCreated {
		fmt.Fprintf(&b, "link root created (%s, SHA-256 fingerprint %s); ", r.RootCert, r.RootFingerprint)
	}
	for _, path := range r.KeysEncrypted {
		fmt.Fprintf(&b, "link root key %s encrypted with the master key; ", path)
	}
	until := r.NotAfter.UTC().Format(time.DateOnly)
	switch {
	case r.Installed:
		fmt.Fprintf(&b, "intermediate installed (%s), valid until %s", r.Reason, until)
	case r.Due != "" && r.NotAfter.IsZero():
		fmt.Fprintf(&b, "an intermediate is due (%s); plan-only, nothing installed", r.Due)
	case r.Due != "":
		fmt.Fprintf(&b, "a new intermediate is due (%s); plan-only, nothing installed: the installed one is valid until %s", r.Due, until)
	default:
		fmt.Fprintf(&b, "the intermediate is valid until %s", until)
	}
	for _, step := range r.Rotation {
		fmt.Fprintf(&b, "\n[OK] Link root rotation: %s", step)
	}
	for _, step := range r.RotationDue {
		fmt.Fprintf(&b, "\n[DUE] Link root rotation: %s; plan-only, nothing done", step)
	}
	if w := r.Warnings(); w != "" {
		b.WriteString("\n" + w)
	}
	return b.String()
}

// Warnings returns the warnings of the result, one [WARN] line each: a root
// key the step encrypted in place, a root key in the clear, a next root that
// waits for the master key, the end of a root the deployer does not rotate, a
// ca_dir that a rotation changed and a next root that ca_dir does not hold.
// Empty without one.
func (r LinkCAResult) Warnings() string {
	lines := r.steadyWarnings()
	if r.CADirChanged {
		lines = append(lines, fmt.Sprintf("[WARN] The link root rotation changed %s: commit it, so that the plans of every "+
			"region use the same link roots", filepath.Dir(r.RootCert)))
	}
	return strings.Join(lines, "\n")
}

// SteadyWarnings returns the warnings that stay from one run to the next
// while nothing changes: Warnings without the one about a ca_dir that this
// run changed, which goes with the change.
func (r LinkCAResult) SteadyWarnings() string {
	return strings.Join(r.steadyWarnings(), "\n")
}

func (r LinkCAResult) steadyWarnings() []string {
	var lines []string
	for _, path := range r.KeysEncrypted {
		// The plans of the other regions read the same key: a run of one of
		// them without this master key fails from now on.
		lines = append(lines, fmt.Sprintf("[WARN] The link root key %s is now encrypted with the master key of this run: "+
			"every other plan that shares %s needs this same master key from now on", path, filepath.Dir(path)))
	}
	for _, path := range r.KeysInTheClear {
		lines = append(lines, fmt.Sprintf("[WARN] The link root key is stored UNENCRYPTED in %s "+
			"(the next apply with a master key encrypts it; 'secret create-key' creates one)", path))
	}
	if r.NextRootWaits != "" {
		lines = append(lines, "[WARN] Link root rotation: a next link root is due, and this run does not make it: "+r.NextRootWaits)
	}
	if r.SwitchWaits != "" {
		lines = append(lines, "[WARN] Link root rotation: the switch to the next link root is due, and this run does not do it: "+r.SwitchWaits)
	}
	if r.Warning != "" {
		lines = append(lines, "[WARN] "+r.Warning)
	}
	if r.TrustWarning != "" {
		lines = append(lines, "[WARN] "+r.TrustWarning)
	}
	return lines
}

// EnsureLinkCA keeps the link CA of the region of a plan with
// security.region_links (nothing to do without it): the link root that the
// regions share, on the deployer machine, and the intermediate of the region
// that the root signs, which the servers keep.
//
// With AUTO_GENERATE and opts.MayCreateRoot (apply), a ca_dir without a root
// gets a new one, when the region has no intermediate: the key encrypted
// with the master key when one is given. The step never makes a root for a
// region that has an intermediate, and never uses a root other than the one
// the region's intermediate chains to: both stop it with an error and
// nothing changed.
//
// The region gets a new intermediate when it has none, when a request is
// pending (norca mtls link-ca request: an early renewal), when the installed
// one expired, or when less than a third of its lifetime is left: the
// servers make the key and its request, the root signs it with the region of
// the plan, and the servers install it. Otherwise it only reads the status
// of the region, which needs operator read; with opts.ReportOnly it only
// reports that one is due. apply (opts.MayCreateRoot) also reads the root
// key on every run, so that a missing or wrong master key fails at once.
func EnsureLinkCA(ctx context.Context, p *config.DeploymentPlan, client gitops.APIClient, opts LinkCAOptions) (LinkCAResult, error) {
	if p.Security.RegionLinks == nil {
		return LinkCAResult{}, nil
	}
	now := opts.Now
	if now.IsZero() {
		now = time.Now()
	}
	region := p.Metadata.Region
	trustDomain, err := linkca.TrustDomain(region)
	if err != nil {
		return LinkCAResult{}, err
	}
	certPath, keyPath, auto := p.LinkRootPaths()
	res := LinkCAResult{Region: region, TrustDomain: trustDomain, RootCert: certPath, RootKey: keyPath}
	api := linkCAClient{api: client, region: region}

	st, err := api.status(ctx)
	if err != nil {
		return res, err
	}
	if st.TrustDomain != trustDomain {
		return res, fmt.Errorf("the servers give region %q the link trust domain %q, the plan %q: does the API address reach another region?",
			region, st.TrustDomain, trustDomain)
	}

	root, err := readLinkRoot(certPath, keyPath)
	if err != nil {
		return res, err
	}
	mayWrite := opts.MayCreateRoot && !opts.ReportOnly
	if root == nil {
		if err := missingLinkRoot(st, region, certPath, keyPath, auto, mayWrite); err != nil {
			return res, err
		}
		if root, err = createLinkRoot(certPath, keyPath, opts.Vault, now); err != nil {
			return res, err
		}
		res.RootCreated = true
	}
	files, _ := linkCADir(p)
	files.readOnly = opts.ReportOnly
	var (
		rot  linkRotation
		next *linkRoot
		// switches: the next root becomes the root of ca_dir in this run.
		switches bool
	)
	if auto {
		was, hadNext := root.fingerprint, !noLocalFile(files.nextCert)
		rot, next, err = files.readRotation(root, opts.Vault)
		if opts.ReportOnly && !opts.Plan && (errors.Is(err, errUnfinishedSwitch) || errors.Is(err, errUnfinishedReplacement)) {
			// What else is due shows after it, as the root is another one then.
			res.RotationDue = []string{err.Error()}
			if res.NotAfter = st.NotAfter; !st.Installed {
				res.NotAfter, res.Due = time.Time{}, linkReasonFirst
			}
			return res, nil
		}
		if err != nil {
			return res, err
		}
		if root.fingerprint != was || hadNext && next == nil {
			res.CADirChanged = true
			res.Rotation = append(res.Rotation, fmt.Sprintf("the rotation that an earlier run began is finished: the root of ca_dir is %s", root.fingerprint))
		}
		switches = next != nil && !now.Before(rot.ActivateAt)
		if switches && (!opts.ReportOnly || opts.Plan) {
			if _, noKey := next.readKey(opts.Vault); noKey != nil {
				switches = false
				res.SwitchWaits = fmt.Sprintf("%v. The present root %s is valid until %s", noKey, root.fingerprint, root.cert.NotAfter.UTC().Format(time.DateOnly))
			} else if _, err := next.key(opts.Vault); err != nil {
				return res, err // a damaged key: no master key helps
			}
		}
		if !opts.ReportOnly {
			if root, next, err = res.keepCADir(files, &rot, root, next, switches, opts.Vault, now); err != nil {
				return res, err
			}
		}
	}
	res.RootFingerprint = root.fingerprint

	// What the install does to the roots of the region: nothing, a switch
	// to the root of the plan, or the replacement of a root that a one-step
	// rotation replaced. The servers name the root of the region also after
	// they dropped an intermediate whose key was lost (norca mtls link-ca
	// request -force).
	var move string
	switch servers := st.RootFingerprint; {
	case servers == "" || strings.EqualFold(servers, root.fingerprint):
	case strings.EqualFold(st.NextRootFingerprint, root.fingerprint) ||
		(auto && strings.EqualFold(servers, rot.PreviousFingerprint)):
		move = linkReasonSwitch
	case auto && rot.replaced(servers):
		move = linkReasonReplace
	default:
		return res, fmt.Errorf("region %q uses the link root with SHA-256 fingerprint %s, but the link root of the plan (%s) has the "+
			"fingerprint %s, and the region neither trusts it as its next root nor uses a root that this ca_dir rotated or "+
			"replaced; nothing was changed.\nUse the link root of the region: the ca_dir that the plans of the other regions "+
			"share (from the plan repository or a backup), or security.region_links.ca naming its files. If it is that one, and "+
			"this region had no run while the root was rotated, its servers have to trust the new root first: run "+
			"norca mtls link-ca trust %s against them, then apply again. To move the regions to another root, rotate it "+
			"(norca-deployer pki rotate-link-root)",
			region, servers, certPath, root.fingerprint, certPath)
	}
	var keyPEM []byte
	switch {
	case mayWrite:
		if auto {
			if err := res.protectKey(p, keyPath, opts.Vault); err != nil {
				return res, err
			}
		}
		// apply reads the key on every run, so that a lost or changed
		// master key shows now and not when the intermediate is due.
		if keyPEM, err = root.key(opts.Vault); err != nil {
			return res, err
		}
		if next != nil {
			// After the key of the root, which tells whether it is the right master key.
			if err := res.protectKey(p, next.keyPath, opts.Vault); err != nil {
				return res, err
			}
		}
	case auto:
		if err := res.noteKeyInTheClear(keyPath); err != nil {
			return res, err
		}
		if next != nil {
			if err := res.noteKeyInTheClear(next.keyPath); err != nil {
				return res, err
			}
		}
	}
	if opts.Plan {
		// An apply reads the key of the root that ca_dir has after the steps of the
		// rotation.
		signer := root
		if switches {
			signer = next
		}
		if _, err := signer.key(opts.Vault); err != nil {
			return res, err
		}
	}
	if !auto && root.cert.NotAfter.Before(now.AddDate(linkIntermediateYears, 0, 0)) {
		res.Warning = fmt.Sprintf("The link root %s ends on %s: the intermediates it signs end with it, and the deployer "+
			"rotates only a link root of %s (in ca_dir): rotate this one with norca mtls link-ca trust and install",
			certPath, root.cert.NotAfter.UTC().Format(time.DateOnly), config.LinkCAAutoGenerate)
	}

	if st.Installed {
		res.NotAfter = st.NotAfter
	}
	reason := move
	if reason == "" {
		reason = linkRenewal(st, now)
		// An intermediate that ends with the root is not renewed for its
		// age: a new one could not last longer.
		if reason == linkReasonLifetime && !root.cert.NotAfter.After(st.NotAfter) {
			reason = ""
		}
	}
	if opts.ReportOnly {
		res.Due = reason
		if auto {
			res.RotationDue = reportRotation(files, st, rot, root, next, switches, move, now)
		}
		return res, nil
	}
	if reason != "" {
		if move == linkReasonSwitch && !strings.EqualFold(st.NextRootFingerprint, root.fingerprint) {
			// The region trusts the root before it switches to it: a
			// region that missed the activation joins late.
			if err := api.trust(ctx, linkCATrust{NextRootPEM: string(root.certPEM)}); err != nil {
				return res, err
			}
		}
		if keyPEM == nil {
			if keyPEM, err = root.key(opts.Vault); err != nil {
				if _, noKey := root.readKey(opts.Vault); noKey == nil || move != linkReasonSwitch || linkRenewal(st, now) != "" {
					return res, err
				}
				// The intermediate of the region is good, so nothing but the switch needs the key.
				until := "the other regions no longer trust it"
				if strings.EqualFold(st.RootFingerprint, rot.PreviousFingerprint) {
					until = "the other regions trust it until " + rot.DropPreviousAt.Format(time.RFC3339)
				}
				res.SwitchWaits = fmt.Sprintf("%v. The region stays with the root %s, and %s", err, st.RootFingerprint, until)
				reason = ""
			}
		}
	}
	if reason != "" {
		csr, err := api.request(ctx)
		if err != nil {
			return res, err
		}
		// The region is the plan's: the servers' request names none that
		// counts.
		certPEM, err := linkca.SignIntermediate([]byte(csr), root.certPEM, keyPEM, region, now)
		if err != nil {
			return res, fmt.Errorf("signing the link intermediate of region %q: %w", region, err)
		}
		if err := api.install(ctx, certPEM, root.certPEM, move == linkReasonReplace); err != nil {
			return res, err
		}
		cert, err := parseCertificatePEM(certPEM)
		if err != nil {
			return res, err
		}
		res.Installed, res.Reason, res.NotAfter = true, reason, cert.NotAfter
		switch move {
		case linkReasonSwitch:
			res.Rotation = append(res.Rotation, fmt.Sprintf("region switched to the link root %s; its previous root %s "+
				"stays in its link bundle", root.fingerprint, st.RootFingerprint))
		case linkReasonReplace:
			res.Rotation = append(res.Rotation, fmt.Sprintf("region moved to the link root %s at once; the replaced root %s "+
				"left its link bundle", root.fingerprint, st.RootFingerprint))
		}
		if move != "" {
			if st, err = api.status(ctx); err != nil {
				return res, err
			}
		}
	}
	if auto {
		if err := res.keepTrust(ctx, api, st, rot, root, next); err != nil {
			return res, err
		}
	}
	return res, nil
}

// keepCADir does the steps of the rotation of an AUTO_GENERATE link root in
// ca_dir that are due at now: the next root becomes the root once its
// activation time came (switches), the previous root is let go once its leaves can
// have expired, and a root that nears its end gets its next root, unless the
// run cannot read the encrypted key of the root (NextRootWaits). It returns the
// root and the next root after them.
func (r *LinkCAResult) keepCADir(f linkCADirFiles, rot *linkRotation, root, next *linkRoot, switches bool, vault *crypto.Vault,
	now time.Time,
) (*linkRoot, *linkRoot, error) {
	if switches {
		previous := root.fingerprint
		if err := f.switchToNext(rot, root, next, now); err != nil {
			return root, next, err
		}
		// The key of the next root is the key of the root now.
		root, next = &linkRoot{certPEM: next.certPEM, cert: next.cert, fingerprint: next.fingerprint, keyPath: f.key}, nil
		r.CADirChanged = true
		r.Rotation = append(r.Rotation, fmt.Sprintf("the next link root %s became the root of ca_dir; the previous root %s "+
			"stays trusted until %s", root.fingerprint, previous, rot.DropPreviousAt.Format(time.RFC3339)))
	}
	if rot.PreviousFingerprint != "" && !now.Before(rot.DropPreviousAt) {
		previous := rot.PreviousFingerprint
		rot.PreviousFingerprint, rot.SwitchedAt, rot.DropPreviousAt = "", time.Time{}, time.Time{}
		if err := f.writeRotation(*rot); err != nil {
			return root, next, err
		}
		r.CADirChanged = true
		r.Rotation = append(r.Rotation, fmt.Sprintf("the previous link root %s is no longer trusted", previous))
	}
	if next == nil && rot.PreviousFingerprint == "" && f.rotationDue(root, now) {
		_, err := root.readKey(vault)
		if err != nil {
			r.NextRootWaits = err.Error()
			return root, nil, nil //nolint:nilerr // the root is good for a while, and a warning has the reason
		}
		if next, err = f.prepareNext(rot, vault, now); err != nil {
			return root, nil, err
		}
		r.CADirChanged = true
		r.Rotation = append(r.Rotation, fmt.Sprintf("next link root prepared (%s, SHA-256 fingerprint %s): it becomes the root "+
			"on %s, and every region must trust it before then (apply it, or run its gitops daemon)",
			f.nextCert, next.fingerprint, rot.ActivateAt.Format(time.RFC3339)))
	}
	return root, next, nil
}

// keepTrust has the servers of the region trust the roots of the rotation of
// ca_dir besides the root: the next root while it waits for its activation,
// and the previous root until ca_dir lets it go.
func (r *LinkCAResult) keepTrust(ctx context.Context, api linkCAClient, st linkCAStatus, rot linkRotation, root, next *linkRoot) error {
	switch {
	case next != nil && !strings.EqualFold(st.NextRootFingerprint, next.fingerprint):
		if err := api.trust(ctx, linkCATrust{NextRootPEM: string(next.certPEM)}); err != nil {
			return err
		}
		r.Rotation = append(r.Rotation, fmt.Sprintf("the region trusts the next link root %s", next.fingerprint))
	case next == nil && st.NextRootFingerprint != "" && !strings.EqualFold(st.NextRootFingerprint, root.fingerprint):
		r.TrustWarning = fmt.Sprintf("The region trusts the next link root %s, which ca_dir does not hold: if it came from "+
			"another copy of ca_dir, use that copy; to give it up, run norca mtls link-ca trust -remove-next", st.NextRootFingerprint)
	}
	if st.PreviousRootFingerprint != "" && rot.PreviousFingerprint == "" {
		if err := api.trust(ctx, linkCATrust{RemovePrevious: true}); err != nil {
			return err
		}
		r.Rotation = append(r.Rotation, fmt.Sprintf("the previous link root %s left the link bundle of the region",
			st.PreviousRootFingerprint))
	}
	return nil
}

// reportRotation returns the steps of the rotation that a run that only reports
// would do.
func reportRotation(f linkCADirFiles, st linkCAStatus, rot linkRotation, root, next *linkRoot, switches bool, move string, now time.Time) []string {
	var due []string
	switch {
	case switches:
		due = append(due, fmt.Sprintf("the next link root %s becomes the root", next.fingerprint))
	case next != nil && !strings.EqualFold(st.NextRootFingerprint, next.fingerprint):
		due = append(due, fmt.Sprintf("the region must trust the next link root %s", next.fingerprint))
	case next == nil && rot.PreviousFingerprint == "" && f.rotationDue(root, now):
		due = append(due, "a next link root is due")
	}
	if move == linkReasonSwitch {
		due = append(due, fmt.Sprintf("the region switches to the link root %s", root.fingerprint))
	}
	if rot.PreviousFingerprint != "" && !now.Before(rot.DropPreviousAt) ||
		st.PreviousRootFingerprint != "" && rot.PreviousFingerprint == "" && move == "" {
		due = append(due, "the previous link root leaves the link bundle")
	}
	return due
}

// linkRenewal returns why the region needs a new intermediate, or "" when
// the installed one stays.
func linkRenewal(st linkCAStatus, now time.Time) string {
	switch {
	case !st.Installed:
		return linkReasonFirst
	case st.Pending:
		return linkReasonPending
	case !now.Before(st.NotAfter):
		return linkReasonExpired
	}
	lifetime := st.NotAfter.Sub(st.NotBefore)
	if st.NotBefore.IsZero() || lifetime <= 0 {
		// An older server gives no start: the lifetime linkca signs with.
		lifetime = st.NotAfter.Sub(st.NotAfter.AddDate(-linkIntermediateYears, 0, 0))
	}
	if st.NotAfter.Sub(now) < lifetime/3 {
		return linkReasonLifetime
	}
	return ""
}

// errNoLinkRoot marks the error of a link root that the next apply makes. It has
// no text of its own.
var errNoLinkRoot = errors.New("")

// errUnfinishedSwitch says that a run switched to the next link root in the state of
// ca_dir and not in its files, which the next one that writes finishes.
var errUnfinishedSwitch = errors.New("the switch to the next link root, which an earlier run began, is not finished")

// errUnfinishedReplacement says the same of a replacement at once (pki rotate-link-root
// --immediately).
var errUnfinishedReplacement = errors.New("the replacement of the link root, which an earlier run began, is not finished")

// missingLinkRoot returns why the step may not create the link root that
// is not on the deployer machine; nil when it may.
func missingLinkRoot(st linkCAStatus, region, certPath, keyPath string, auto, mayCreate bool) error {
	dir := filepath.Dir(certPath)
	switch {
	case st.Installed || st.RootFingerprint != "":
		return fmt.Errorf("region %q uses the link root with SHA-256 fingerprint %s, but %s holds no link root "+
			"(%s and %s are not there); nothing was changed.\nThe deployer never makes a new root for a region that has one: "+
			"it would cut the links of the region. Use the ca_dir that the plans of the other regions share (from the plan "+
			"repository or a backup), or set security.region_links.ca to the files of that root",
			region, st.RootFingerprint, dir, filepath.Base(certPath), filepath.Base(keyPath))
	case !auto:
		return fmt.Errorf("security.region_links.ca: the link root %s and its key %s are not there", certPath, keyPath)
	case !mayCreate:
		return fmt.Errorf("%w%s holds no link root and region %q has no link intermediate yet: run norca-deployer apply with "+
			"this plan to create the root (gitops run and gitops daemon never create one)", errNoLinkRoot, dir, region)
	}
	return nil
}

// linkRoot is the link root on the deployer machine: its certificate, and
// where its key is, which is read only to sign.
type linkRoot struct {
	certPEM     []byte
	cert        *x509.Certificate
	fingerprint string
	keyPath     string
}

// readLinkRoot reads the certificate of the link root; nil when neither of
// its files is there. One file without the other is an error: the step
// never writes over the half of a root.
func readLinkRoot(certPath, keyPath string) (*linkRoot, error) {
	certPEM, certErr := os.ReadFile(certPath)
	_, keyErr := os.Stat(keyPath)
	certMissing, keyMissing := errors.Is(certErr, fs.ErrNotExist), errors.Is(keyErr, fs.ErrNotExist)
	switch {
	case certMissing && keyMissing:
		return nil, nil
	case certMissing:
		return nil, fmt.Errorf("the link root key %s is there but not its certificate %s (did a run stop half way?): "+
			"restore the certificate, or remove the key if no region uses its root", keyPath, certPath)
	case keyMissing:
		return nil, fmt.Errorf("the link root %s is there but not its key %s: restore the key", certPath, keyPath)
	case certErr != nil:
		return nil, fmt.Errorf("reading the link root: %w", certErr)
	case keyErr != nil:
		return nil, fmt.Errorf("reading the link root key: %w", keyErr)
	}
	cert, err := parseCertificatePEM(certPEM)
	if err != nil {
		return nil, fmt.Errorf("the link root %s: %w", certPath, err)
	}
	if !cert.IsCA {
		return nil, fmt.Errorf("the link root %s is not a CA certificate", certPath)
	}
	fingerprint, err := linkca.RootFingerprint(certPEM)
	if err != nil {
		return nil, fmt.Errorf("the link root %s: %w", certPath, err)
	}
	return &linkRoot{certPEM: certPEM, cert: cert, fingerprint: fingerprint, keyPath: keyPath}, nil
}

// key reads the key of the root, decrypting one encrypted with the master
// key, and checks that it is the key of the certificate.
func (r *linkRoot) key(vault *crypto.Vault) ([]byte, error) {
	key, err := r.readKey(vault)
	if err != nil {
		return nil, err
	}
	if _, err := tls.X509KeyPair(r.certPEM, []byte(key)); err != nil {
		return nil, fmt.Errorf("the link root key %s is not the key of its certificate: %w", r.keyPath, err)
	}
	return []byte(key), nil
}

// readKey reads the key of the root, decrypting one encrypted with the master key.
func (r *linkRoot) readKey(vault *crypto.Vault) (string, error) {
	data, err := os.ReadFile(r.keyPath)
	if err != nil {
		return "", fmt.Errorf("reading the link root key: %w", err)
	}
	key := strings.TrimSpace(string(data))
	if !isEncryptedKey(data) {
		return key, nil
	}
	if vault == nil {
		return "", fmt.Errorf("the link root key %s is encrypted with the master key, and no master key is available "+
			"(--secret-key, --secret-key-file or NORCA_DEPLOYER_SECRET_KEY)", r.keyPath)
	}
	if key, err = vault.Decrypt(key); err != nil {
		return "", fmt.Errorf("the link root key %s can't be decrypted with the master key of this run, most likely "+
			"because another master key encrypted it: every plan that shares the link root (its ca_dir) must use the "+
			"same master key (the same --secret-key, --secret-key-file, NORCA_DEPLOYER_SECRET_KEY or "+
			".norca-deployer.key): %w", r.keyPath, err)
	}
	return key, nil
}

// createLinkRoot creates a link root and writes its files, the key first
// (encrypted when vault is set, mode 0600), neither over an existing file.
func createLinkRoot(certPath, keyPath string, vault *crypto.Vault, now time.Time) (*linkRoot, error) {
	certPEM, keyPEM, err := linkca.CreateRoot(now)
	if err != nil {
		return nil, fmt.Errorf("creating the link root: %w", err)
	}
	keyData := keyPEM
	if vault != nil {
		enc, err := vault.Encrypt(string(keyPEM))
		if err != nil {
			return nil, fmt.Errorf("encrypting the link root key: %w", err)
		}
		keyData = []byte(enc + "\n")
	}
	if err := os.MkdirAll(filepath.Dir(certPath), 0o700); err != nil {
		return nil, fmt.Errorf("creating the directory of the link root: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(keyPath), 0o700); err != nil {
		return nil, fmt.Errorf("creating the directory of the link root key: %w", err)
	}
	if err := writeNewFile(keyPath, keyData, 0o600); err != nil {
		return nil, fmt.Errorf("writing the link root key: %w", err)
	}
	if err := writeNewFile(certPath, certPEM, 0o644); err != nil {
		// A key without its certificate is no root: it goes.
		_ = os.Remove(keyPath)
		return nil, fmt.Errorf("writing the link root: %w", err)
	}
	cert, err := parseCertificatePEM(certPEM)
	if err != nil {
		return nil, err
	}
	fingerprint, err := linkca.RootFingerprint(certPEM)
	if err != nil {
		return nil, err
	}
	return &linkRoot{certPEM: certPEM, cert: cert, fingerprint: fingerprint, keyPath: keyPath}, nil
}

// protectKey encrypts a root key of ca_dir in place when it is in the clear and a
// master key is given, as apply does with the key of the cluster CA. Without one it
// notes that the key is in the clear.
func (r *LinkCAResult) protectKey(p *config.DeploymentPlan, keyPath string, vault *crypto.Vault) error {
	data, err := os.ReadFile(keyPath)
	switch {
	case err != nil:
		return fmt.Errorf("reading the link root key: %w", err)
	case isEncryptedKey(data):
		return nil
	case vault == nil:
		r.KeysInTheClear = append(r.KeysInTheClear, keyPath)
		return nil
	}
	store, err := state.Open(p, vault)
	if err != nil {
		return err
	}
	if _, err := store.WriteSecret(keyPath, string(data)); err != nil {
		return fmt.Errorf("encrypting the link root key %s: %w", keyPath, err)
	}
	r.KeysEncrypted = append(r.KeysEncrypted, keyPath)
	return nil
}

// noteKeyInTheClear notes a root key of ca_dir that is in the clear, for the runs that
// never rewrite it (gitops run and gitops daemon).
func (r *LinkCAResult) noteKeyInTheClear(keyPath string) error {
	data, err := os.ReadFile(keyPath)
	if err != nil {
		return fmt.Errorf("reading the link root key: %w", err)
	}
	if !isEncryptedKey(data) {
		r.KeysInTheClear = append(r.KeysInTheClear, keyPath)
	}
	return nil
}

// isEncryptedKey says whether the text of a key file is encrypted with a master key.
func isEncryptedKey(data []byte) bool {
	return strings.HasPrefix(strings.TrimSpace(string(data)), crypto.EncryptedPrefix)
}

// writeNewFile writes data to a file that must not exist yet, and flushes
// it to the disk. A file it could not finish is removed.
func writeNewFile(path string, data []byte, perm os.FileMode) (err error) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return err
	}
	defer func() {
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			_ = os.Remove(path)
		}
	}()
	if _, err = f.Write(data); err != nil {
		return err
	}
	return f.Sync()
}

// parseCertificatePEM parses the first block of PEM data, a certificate.
func parseCertificatePEM(data []byte) (*x509.Certificate, error) {
	block, _ := pem.Decode(data)
	if block == nil || block.Type != "CERTIFICATE" {
		return nil, errors.New("no PEM certificate")
	}
	return x509.ParseCertificate(block.Bytes)
}

// linkCAStatus is the status of the link CA of a region, as the servers
// answer it: the wire form of api.MTLSLinkCAStatus, kept here so that the
// deployer binary does not link the api package and its dependencies.
// TestLinkCAWireContract holds it, linkCAInstall, linkCARequestReply and the
// paths of the API to the api module.
type linkCAStatus struct {
	TrustDomain     string
	Installed       bool
	NotAfter        time.Time
	NotBefore       time.Time
	RootFingerprint string

	NextRootFingerprint     string
	PreviousRootFingerprint string

	Pending bool
}

// linkCAInstall is the body of an install of the link CA (the body of
// api.MTLS.LinkCAInstallOpts).
type linkCAInstall struct {
	CertPEM     string
	RootPEM     string
	ReplaceRoot bool `json:",omitempty"`
}

// linkCATrust is the body of a change of the link roots a region trusts
// (api.LinkCATrustRequest).
type linkCATrust struct {
	NextRootPEM    string `json:",omitempty"`
	RemoveNext     bool   `json:",omitempty"`
	RemovePrevious bool   `json:",omitempty"`
}

// linkCARequestReply is the answer of the servers to a link CA request (the
// reply api.MTLS.LinkCARequest decodes).
type linkCARequestReply struct {
	CSR string
}

// linkCAClient calls the link CA API of the servers for a region: the
// region is named in every call, so that the servers of another region
// refuse it instead of answering for their own.
type linkCAClient struct {
	api    gitops.APIClient
	region string
}

func (c linkCAClient) path(p string) string {
	return p + "?" + url.Values{"region": {c.region}}.Encode()
}

func (c linkCAClient) status(ctx context.Context) (linkCAStatus, error) {
	what := fmt.Sprintf("the link CA status of region %q", c.region)
	code, out, err := c.api.API(ctx, http.MethodGet, c.path(linkCAStatusPath), nil)
	if err != nil || code != http.StatusOK {
		return linkCAStatus{}, apiError(what, code, out, err)
	}
	var st linkCAStatus
	if err := json.Unmarshal([]byte(out), &st); err != nil {
		return linkCAStatus{}, fmt.Errorf("%s: %w", what, err)
	}
	return st, nil
}

// request has the servers make the key of a new intermediate and returns
// its CSR.
func (c linkCAClient) request(ctx context.Context) (string, error) {
	what := fmt.Sprintf("the link CA request of region %q", c.region)
	code, out, err := c.api.API(ctx, http.MethodPut, c.path(linkCARequestPath), nil)
	if err != nil || code != http.StatusOK {
		return "", apiError(what, code, out, err)
	}
	var resp linkCARequestReply
	if err := json.Unmarshal([]byte(out), &resp); err != nil {
		return "", fmt.Errorf("%s: %w", what, err)
	}
	if resp.CSR == "" {
		return "", fmt.Errorf("%s: the answer has no CSR", what)
	}
	return resp.CSR, nil
}

// install installs the intermediate of the pending request with the root
// that signed it; replaceRoot makes that root the only one of the region.
func (c linkCAClient) install(ctx context.Context, certPEM, rootPEM []byte, replaceRoot bool) error {
	body, err := json.Marshal(linkCAInstall{CertPEM: string(certPEM), RootPEM: string(rootPEM), ReplaceRoot: replaceRoot})
	if err != nil {
		return err
	}
	code, out, err := c.api.API(ctx, http.MethodPut, c.path(linkCAInstallPath), body)
	if err != nil || code != http.StatusOK {
		return apiError(fmt.Sprintf("the link CA install of region %q", c.region), code, out, err)
	}
	return nil
}

// trust changes the link roots the region trusts besides its root.
func (c linkCAClient) trust(ctx context.Context, change linkCATrust) error {
	body, err := json.Marshal(change)
	if err != nil {
		return err
	}
	code, out, err := c.api.API(ctx, http.MethodPut, c.path(linkCATrustPath), body)
	if err != nil || code != http.StatusOK {
		return apiError(fmt.Sprintf("the link CA trust change of region %q", c.region), code, out, err)
	}
	return nil
}

// applyLinkCA keeps the link CA of region links (security.region_links)
// through the first server: it creates the link root once and installs or
// renews the intermediate of the region (EnsureLinkCA).
func (r *Runner) applyLinkCA(first *target, token string) error {
	if r.plan.Security.RegionLinks == nil {
		return nil
	}
	if acl := r.plan.Security.ACL; acl != nil && acl.Enabled && token == "" {
		r.printf("    [WARN] No management token: the link CA of region links is not kept\n")
		return nil
	}
	res, err := EnsureLinkCA(r.abortCtx(), r.plan, remoteAPI{cli: first.cli(r, token)},
		LinkCAOptions{MayCreateRoot: true, Vault: r.vault})
	if err != nil {
		return fmt.Errorf("region links: %w", err)
	}
	for line := range strings.SplitSeq(res.String(), "\n") {
		r.printf("    %s\n", line)
	}
	return nil
}
