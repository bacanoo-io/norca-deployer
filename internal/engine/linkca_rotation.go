// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/bacanoo-io/norca/norca/api/mtls/linkca"

	"github.com/bacanoo-io/norca-deployer/internal/crypto"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// linkRotation is the state of the rotation of an AUTO_GENERATE link root,
// in ca_dir next to the roots (link-rotation.json). The plans of every
// region share it with the roots.
type linkRotation struct {
	// NextFingerprint is the next root (link-root-next.pem), PreparedAt
	// when it was made and ActivateAt when it becomes the root.
	NextFingerprint string    `json:"next_fingerprint,omitempty"`
	PreparedAt      time.Time `json:"prepared_at,omitzero"`
	ActivateAt      time.Time `json:"activate_at,omitzero"`

	// PreviousFingerprint is the root before the last switch, which the
	// regions still trust: SwitchedAt is when this ca_dir switched, and
	// DropPreviousAt when the previous root leaves the link bundles (the
	// switch, the longest lifetime of a link certificate and the grace).
	PreviousFingerprint string    `json:"previous_fingerprint,omitempty"`
	SwitchedAt          time.Time `json:"switched_at,omitzero"`
	DropPreviousAt      time.Time `json:"drop_previous_at,omitzero"`

	// Replaced are the roots that a one-step rotation (pki rotate-link-root
	// --immediately) replaced: a region whose servers still use one of them
	// moves to the root at once, with ReplaceRoot.
	Replaced []string `json:"replaced,omitempty"`
}

// isZero reports whether the rotation has nothing to keep: no file.
func (r linkRotation) isZero() bool {
	return r.NextFingerprint == "" && r.PreviousFingerprint == "" && len(r.Replaced) == 0
}

// replaced reports whether fingerprint is a root that a one-step rotation
// replaced.
func (r linkRotation) replaced(fingerprint string) bool {
	return fingerprint != "" && slices.ContainsFunc(r.Replaced, func(fp string) bool { return strings.EqualFold(fp, fingerprint) })
}

// linkCADirFiles are the files of an AUTO_GENERATE link root and its
// rotation in ca_dir.
type linkCADirFiles struct {
	dir                string
	cert, key          string
	nextCert, nextKey  string
	rotation           string
	newCert, newKey    string
	activationDelay    time.Duration
	previousRootGrace  time.Duration
	rotateRootWhenLeft func(lifetime time.Duration) time.Duration
	// readOnly: ca_dir is not written (LinkCAOptions.Plan).
	readOnly bool
	// replaces: the caller replaces the root at once, also one that an earlier run made
	// and did not move into place.
	replaces bool
}

// linkCADir returns the files of the AUTO_GENERATE link root of a plan, and
// false with the files of a link root named in ca.
func linkCADir(p *config.DeploymentPlan) (linkCADirFiles, bool) {
	dir := p.LinkCADir()
	if dir == "" {
		return linkCADirFiles{}, false
	}
	rl := p.Security.RegionLinks
	return linkCADirFiles{
		dir:                dir,
		cert:               filepath.Join(dir, config.LinkRootCertFile),
		key:                filepath.Join(dir, config.LinkRootKeyFile),
		nextCert:           filepath.Join(dir, config.LinkNextRootCertFile),
		nextKey:            filepath.Join(dir, config.LinkNextRootKeyFile),
		rotation:           filepath.Join(dir, config.LinkRotationFile),
		newCert:            filepath.Join(dir, "link-root-new.pem"),
		newKey:             filepath.Join(dir, "link-root-new.key"),
		activationDelay:    rl.LinkActivationDelay(),
		previousRootGrace:  rl.LinkPreviousRootGrace(),
		rotateRootWhenLeft: rl.RotateRootWhenLeft,
	}, true
}

