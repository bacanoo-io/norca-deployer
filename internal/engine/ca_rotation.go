// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"bytes"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/state"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
	"github.com/bacanoo-io/norca-pki"
)

// The rotation of the cluster CA. certs/ca-rotation.json says how far it is, and has both
// certificates, so the files of the CA can be made again from it. Only the keys are in
// files of their own. A change writes the state first and then the files. When it stops in
// between, the next run finishes it.

const caRotationFile = "ca-rotation.json"

// caRotationVersion is the version of the state. A field that is added needs a new version: an
// older norca-deployer would drop the field when it writes the state.
const caRotationVersion = 1

// caStep is a step of the rotation. Nodes of two steps that follow each other trust each
// other, and those of trust and drop do not.
type caStep string

const (
	caPrepared caStep = "prepared" // the next CA is made, and no node knows it
	caTrust    caStep = "trust"    // the nodes trust both CAs, and the old one signs
	caIssue    caStep = "issue"    // the nodes trust both CAs, and the next one signs
	caDrop     caStep = "drop"     // the nodes trust the next CA alone
	caCancel   caStep = "cancel"   // given up: the nodes trust the old CA alone again
)

// caStepsAfter are the steps that can follow each step. Once certificates of the next CA
// are in use there is no way back.
var caStepsAfter = map[caStep][]caStep{
	caPrepared: {caTrust, caCancel},
	caTrust:    {caIssue, caCancel},
	caIssue:    {caDrop},
	caDrop:     nil,
	caCancel:   nil,
}

// nextSigns says whether the next CA signs the certificates of the step.
func (s caStep) nextSigns() bool { return s == caIssue || s == caDrop }

// caRotation is the state of a rotation. The plans of all regions in one directory share
// the CA, and so they share the rotation.
type caRotation struct {
	Version int    `json:"version"`
	Step    caStep `json:"step"`
	// Old and Next are the SHA-256 fingerprints of the CAs, and OldPEM and NextPEM their
	// certificate files, byte for byte.
	Old     string `json:"old"`
	Next    string `json:"next"`
	OldPEM  []byte `json:"old_pem"`
	NextPEM []byte `json:"next_pem"`
	// Configured: the plan names the files of the CA, and the deployer does not change them.
	Configured  bool      `json:"configured,omitempty"`
	StartedAt   time.Time `json:"started_at"`
	Immediately bool      `json:"immediately,omitempty"`
	LostKey     bool      `json:"lost_key,omitempty"`
	// Unopened is the time of the last change of the old key file, when nobody could open it. A run
	// that only reads opens no key, and with this it knows that the key is lost. A file with
	// another time can be the key that somebody found.
	Unopened time.Time `json:"unopened,omitzero"`
	// NotBegun: it was given up before an apply began it, so no node has the next CA.
	NotBegun bool `json:"not_begun,omitempty"`
	// Done: all regions finished the last step, and only files are left to remove.
	Done bool `json:"done,omitempty"`

	old, next *x509.Certificate
	// other: the plan uses another CA than the one of the rotation.
	other bool
	// ended: this run finished an end that had stopped, and the state is removed.
	ended bool
}

// newCARotation is a prepared rotation. The certificates of both CAs are kept as they are.
func newCARotation(old, next *pki.CertificateAuthority, now time.Time) *caRotation {
	return &caRotation{
		Version: caRotationVersion, Step: caPrepared, StartedAt: now.UTC(),
		Old: fingerprint(old.Certificate), OldPEM: old.CertPEM, old: old.Certificate,
		Next: fingerprint(next.Certificate), NextPEM: next.CertPEM, next: next.Certificate,
	}
}

// trusted is the CA file of the nodes at this step, with the CA that signs first.
func (rot *caRotation) trusted() []byte {
	switch rot.Step {
	case caTrust:
		return joinPEM(rot.OldPEM, rot.NextPEM)
	case caIssue:
		return joinPEM(rot.NextPEM, rot.OldPEM)
	case caDrop:
		return rot.NextPEM
	default:
		return rot.OldPEM
	}
}

func joinPEM(a, b []byte) []byte {
	res := slices.Clone(a)
	if !bytes.HasSuffix(res, []byte("\n")) {
		res = append(res, '\n')
	}
	return append(res, b...)
}

// caLevel is how far the CA file of a node is in a rotation.
type caLevel int

const (
	caUnread    caLevel = iota // nobody read it
	caNoFile                   // a new node
	caForeign                  // a CA that is not of the rotation
	caHasOld                   // the old CA
	caHasBoth                  // both, and the old one signs
	caNextSigns                // both, and the next one signs
	caHasNext                  // the next CA
)

// needsMachines says that the next step takes something from the machines outside the plan that
// have not followed this one: at issue the trust in the new certificates, and at drop the
// certificate itself. The last step takes nothing from them.
func (s caStep) needsMachines() bool { return s == caTrust || s == caIssue }

// level is the CA file that a step gives the nodes.
func (s caStep) level() caLevel {
	switch s {
	case caTrust:
		return caHasBoth
	case caIssue:
		return caNextSigns
	case caDrop:
		return caHasNext
	default:
		return caHasOld
	}
}

// levelOf is the level of a node with these CAs. The one that signs is first (trusted).
func (rot *caRotation) levelOf(node []*x509.Certificate) caLevel {
	is := func(want ...*x509.Certificate) bool { return slices.EqualFunc(node, want, (*x509.Certificate).Equal) }
	switch {
	case len(node) == 0:
		return caNoFile
	case is(rot.old):
		return caHasOld
	case is(rot.old, rot.next):
		return caHasBoth
	case is(rot.next, rot.old):
		return caNextSigns
	case is(rot.next):
		return caHasNext
	}
	return caForeign
}

// fits says whether the step can give a node of this level its files: it is new, or it has those
// of the step or of the one before. A cancel takes back what the step trust gave. behind says that
// the node has older ones.
func (s caStep) fits(node caLevel) (fits, behind bool) {
	last := s.level()
	if s == caCancel {
		last = caHasBoth
	}
	if node <= caForeign || node > last {
		return node == caNoFile, false
	}
	return true, node < s.level()-1
}

// caSet is what a step gives the nodes.
type caSet struct {
	Step caStep
	// Trusted is the CA file of the nodes.
	Trusted []byte
	// Signer issues the certificates. Its CertPEM has no other CA. It has no PrivateKey when
	// NoKey says so, and in a run that has no use for it.
	Signer *pki.CertificateAuthority
	// CertPath and KeyPath are the files of the signer. NoKey: there is no key file.
	CertPath, KeyPath string
	NoKey             bool
	// Lost: the rotation began with --lost-key, and the old CA still signs. So nothing can be
	// issued before the step issue.
	Lost bool
}

// keyHint is the end of an error about the missing key of the CA that signs. set is nil without a
// rotation.
func keyHint(set *caSet) string {
	switch {
	case set == nil:
		return ". If nobody has the key any more, `norca-deployer pki rotate-ca --lost-key` replaces the CA without it"
	case set.Lost:
		return fmt.Sprintf(". The rotation of the cluster CA began with --lost-key, and nobody can issue a certificate before its step %q", caIssue)
	case !set.Step.nextSigns():
		return ". If nobody has the key any more, give this rotation up (`norca-deployer pki rotate-ca --cancel`), apply, and begin again " +
			"with `norca-deployer pki rotate-ca --lost-key`"
	}
	return "" // it is the next CA, and only a backup has its key
}

// caRotationFiles are the files of a rotation in certs/ next to the plan, with those of the
// CA that it is about.
type caRotationFiles struct {
	dir   string
	state string
	// cert and key are the CA that the deployer keeps, planCert and planKey the one that the
	// plan names (planNames).
	cert, key         string
	planCert, planKey string
	planNames         bool
	// laterPlan: the plan can name the next CA before the state says that it signs. That is right
	// for an older copy of the directory whose nodes are at a later step.
	laterPlan         bool
	nextCert, nextKey string
	retired           string
	// region is that of the plan.
	region string

	store *state.Store
	disk  caDisk
	// readOnly: no file is changed, also not to finish what stopped.
	readOnly bool
}