// readRotation reads the rotation of ca_dir and its next root; the zero
// rotation and nil without one. It finishes a switch or a replacement at once
// that stopped between the state and the files, after which root is the new
// one, and refuses files that do not agree with the state. The vault is for
// the key of the new root.
func (f linkCADirFiles) readRotation(root *linkRoot, vault *crypto.Vault) (linkRotation, *linkRoot, error) {
	var rot linkRotation
	data, err := os.ReadFile(f.rotation)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return rot, nil, fmt.Errorf("reading the link root rotation: %w", err)
	default:
		if err := json.Unmarshal(data, &rot); err != nil {
			return rot, nil, fmt.Errorf("the link root rotation %s: %w", f.rotation, err)
		}
	}
	if err := f.finishReplacement(rot, root, vault); err != nil {
		return rot, nil, err
	}
	// The state of a switch that is written, whose files can still have their places.
	switching := rot.NextFingerprint == "" && root != nil && strings.EqualFold(rot.PreviousFingerprint, root.fingerprint)
	next, err := readLinkRoot(f.nextCert, f.nextKey)
	if err != nil && switching && noLocalFile(f.nextKey) {
		next, err = f.nextWithMovedKey(vault, err)
	}
	if err != nil {
		return rot, nil, err
	}
	switch {
	case next == nil && rot.NextFingerprint == "":
	case next != nil && strings.EqualFold(next.fingerprint, rot.NextFingerprint):
		if rot.ActivateAt.IsZero() {
			return rot, nil, fmt.Errorf("the link root rotation %s names the next root but not when it becomes the root", f.rotation)
		}
	case next != nil && switching:
		// A switch that wrote its state and stopped before it moved the
		// files: it is finished now.
		if f.readOnly {
			return rot, nil, errUnfinishedSwitch
		}
		if err := f.moveNextToRoot(next); err != nil {
			return rot, nil, err
		}
		// The caller goes on with the root that the files have now.
		*root = linkRoot{certPEM: next.certPEM, cert: next.cert, fingerprint: next.fingerprint, keyPath: f.key}
		next = nil
	case next == nil:
		return rot, nil, fmt.Errorf("the link root rotation %s names the next root with SHA-256 fingerprint %s, but %s is not "+
			"there: restore it from the plan repository, or remove %s if the rotation is given up", f.rotation,
			rot.NextFingerprint, f.nextCert, f.rotation)
	default:
		return rot, nil, fmt.Errorf("the next link root %s (SHA-256 fingerprint %s) is not the one the rotation %s names (%s): "+
			"keep the files of one ca_dir together", f.nextCert, next.fingerprint, f.rotation, rot.NextFingerprint)
	}
	return rot, next, nil
}

// finishReplacement does the steps of replaceRoot that a run began and left: the root or
// the next root of ca_dir is one that the state calls replaced. Each step can be the last
// one of that run, and of this one.
func (f linkCADirFiles) finishReplacement(rot linkRotation, root *linkRoot, vault *crypto.Vault) error {
	if root == nil {
		return nil
	}
	if rot.replaced(root.fingerprint) && !noLocalFile(f.newCert) {
		created, err := f.newRoot(vault)
		switch {
		case err != nil && f.replaces:
			// The caller makes another one.
		case err != nil:
			return fmt.Errorf("pki rotate-link-root --immediately stopped before it replaced the link root, and this run cannot finish it: %w; "+
				"to give up the new root of that run, run that command again", err)
		case f.readOnly:
			return errUnfinishedReplacement
		default:
			if created.keyPath != f.key {
				if err := f.moveNewKey(); err != nil {
					return err
				}
			}
			if err := f.moveNewCert(); err != nil {
				return err
			}
			created.keyPath = f.key
			// The caller goes on with the root that the files have now.
			*root = *created
		}
	}

	if !f.nextReplaced(rot) {
		return nil
	}
	if f.readOnly {
		// An apply goes on with the key of the root.
		if _, err := root.key(vault); err != nil {
			return err
		}
		return errUnfinishedReplacement
	}
	if err := f.dropNextKey(); err != nil {
		return err
	}
	return f.dropNextCert()
}

// nextReplaced reports whether the next root of ca_dir is one that a replacement gave up.
// The certificate alone says it, as its key goes first. What else can be wrong with it is
// for readRotation.
func (f linkCADirFiles) nextReplaced(rot linkRotation) bool {
	if rot.NextFingerprint != "" {
		return false
	}
	data, err := os.ReadFile(f.nextCert)
	if err != nil {
		return false
	}
	fingerprint, err := linkca.RootFingerprint(data)
	return err == nil && rot.replaced(fingerprint)
}

// newRoot is the new root of a replacement that stopped. Its key can be in the place of
// the key of the root already.
func (f linkCADirFiles) newRoot(vault *crypto.Vault) (*linkRoot, error) {
	key := f.newKey
	if noLocalFile(key) {
		key = f.key
	}
	created, err := readLinkRoot(f.newCert, key)
	if err != nil {
		return nil, err
	}
	if _, err := created.key(vault); err != nil {
		return nil, err
	}
	return created, nil
}