func newCARotationFiles(plan *config.DeploymentPlan, store *state.Store, readOnly bool) caRotationFiles {
	dir := filepath.Join(plan.BaseDir(), "certs")
	f := caRotationFiles{
		dir:      dir,
		state:    filepath.Join(dir, caRotationFile),
		nextCert: filepath.Join(dir, "norca-ca-next.pem"),
		nextKey:  filepath.Join(dir, "norca-ca-next-key.pem"),
		retired:  filepath.Join(dir, "retired"),
		region:   plan.Metadata.Region,
		store:    store,
		disk:     localCADisk{store},
		readOnly: readOnly,
	}
	if readOnly {
		f.disk = readOnlyCADisk{}
	}
	f.cert, f.key = ownCAPaths(plan)
	if cert, key, configured := caPaths(plan); configured {
		f.planCert, f.planKey, f.planNames = cert, key, true
	}
	return f
}

// newKey has the key of the next CA until the state names that CA. So a nextKey without a state
// belongs to a rotation whose state was lost, and nobody removes it. The name has the
// fingerprint of the CA: the file is of no other rotation, and none of the user.
func (f caRotationFiles) newKey(rot *caRotation) string {
	return filepath.Join(f.dir, "norca-ca-new-"+rot.Next[:16]+"-key.pem")
}

// ofTheCA returns the files that have the CA when no rotation runs.
func (f caRotationFiles) ofTheCA(rot *caRotation) (cert, key string) {
	if rot.Configured {
		return f.planCert, f.planKey
	}
	return f.cert, f.key
}

// oldCAFile is where the old CA is after the end of a rotation. Files of the user stay where they
// are, and the plan does not name them any more then.
func (f caRotationFiles) oldCAFile(rot *caRotation) string {
	if rot.Configured {
		return "the file of the old CA (" + describeCA(rot.old) + ")"
	}
	return f.retiredName(rot.Old) + ".pem"
}

// none says that there is nothing of a rotation.
func (f caRotationFiles) none() bool {
	return noLocalFile(f.state) && noLocalFile(f.nextCert) && noLocalFile(f.nextKey)
}

// read reads the rotation, nil when there is none. Unless the run only reads, the caller has
// the lock alone, and read finishes a change that stopped.
func (f caRotationFiles) read() (*caRotation, error) {
	rot, err := f.readEnded()
	if rot != nil && rot.ended {
		return nil, err
	}
	return rot, err
}

// readEnded is read, and returns also a rotation that it ended (caRotation.ended).
func (f caRotationFiles) readEnded() (*caRotation, error) {
	data, err := f.store.ReadUserFile(f.state)
	switch {
	case errors.Is(err, os.ErrNotExist) && f.none():
		return nil, nil
	case errors.Is(err, os.ErrNotExist):
		return nil, fmt.Errorf("a rotation of the cluster CA has lost its state: %s does not exist, but a next CA is there. %s",
			f.state, f.withoutState())
	case err != nil:
		return nil, fmt.Errorf("failed to read the rotation of the cluster CA: %w", err)
	}
	rot, err := parseCARotation(data)
	switch {
	case errors.Is(err, errNewerCARotation):
		return nil, fmt.Errorf("the rotation of the cluster CA %s: %w", f.state, err)
	case err != nil:
		return nil, fmt.Errorf("the rotation of the cluster CA %s is broken: %w. %s", f.state, err, f.withoutState())
	}
	rot.other, err = f.ofAnotherCA(rot)
	if errors.Is(err, errPlanAhead) {
		err = fmt.Errorf("%w. If this directory is an older copy and all that is left, leave the plan as it is, and %s", err, stepFromNodesHint(f))
	}
	if err != nil || rot.other || f.readOnly {
		return rot, err
	}
	if err := f.settle(rot); err != nil {
		return nil, err
	}
	if rot.NotBegun || rot.Done {
		if err := f.end(rot); err != nil {
			return nil, err
		}
		rot.ended = true
	}
	return rot, nil
}

// withoutState says what a user can do with a rotation whose state nobody can read. The files can
// be the only ones with a key, so nobody is told to delete them.
func (f caRotationFiles) withoutState() string {
	var there []string
	for _, path := range []string{f.state, f.nextCert, f.nextKey} {
		if !noLocalFile(path) {
			there = append(there, path)
		}
	}
	return "To go on, restore the state from a backup of this directory. If no apply ran since `norca-deployer pki rotate-ca`, " +
		"no node knows the next CA. And if the files are your own, they are of no rotation. In both cases move them away, and do " +
		"not delete them: " + strings.Join(there, ", ")
}