// nextWithMovedKey is the next root of a switch that stopped after it moved the key. The
// key of the root is its key then; another one gives the error noKey with the reason.
func (f linkCADirFiles) nextWithMovedKey(vault *crypto.Vault, noKey error) (*linkRoot, error) {
	next, err := readLinkRoot(f.nextCert, f.key)
	if err == nil && next != nil {
		_, err = next.key(vault)
	}
	if err != nil {
		return nil, fmt.Errorf("%w (a switch to it began, and the key was not found in the place of the root either: %w)", noKey, err)
	}
	return next, nil
}

// writeRotation writes the rotation of ca_dir, or removes the file when
// there is nothing to keep.
func (f linkCADirFiles) writeRotation(rot linkRotation) error {
	if rot.isZero() {
		if err := os.Remove(f.rotation); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("removing the link root rotation: %w", err)
		}
		return nil
	}
	data, err := json.MarshalIndent(rot, "", "  ")
	if err != nil {
		return err
	}
	tmp := f.rotation + ".tmp"
	_ = os.Remove(tmp)
	if err := writeNewFile(tmp, append(data, '\n'), 0o644); err != nil {
		return fmt.Errorf("writing the link root rotation: %w", err)
	}
	if err := os.Rename(tmp, f.rotation); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("writing the link root rotation: %w", err)
	}
	return nil
}

// moveNextToRoot makes the next root the root: its key first. After a stop half
// way readRotation finds the key in its new place and moves the certificate.
func (f linkCADirFiles) moveNextToRoot(next *linkRoot) error {
	if next.keyPath != f.key {
		if err := os.Rename(f.nextKey, f.key); err != nil {
			return fmt.Errorf("moving the next link root key to %s: %w", f.key, err)
		}
	}
	if err := os.Rename(f.nextCert, f.cert); err != nil {
		return fmt.Errorf("moving the next link root to %s: %w", f.cert, err)
	}
	return nil
}

// rotationDue reports whether the root has less of its lifetime left than
// the rotation asks for.
func (f linkCADirFiles) rotationDue(root *linkRoot, now time.Time) bool {
	lifetime := root.cert.NotAfter.Sub(root.cert.NotBefore)
	return root.cert.NotAfter.Sub(now) < f.rotateRootWhenLeft(lifetime)
}

// prepareNext creates the next root and the rotation that activates it
// after the activation delay.
func (f linkCADirFiles) prepareNext(rot *linkRotation, vault *crypto.Vault, now time.Time) (*linkRoot, error) {
	next, err := createLinkRoot(f.nextCert, f.nextKey, vault, now)
	if err != nil {
		return nil, fmt.Errorf("preparing the next link root: %w", err)
	}
	rot.NextFingerprint, rot.PreparedAt, rot.ActivateAt = next.fingerprint, now.UTC(), now.Add(f.activationDelay).UTC()
	if err := f.writeRotation(*rot); err != nil {
		_ = os.Remove(f.nextCert)
		_ = os.Remove(f.nextKey)
		return nil, err
	}
	return next, nil
}

// switchToNext makes the next root the root once its activation time came:
// the root becomes the previous root, which the regions trust until the
// leaves of its intermediates can have expired. The key of the old root is
// gone: it signs nothing any more.
func (f linkCADirFiles) switchToNext(rot *linkRotation, root, next *linkRoot, now time.Time) error {
	rot.PreviousFingerprint = root.fingerprint
	rot.SwitchedAt = now.UTC()
	rot.DropPreviousAt = now.Add(linkca.MaxLeafLifetime + f.previousRootGrace).UTC()
	rot.NextFingerprint, rot.PreparedAt, rot.ActivateAt = "", time.Time{}, time.Time{}
	if err := f.writeRotation(*rot); err != nil {
		return err
	}
	return f.moveNextToRoot(next)
}

// LinkRootRotation is what RotateLinkRoot did.
type LinkRootRotation struct {
	// Fingerprint is the new root: the next root of a rotation in two
	// steps, the root of a one-step rotation.
	Fingerprint string
	// ActivateAt is when the next root becomes the root (two steps).
	ActivateAt time.Time
	// Replaced are the roots a one-step rotation replaced.
	Replaced []string
	// Files are the files written.
	Files []string
}