// errNewerCARotation is the error of a state that is good, and not for this program.
var errNewerCARotation = errors.New("a newer version of norca-deployer wrote it, use that one")

// caRotationVersionOf is the error of a file that this program cannot read. It looks at the
// version alone: the other fields of a newer one can be of another type.
func caRotationVersionOf(data []byte) error {
	var head struct {
		Version int `json:"version"`
	}
	if err := json.Unmarshal(data, &head); err != nil {
		return err
	}
	switch {
	case head.Version > caRotationVersion:
		return fmt.Errorf("it has version %d: %w", head.Version, errNewerCARotation)
	case head.Version < 1:
		return errors.New("it has no version")
	}
	return nil
}

func parseCARotation(data []byte) (*caRotation, error) {
	if err := caRotationVersionOf(data); err != nil {
		return nil, err
	}
	rot := &caRotation{}
	if err := json.Unmarshal(data, rot); err != nil {
		return nil, err
	}
	if _, ok := caStepsAfter[rot.Step]; !ok {
		return nil, fmt.Errorf("it has an unknown step %q: %w", rot.Step, errNewerCARotation)
	}
	return rot, rot.check()
}

// check finds a state that is not complete, and reads its certificates.
func (rot *caRotation) check() error {
	for _, ca := range []struct {
		name, fingerprint string
		data              []byte
		cert              **x509.Certificate
	}{{"old", rot.Old, rot.OldPEM, &rot.old}, {"next", rot.Next, rot.NextPEM, &rot.next}} {
		certs := pemCertificates(ca.data)
		if len(certs) != 1 || fingerprint(certs[0]) != ca.fingerprint {
			return fmt.Errorf("it does not have the certificate of the %s CA (SHA-256 fingerprint %s)", ca.name, ca.fingerprint)
		}
		*ca.cert = certs[0]
	}
	return nil
}

var errPlanAhead = errors.New("the plan names the next CA too early")

// ofAnotherCA says whether the plan uses another CA than the two of the rotation. A plan that
// uses one of them in a way that does not go with the step is an error.
func (f caRotationFiles) ofAnotherCA(rot *caRotation) (bool, error) {
	path := f.cert
	if f.planNames {
		path = f.planCert
	}
	data, err := f.store.ReadUserFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, fmt.Errorf("cannot tell which CA of the rotation in %s the plan uses: %w", f.state, err)
	}
	certs := pemCertificates(data)
	if !rot.Configured && !f.planNames {
		// A file that is not there or has nothing is made again.
		if i := slices.IndexFunc(certs, func(c *x509.Certificate) bool { return !c.Equal(rot.old) && !c.Equal(rot.next) }); i >= 0 {
			return false, fmt.Errorf("%s holds %s, which is no CA of the rotation in %s (%s): keep the files of one directory "+
				"together, or restore them from a backup", path, describeCA(certs[i]), f.state, rot.describe())
		}
		return false, nil
	}
	isOld, isNext := len(certs) > 0 && certs[0].Equal(rot.old), len(certs) > 0 && certs[0].Equal(rot.next)
	const names = "security.pki.ca_cert_path and ca_key_path"
	switch {
	case !isOld && !isNext:
		return true, nil // checkClusterCA finds the nodes that do not have it
	case !rot.Configured:
		return false, fmt.Errorf("the plan names a CA that the deployer keeps and rotates (%s): take %s out of the plan until the "+
			"rotation has ended (%s)", path, names, f.state)
	case !f.planNames:
		return false, fmt.Errorf("the rotation in %s is of a CA that a plan names, and this plan names none: set %s to its files",
			f.state, names)
	case isNext && !rot.Step.nextSigns() && !f.laterPlan:
		return false, fmt.Errorf("%w (%s): at the step %q of the rotation the old CA signs. Set %s to the files of %s",
			errPlanAhead, path, rot.Step, names, describeCA(rot.old))
	case isOld && rot.Step == caDrop:
		return false, fmt.Errorf("the plan names the old CA (%s), which the nodes do not trust any more: set %s to the files of %s",
			path, names, describeCA(rot.next))
	}
	return false, nil
}

func (rot *caRotation) describe() string {
	const until = ", valid until "
	return "from " + describeCA(rot.old) + until + rot.old.NotAfter.Format(time.DateOnly) +
		" to " + describeCA(rot.next) + until + rot.next.NotAfter.Format(time.DateOnly)
}

// set returns what the step gives the nodes, also when a change stopped before it moved the
// files. Without withKey no key is opened.
func (f caRotationFiles) set(rot *caRotation, withKey bool) (*caSet, error) {
	s := &caSet{Step: rot.Step, Trusted: rot.trusted(), Lost: rot.LostKey && !rot.Step.nextSigns()}
	signer := &pki.CertificateAuthority{Certificate: rot.old, CertPEM: rot.OldPEM}
	cert, key := f.ofTheCA(rot)
	keys := []string{key}
	if rot.Step.nextSigns() {
		signer = &pki.CertificateAuthority{Certificate: rot.next, CertPEM: rot.NextPEM}
		if rot.Step == caDrop {
			keys = []string{f.nextKey, key} // the old key is in the second place until this one goes there
		} else {
			cert, keys = f.nextCert, []string{f.nextKey}
		}
	}
	s.Signer, s.CertPath = signer, cert
	i := slices.IndexFunc(keys, func(path string) bool { return !noLocalFile(path) })
	if s.NoKey = i < 0; s.NoKey {
		s.KeyPath = keys[len(keys)-1]
		return s, nil
	}
	s.KeyPath = keys[i]
	if !withKey {
		s.NoKey = s.Lost && changedAt(s.KeyPath).Equal(rot.Unopened)
		return s, nil
	}
	ca, err := f.withKey(signer, s.KeyPath)
	switch {
	case err == nil:
		s.Signer = ca
	case s.Lost:
		s.NoKey = true // a key that nobody can open is lost too
	default:
		return nil, fmt.Errorf("the key of the CA (%s): %w", s.KeyPath, err)
	}
	return s, nil
}

// unopened is the value of caRotation.Unopened now.
func (f caRotationFiles) unopened(rot *caRotation) time.Time {
	if set, err := f.set(rot, true); err == nil && set.cannotIssue() {
		return changedAt(set.KeyPath)
	}
	return time.Time{}
}

// changedAt is when a file changed last, zero when nobody can tell.
func changedAt(path string) time.Time {
	info, err := os.Stat(path)
	if err != nil {
		return time.Time{}
	}
	return info.ModTime().UTC()
}

// withKey is a CA with its key. The file stays as it is, also when it is in plain text: nobody
// knows yet that it has the key of this CA.
func (f caRotationFiles) withKey(ca *pki.CertificateAuthority, path string) (*pki.CertificateAuthority, error) {
	key, ok, err := f.store.ReadUserSecret(path)
	switch {
	case err != nil:
		return nil, err
	case !ok:
		return nil, fmt.Errorf("%w: %s does not exist", errNoCAKey, path)
	}
	return pki.ParseCA(ca.CertPEM, []byte(key))
}

// nextCA is the next CA with its key. It is tried before the nodes trust that CA, and again
// before there is no way back. A rotation can wait for so long that the CA has ended.
func (f caRotationFiles) nextCA(rot *caRotation) (*pki.CertificateAuthority, error) {
	if why := notValidNow(rot.next); why != "" {
		return nil, fmt.Errorf("the next CA (%s) %s, so no agent would trust its certificates%s", describeCA(rot.next), why, rot.cancelHint())
	}
	ca, err := f.withKey(&pki.CertificateAuthority{CertPEM: rot.NextPEM}, f.nextKey)
	if err != nil {
		return nil, fmt.Errorf("the key of the next CA %s cannot be used: %w", f.nextKey, err)
	}
	return ca, nil
}

// planHasNext is the error of a plan that does not name the next CA by files of its own. The
// rotation removes its copies.
func (f caRotationFiles) planHasNext(rot *caRotation) error {
	const names = "security.pki.ca_cert_path and ca_key_path"
	if !f.planNames {
		return fmt.Errorf("the rotation cannot drop the old CA before the plan names the next one: set %s to the files of %s",
			names, describeCA(rot.next))
	}
	data, err := f.store.ReadUserFile(f.planCert)
	if err != nil {
		return fmt.Errorf("failed to read the CA of the plan: %w", err)
	}
	if certs := pemCertificates(data); len(certs) == 0 || !certs[0].Equal(rot.next) {
		return fmt.Errorf("the rotation cannot drop the old CA before the plan names the next one: %s is another CA, set %s to "+
			"the files of %s", f.planCert, names, describeCA(rot.next))
	}
	if _, err := f.withKey(&pki.CertificateAuthority{CertPEM: rot.NextPEM}, f.planKey); err != nil {
		return fmt.Errorf("the key of the next CA in the plan: %w", err)
	}
	for _, named := range []string{f.planCert, f.planKey} {
		for _, own := range []string{f.nextCert, f.nextKey, f.newKey(rot)} {
			if sameLocalFile(named, own) {
				return fmt.Errorf("the plan names %s, a copy that the rotation removes: set %s to files of your own", named, names)
			}
		}
	}
	return nil
}