// RotateLinkRoot starts a rotation of the AUTO_GENERATE link root of a plan
// on the deployer machine, without the servers: pki rotate-link-root.
//
// By default it prepares the next root now, which becomes the root after
// the activation delay, as apply and gitops daemon do on their own when the
// root nears its end. If the key of the root is encrypted, that needs its
// master key. With immediately (a compromised root) it replaces the
// root at once: the old root, and a next or previous root, are listed as
// replaced, and each region moves to the new root at its next apply or
// daemon pass with the old roots dropped from its link bundle at once; the
// links of a region with the regions that have not moved yet fail until
// they have.
func RotateLinkRoot(p *config.DeploymentPlan, vault *crypto.Vault, immediately bool, now time.Time) (LinkRootRotation, error) {
	var res LinkRootRotation
	if p.Security.RegionLinks == nil {
		return res, errors.New("the plan has no security.region_links")
	}
	f, auto := linkCADir(p)
	if !auto {
		return res, fmt.Errorf("the deployer rotates only a link root that security.region_links.ca %s keeps in ca_dir: "+
			"rotate the root that ca names with norca mtls link-ca trust and install", config.LinkCAAutoGenerate)
	}
	if now.IsZero() {
		now = time.Now()
	}
	root, err := readLinkRoot(f.cert, f.key)
	if err != nil {
		return res, err
	}
	if root == nil {
		return res, fmt.Errorf("%s holds no link root to rotate: apply creates the first one", f.dir)
	}
	f.replaces = immediately
	rot, next, err := f.readRotation(root, vault)
	if err != nil {
		return res, err
	}
	if immediately {
		return f.replaceRoot(rot, root, vault, now)
	}
	switch {
	case next != nil:
		return res, fmt.Errorf("the next link root (SHA-256 fingerprint %s) is prepared already; it becomes the root on %s",
			next.fingerprint, rot.ActivateAt.Format(time.RFC3339))
	case rot.PreviousFingerprint != "":
		return res, fmt.Errorf("the previous link root (SHA-256 fingerprint %s) stays trusted until %s: a new rotation "+
			"starts after that (or use --immediately for a compromised root)", rot.PreviousFingerprint,
			rot.DropPreviousAt.Format(time.RFC3339))
	}
	// The key of the next root is as safe as the one of the root.
	if _, err := root.readKey(vault); err != nil {
		return res, fmt.Errorf("no next link root was prepared: %w\n"+
			"If that master key is lost, --immediately replaces the root at once", err)
	}
	if next, err = f.prepareNext(&rot, vault, now); err != nil {
		return res, err
	}
	res.Fingerprint, res.ActivateAt = next.fingerprint, rot.ActivateAt
	res.Files = []string{f.nextCert, f.nextKey, f.rotation}
	return res, nil
}

// replaceRoot is the one-step rotation of RotateLinkRoot: a new root in
// place of the root, the next root given up.
func (f linkCADirFiles) replaceRoot(rot linkRotation, root *linkRoot, vault *crypto.Vault, now time.Time) (LinkRootRotation, error) {
	var res LinkRootRotation
	replaced := slices.Clone(rot.Replaced)
	for _, fp := range []string{root.fingerprint, rot.NextFingerprint, rot.PreviousFingerprint} {
		if fp != "" && !rot.replaced(fp) && !slices.Contains(replaced, fp) {
			replaced = append(replaced, fp)
		}
	}
	_ = os.Remove(f.newCert)
	_ = os.Remove(f.newKey)
	created, err := createLinkRoot(f.newCert, f.newKey, vault, now)
	if err != nil {
		return res, fmt.Errorf("creating the new link root: %w", err)
	}
	for _, step := range f.replacement(replaced) {
		if err := step(); err != nil {
			return res, err
		}
	}
	res.Fingerprint, res.Replaced = created.fingerprint, replaced
	res.Files = []string{f.cert, f.key, f.rotation}
	return res, nil
}

// replacement are the steps of replaceRoot once the new root is made. finishReplacement
// goes on after a stop between any two of them: the state is first, and each key goes
// before its certificate.
func (f linkCADirFiles) replacement(replaced []string) []func() error {
	return []func() error{
		func() error { return f.writeRotation(linkRotation{Replaced: replaced}) },
		f.moveNewKey, f.moveNewCert,
		f.dropNextKey, f.dropNextCert,
	}
}

func (f linkCADirFiles) moveNewKey() error {
	if err := os.Rename(f.newKey, f.key); err != nil {
		return fmt.Errorf("moving the new link root key to %s: %w", f.key, err)
	}
	return nil
}

func (f linkCADirFiles) moveNewCert() error {
	if err := os.Rename(f.newCert, f.cert); err != nil {
		return fmt.Errorf("moving the new link root to %s: %w", f.cert, err)
	}
	return nil
}

func (f linkCADirFiles) dropNextKey() error  { return dropNextFile(f.nextKey) }
func (f linkCADirFiles) dropNextCert() error { return dropNextFile(f.nextCert) }

func dropNextFile(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("removing the next link root: %w", err)
	}
	return nil
}