func sameLocalFile(a, b string) bool {
	infoA, errA := os.Stat(a)
	infoB, errB := os.Stat(b)
	return errA == nil && errB == nil && os.SameFile(infoA, infoB)
}

// prepare writes a new rotation and the key of its next CA.
func (f caRotationFiles) prepare(rot *caRotation, nextKey []byte) error {
	newKey := f.newKey(rot)
	if err := f.disk.writeKey(newKey, nextKey); err != nil {
		return errors.Join(fmt.Errorf("failed to save the key of the next CA: %w", err), f.disk.remove(newKey))
	}
	if err := f.write(rot); err != nil {
		// The state can be there all the same. While it is, its key stays.
		if gone := f.disk.remove(f.state); gone != nil {
			return errors.Join(err, gone)
		}
		return errors.Join(err, f.disk.remove(newKey))
	}
	return f.settle(rot)
}

// write writes the state.
func (f caRotationFiles) write(rot *caRotation) error {
	data, err := json.MarshalIndent(rot, "", "  ")
	if err != nil {
		return err
	}
	if err := f.disk.write(f.state, append(data, '\n'), 0o600); err != nil {
		return fmt.Errorf("failed to save the rotation of the cluster CA: %w", err)
	}
	return nil
}

// advance goes to another step. An error can leave the new step with files of the old one,
// and the next read finishes that.
func (f caRotationFiles) advance(rot *caRotation, to caStep) error {
	if !slices.Contains(caStepsAfter[rot.Step], to) {
		return fmt.Errorf("the rotation of the cluster CA cannot go from the step %q to %q", rot.Step, to)
	}
	// The files of a step are complete before the next one begins. retire depends on it.
	if err := f.settle(rot); err != nil {
		return err
	}
	if to != caCancel {
		if _, err := f.nextCA(rot); err != nil {
			return err
		}
	}
	if to == caDrop && rot.Configured {
		if err := f.planHasNext(rot); err != nil {
			return err
		}
	}
	changed := *rot
	changed.Step = to
	changed.Unopened = f.unopened(&changed)
	return f.begin(rot, changed)
}

// begin writes a step and makes its files.
func (f caRotationFiles) begin(rot *caRotation, changed caRotation) error {
	if err := f.write(&changed); err != nil {
		return err
	}
	*rot = changed
	return f.settle(rot)
}

// cancel gives the rotation up. When no apply began it, that is the end of it. Otherwise, also when
// a node has the next CA all the same (onNodes), the next apply takes that CA from the nodes.
func (f caRotationFiles) cancel(rot *caRotation, onNodes bool) error {
	if onNodes || rot.Step != caPrepared {
		return f.advance(rot, caCancel)
	}
	if err := f.settle(rot); err != nil {
		return err
	}
	changed := *rot
	changed.Step, changed.NotBegun = caCancel, true
	if err := f.begin(rot, changed); err != nil {
		return err
	}
	return f.end(rot)
}

// canJump is the reason why the directory cannot take a later step from the nodes: it needs the
// key of the next CA, and at the last step the plan has to name that CA.
func (f caRotationFiles) canJump(rot *caRotation, to caStep) error {
	if _, err := f.withKey(&pki.CertificateAuthority{CertPEM: rot.NextPEM}, f.nextKey); err != nil {
		return fmt.Errorf("the key of the next CA: %w", err)
	}
	if to == caDrop && rot.Configured {
		return f.planHasNext(rot)
	}
	// The next command reads the state with this step, and then the plan has to go with it.
	f.laterPlan = false
	later := *rot
	later.Step = to
	_, err := f.ofAnotherCA(&later)
	return err
}

// jump goes to a later step that the nodes have, also over a step that this copy of the directory
// does not know. Nobody knows then how far the regions are, so each of them has to do the step
// again, which costs nothing on a node that has it.
func (f caRotationFiles) jump(rot *caRotation, to caStep) error {
	regions, err := f.regionNames()
	if err != nil {
		return err
	}
	if err := f.settle(rot); err != nil {
		return err
	}
	if err := f.canJump(rot, to); err != nil {
		return err
	}
	for _, region := range regions {
		if err := f.writeRegion(region, rot.newRegion()); err != nil {
			return err
		}
	}
	changed := *rot
	changed.Step = to
	return f.begin(rot, changed)
}

// settle makes the files those of the step. It can stop anywhere, and the next one goes on.
func (f caRotationFiles) settle(rot *caRotation) error {
	var err error
	do := func(change func() error) {
		if err == nil {
			err = change()
		}
	}
	switch rot.Step {
	case caPrepared, caTrust, caIssue:
		// A nextKey that is there is the key of this rotation already.
		if noLocalFile(f.nextKey) {
			do(func() error { return f.moveOver(f.newKey(rot), f.nextKey) })
		}
		do(func() error { return f.writeCert(f.nextCert, rot.NextPEM) })
	case caDrop:
		if !rot.Configured {
			do(func() error { return f.retire(rot) })
		}
	case caCancel:
		do(func() error { return f.retireNext(rot) })
	}
	if !rot.Configured {
		do(func() error { return f.writeCert(f.cert, rot.trusted()) })
	}
	if rot.Step == caDrop {
		for _, path := range []string{f.nextKey, f.newKey(rot)} {
			do(func() error { return f.removeOwn(path) })
		}
	}
	if rot.Step == caDrop || rot.Step == caCancel {
		do(func() error { return f.removeOwn(f.nextCert) })
	}
	if err != nil {
		return fmt.Errorf("the files of the rotation of the cluster CA: %w (the next run goes on with it)", err)
	}
	return nil
}

// retireNext keeps the next CA of a rotation that was given up in certs/retired/. This directory
// can be an older copy, and then the cluster uses that CA already, and its key is nowhere else.
func (f caRotationFiles) retireNext(rot *caRotation) error {
	if err := f.writeCert(f.retiredName(rot.Next)+".pem", rot.NextPEM); err != nil {
		return err
	}
	for _, path := range []string{f.nextKey, f.newKey(rot)} {
		_, free, err := f.retiredKeys(rot.Next)
		if err != nil {
			return err
		}
		if err := f.moveOver(path, free); err != nil {
			return err
		}
	}
	return nil
}

// retire keeps the old CA in certs/retired/ and puts the key of the next one in its place. It
// writes over no key: a file that is there can be the only one with it.
func (f caRotationFiles) retire(rot *caRotation) error {
	if err := f.writeCert(f.retiredName(rot.Old)+".pem", rot.OldPEM); err != nil {
		return err
	}
	if noLocalFile(f.nextKey) {
		return nil // it is in its place
	}
	_, err := f.withKey(&pki.CertificateAuthority{CertPEM: rot.NextPEM}, f.key)
	switch {
	case err == nil:
		return nil // it is in its place too, and nextKey is a copy that came back
	case errors.Is(err, state.ErrNoMasterKey):
		return fmt.Errorf("nobody can tell whether this is the key of the old CA or of the next one: %w", err)
	}
	_, free, err := f.retiredKeys(rot.Old)
	if err != nil {
		return err
	}
	if err := f.moveOver(f.key, free); err != nil {
		return err
	}
	return f.moveOver(f.nextKey, f.key)
}

// retiredName is the start of the names of a CA in certs/retired/, by its fingerprint.
func (f caRotationFiles) retiredName(ca string) string {
	return filepath.Join(f.retired, "norca-ca-"+ca[:16])
}

// retiredKeys are the files in certs/retired/ for the key of a CA, and the first name that is
// free. There can be more than one: when a backup comes back, a CA can be rotated twice.
func (f caRotationFiles) retiredKeys(ca string) (there []string, free string, err error) {
	entries, err := os.ReadDir(f.retired)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, "", err
	}
	for i := 1; ; i++ {
		free = f.retiredName(ca) + "-key.pem"
		if i > 1 {
			free = fmt.Sprintf("%s-%d-key.pem", f.retiredName(ca), i)
		}
		if !slices.ContainsFunc(entries, func(e os.DirEntry) bool { return e.Name() == filepath.Base(free) }) {
			return there, free, nil
		}
		there = append(there, free)
	}
}

func (f caRotationFiles) moveOver(from, to string) error {
	if noLocalFile(from) {
		return nil
	}
	return f.disk.rename(from, to)
}

func (f caRotationFiles) removeOwn(path string) error {
	if noLocalFile(path) {
		return nil
	}
	return f.disk.remove(path)
}

// writeCert writes a certificate file that has not the same certificates already.
func (f caRotationFiles) writeCert(path string, data []byte) error {
	has, err := state.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if slices.EqualFunc(pemCertificates(has), pemCertificates(data), (*x509.Certificate).Equal) {
		return nil
	}
	return f.disk.write(path, data, 0o644)
}

// end removes the state and the progress of the regions after the last step, when every node has
// it. The state says first that it is done: a region whose progress is gone would otherwise have
// to do the step again when the end stops.
func (f caRotationFiles) end(rot *caRotation) error {
	if rot.Step != caDrop && rot.Step != caCancel {
		return fmt.Errorf("the rotation of the cluster CA cannot end at the step %q", rot.Step)
	}
	if !rot.Done && !rot.NotBegun {
		changed := *rot
		changed.Done = true
		if err := f.write(&changed); err != nil {
			return err
		}
		*rot = changed
	}
	err := f.removeRegions()
	if err == nil {
		err = f.disk.remove(f.state)
	}
	if err != nil {
		return fmt.Errorf("the end of the rotation of the cluster CA: %w (the next run goes on with it)", err)
	}
	return nil
}

// caDisk are the changes of a rotation on the disk. Each one is done as a whole or not at
// all, also when the power fails, and is on the disk before the next one begins. The nodes
// follow the state, so it must not go back after a power failure. A change that has an error can
// be done all the same. The tests stop between them.
type caDisk interface {
	write(path string, data []byte, perm os.FileMode) error
	// writeKey writes a private file, encrypted when there is a master key.
	writeKey(path string, key []byte) error
	rename(from, to string) error
	// remove removes a file if it is there.
	remove(path string) error
}

// readOnlyCADisk is the disk of a run that only reads.
type readOnlyCADisk struct{}

func (readOnlyCADisk) write(string, []byte, os.FileMode) error { return state.ErrReadOnly }
func (readOnlyCADisk) writeKey(string, []byte) error           { return state.ErrReadOnly }
func (readOnlyCADisk) rename(string, string) error             { return state.ErrReadOnly }
func (readOnlyCADisk) remove(string) error                     { return state.ErrReadOnly }

type localCADisk struct{ store *state.Store }

func (localCADisk) write(path string, data []byte, perm os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	_ = os.Remove(tmp) // of a run that stopped
	if err := writeNewFile(tmp, data, perm); err != nil {
		return err
	}
	if err := state.MoveFile(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func (d localCADisk) writeKey(path string, key []byte) error {
	_, err := d.store.WriteSecret(path, string(key))
	return err
}

func (localCADisk) rename(from, to string) error {
	if err := os.MkdirAll(filepath.Dir(to), 0o700); err != nil {
		return err
	}
	return state.MoveFile(from, to)
}

func (localCADisk) remove(path string) error {
	if err := state.RemoveFile(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	return state.SyncDir(filepath.Dir(path))
}

// errFileLocked is the error of a lock that another process has.
var errFileLocked = errors.New("it is locked")

// pemCertificates are the certificates of a PEM file. What else is in it is left out, as the
// agents do it.
func pemCertificates(data []byte) []*x509.Certificate {
	var res []*x509.Certificate
	for {
		var block *pem.Block
		block, data = pem.Decode(data)
		if block == nil {
			return res
		}
		if block.Type != "CERTIFICATE" {
			continue
		}
		if cert, err := x509.ParseCertificate(block.Bytes); err == nil {
			res = append(res, cert)
		}
	}
}

// fingerprint is the SHA-256 fingerprint of a certificate in hex.
func fingerprint(cert *x509.Certificate) string {
	sum := sha256.Sum256(cert.Raw)
	return hex.EncodeToString(sum[:])
}
