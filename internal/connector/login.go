// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"bytes"
	"context"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
)

// Login is how the deployer logs in to a machine. The methods are tried in this order: the
// certificate, the private key, the keys of the SSH agent, the password.
type Login struct {
	User string
	// KeyPath is the file of a private key. With Agent it can be the file of a public key,
	// which selects the key of the agent.
	KeyPath string
	// KeyData is a private key itself. It wins over a private key in KeyPath.
	KeyData       []byte
	KeyPassphrase string
	// CertificatePath is the file of a user certificate for the private key, or for a key of
	// the agent.
	CertificatePath string
	// Agent signs with the keys of the SSH agent of this machine.
	Agent    bool
	Password string
	// Forwards says that the machine is a bastion or a proxy, which forwards connections.
	Forwards bool
}

var (
	errNoLogin  = errors.New("no valid authentication method: a key, an SSH agent or a password")
	errTokenKey = errors.New("it is the key of a token, which only the SSH agent can use: set ssh_agent = true, and name the file of its public key in ssh_key_path")
)

// PassingError is a fault of a login that can go away without a change of the plan or of a key:
// a tool renews the certificate, or the SSH agent comes back, or gets the key.
type PassingError struct{ err error }

func (e *PassingError) Error() string { return e.err.Error() }
func (e *PassingError) Unwrap() error { return e.err }

// Check says why the login cannot work, before any connection to the machine. See LoginCheck.
func (l Login) Check(ctx context.Context, now time.Time) (warnings []string, err error) {
	return NewLoginCheck(ctx, now).Login(l)
}

// LoginCheck checks the logins of a run before the first connection. It asks the SSH agent
// once, for all of them. It is not for use by several goroutines.
type LoginCheck struct {
	now    time.Time
	agent  *agentLine
	asked  bool
	keys   []*agentKey
	noKeys error
}

// NewLoginCheck returns a check for the logins at a time. ctx ends the question to the agent.
func NewLoginCheck(ctx context.Context, now time.Time) *LoginCheck {
	return &LoginCheck{now: now, agent: newAgentLine(ctx)}
}

// Login says why a login cannot work: a file is not there, a passphrase does not fit, the agent
// does not have the key, the certificate ended. A warning is about a certificate that the
// machine may refuse, or that ends soon.
func (c *LoginCheck) Login(l Login) (warnings []string, err error) {
	login, err := l.read()
	if err != nil {
		return nil, err
	}

	// The files come before the agent, and among the faults those that stay: an agent that is
	// away does not hide them.
	var cert *ssh.Certificate

	if l.CertificatePath != "" {
		if cert, err = login.certificate(); err != nil {
			return nil, err
		}

		if err := login.certificateKey(cert); err != nil {
			return nil, err
		}

		if err := certificateFault(cert, c.now); err != nil {
			return nil, login.aboutCertificate(err)
		}
	}

	var inAgent []*agentKey

	if l.Agent {
		if !c.asked {
			c.asked = true
			c.keys, c.noKeys = c.agent.keys()
		}

		if err = c.noKeys; err == nil {
			inAgent, err = login.choose(c.keys)
		}

		if errors.Is(err, errNoAgentKey) && (login.key != nil || l.Password != "") {
			err = nil // the login works without the agent
		}

		if err != nil {
			return nil, &PassingError{err}
		}
	}

	if cert == nil {
		return nil, nil
	}

	if _, err := login.certificateOffer(cert, inAgent); err != nil {
		return nil, err
	}

	for _, w := range certificateWarnings(cert, l, c.now) {
		warnings = append(warnings, login.aboutCertificate(errors.New(w)).Error())
	}

	return warnings, nil
}

// credentials are a login whose key was read. The agent and the file of the certificate are
// asked at each login, as a tool can renew a certificate during a run.
type credentials struct {
	Login

	// key is the private key, or nil.
	key ssh.Signer
	// selected is the public key in KeyPath, or nil.
	selected ssh.PublicKey
}

// read reads the key of a login, and says what cannot be a login at all.
func (l Login) read() (*credentials, error) {
	c := &credentials{Login: l}

	if len(l.KeyData) > 0 {
		key, err := parseSigner(l.KeyData, l.KeyPassphrase)
		if err != nil && isTokenKey(l.KeyData) {
			err = errTokenKey
		}

		if err != nil {
			return nil, fmt.Errorf("failed to parse private key: %w", err)
		}

		c.key = key
	}

	// Beside a private key of the plan, the file can still select a key of the agent.
	if l.KeyPath != "" && (c.key == nil || l.Agent) {
		if err := c.readKeyFile(); err != nil {
			return nil, err
		}
	}

	switch {
	case l.CertificatePath != "" && c.key == nil && !l.Agent:
		return nil, errors.New("ssh_certificate_path needs the key of the certificate: set ssh_key_path, ssh_private_key or ssh_agent")
	case c.key == nil && !l.Agent && l.Password == "":
		return nil, errNoLogin
	}

	return c, nil
}

func (c *credentials) readKeyFile() error {
	data, err := os.ReadFile(ExpandHome(c.KeyPath))
	if err != nil {
		what := "private key file"
		if c.Agent {
			what = "key file" // it can be that of a public key
		}

		return fmt.Errorf("failed to read %s (%s): %w", what, c.KeyPath, err)
	}

	// At a bastion an empty file is no key, so that it can log in with a password.
	if len(data) == 0 && c.Forwards && !c.Agent {
		return nil
	}

	// A file can have a private key and more, such as its public key: the private key counts.
	if block, _ := pem.Decode(data); block == nil {
		if public, _, _, _, err := ssh.ParseAuthorizedKey(data); err == nil {
			return c.selectKey(public)
		}
	}

	if c.key != nil {
		return nil // the private key of the plan wins
	}

	key, err := parseSigner(data, c.KeyPassphrase)
	if err != nil && isTokenKey(data) {
		return fmt.Errorf("failed to parse private key (%s): %w (%s.pub)", c.KeyPath, errTokenKey, c.KeyPath)
	}

	if _, locked := errors.AsType[*ssh.PassphraseMissingError](err); locked && c.Agent {
		return fmt.Errorf("failed to parse private key (%s): %w: set ssh_key_passphrase, or name the file of its public key to use the SSH agent", c.KeyPath, err)
	}

	if err != nil {
		return fmt.Errorf("failed to parse private key (%s): %w", c.KeyPath, err)
	}

	c.key = key

	return nil
}

// selectKey selects the key of the agent for the public key in KeyPath.
func (c *credentials) selectKey(public ssh.PublicKey) error {
	if _, ok := public.(*ssh.Certificate); ok {
		return fmt.Errorf("ssh_key_path (%s) is a certificate: name it in ssh_certificate_path", c.KeyPath)
	}

	if !c.Agent {
		return fmt.Errorf("ssh_key_path (%s) is a public key: name the private key, or set ssh_agent = true to use the key of the SSH agent", c.KeyPath)
	}

	c.selected = public

	return nil
}

// isTokenKey tells whether a private key in the format of OpenSSH is that of a token. The type
// of its public key says so, which is readable in a key with a passphrase too.
func isTokenKey(data []byte) bool {
	const magic = "openssh-key-v1\x00"

	block, _ := pem.Decode(data)
	if block == nil || !bytes.HasPrefix(block.Bytes, []byte(magic)) {
		return false
	}

	var file struct {
		Cipher, KDF, KDFOptions string
		Keys                    uint32
		Public                  []byte
		Rest                    []byte `ssh:"rest"`
	}

	var public struct {
		Type string
		Rest []byte `ssh:"rest"`
	}

	return ssh.Unmarshal(block.Bytes[len(magic):], &file) == nil && ssh.Unmarshal(file.Public, &public) == nil && strings.HasPrefix(public.Type, "sk-")
}

// attempt is one login with the credentials. It keeps what is worth to know when the login
// fails.
type attempt struct {
	*credentials

	// line asks the agent, and ends with the login. outer is SSHOptions.Outer.
	line  *agentLine
	outer *Countdown

	// The library asks for the signers in a goroutine that can be behind when the login ends.
	mu           sync.Mutex
	faults       []error
	inAgent      []*agentKey
	certificates []offeredCertificate
	// offers are the signers that the library got the last time, in their order.
	offers []offer
	// asked says that the library asked for the signers: it does so after the check of the host
	// key. empty says that there was none.
	asked, empty bool
}

// offer is a signer of an attempt. byAgent is its part that asks the agent, nil when it has
// none; no two offers have the same one.
type offer struct {
	ssh.Signer

	byAgent *agentSigner
}

// offeredCertificate is a certificate of an attempt, with its name for an error.
type offeredCertificate struct {
	name string
	cert *ssh.Certificate
}

// attempt is a login, which gets its context with its connection.
func (c *credentials) attempt() *attempt {
	return &attempt{credentials: c, line: &agentLine{queue: agentQueue}}
}

// methods are the SSH authentications. The library tries each method only once, and
// certificates and keys are all the method "publickey", so one callback has all of them.
func (a *attempt) methods() []ssh.AuthMethod {
	var out []ssh.AuthMethod
	if a.key != nil || a.Agent {
		out = append(out, ssh.PublicKeysCallback(a.signers))
	}

	if a.Password != "" {
		out = append(out, ssh.Password(a.Password))
	}

	return out
}

// afterRefusal is a ssh.ClientAuthCallback. The library ends a method when a signer fails, and
// the agent does not sign when a token is not there or nobody touches it. Then the signers
// after that one are the next method. In all other cases it is the library that goes on.
func (a *attempt) afterRefusal(*ssh.ClientAuthContext) (ssh.AuthMethod, error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	for i, o := range a.offers {
		if o.byAgent == nil || o.byAgent.refusal == nil {
			continue
		}

		a.faults = append(a.faults, o.byAgent.refusal)
		a.offers = a.offers[i+1:]

		if len(a.offers) == 0 {
			break
		}

		return ssh.PublicKeys(signersOf(a.offers)...), nil
	}

	return nil, nil //nolint:nilnil // this is how the callback leaves the choice to the library
}

func signersOf(offers []offer) []ssh.Signer {
	signers := make([]ssh.Signer, 0, len(offers))
	for _, o := range offers {
		signers = append(signers, o.Signer)
	}

	return signers
}

// signers are the certificate, the private key and the keys of the agent. One that is not
// there does not stop the login while there is another.
func (a *attempt) signers() ([]ssh.Signer, error) {
	var (
		offers       []offer
		faults       []error
		inAgent      []*agentKey
		certificates []offeredCertificate
	)

	if a.Agent {
		var err error
		if inAgent, err = a.agentKeys(a.line); err != nil {
			faults = append(faults, err)
		}
	}

	if a.CertificatePath != "" {
		cert, err := a.certificate()

		var signer offer
		if err == nil {
			signer, err = a.certificateOffer(cert, inAgent)
		}

		if err != nil {
			faults = append(faults, err)
		} else {
			offers = append(offers, signer)
			certificates = append(certificates, offeredCertificate{"ssh_certificate_path (" + a.CertificatePath + ")", cert})
		}
	}

	if a.key != nil {
		offers = append(offers, offer{Signer: a.key})
	}

	for _, k := range inAgent {
		offers = append(offers, offer{k, &k.agentSigner})

		if k.cert != nil {
			certificates = append(certificates, offeredCertificate{fmt.Sprintf("the certificate %q in the SSH agent", k.cert.KeyId), k.cert})
		}
	}

	a.mu.Lock()
	defer a.mu.Unlock()

	a.faults, a.inAgent, a.certificates, a.offers = faults, inAgent, certificates, offers
	a.asked, a.empty = true, len(offers) == 0

	if len(offers) == 0 {
		return nil, joinFaults(faults)
	}

	return signersOf(offers), nil
}

// joinFaults makes one error of some, in one line.
func joinFaults(faults []error) error {
	var out error

	for _, f := range faults {
		if out == nil {
			out = f
		} else {
			out = fmt.Errorf("%w; %w", out, f)
		}
	}

	return out
}

// explain adds to the error of a login what on this side can be its cause.
func (a *attempt) explain(err error) error {
	a.mu.Lock()
	defer a.mu.Unlock()

	var notes []string

	for _, f := range a.faults {
		if !errors.Is(err, f) {
			notes = append(notes, f.Error())
		}
	}

	for _, c := range a.certificates {
		if reasons := refusals(c.cert, a.User, time.Now()); len(reasons) > 0 {
			notes = append(notes, c.name+": "+strings.Join(reasons, ", and "))
		}
	}

	// A server takes only some wrong keys before it ends the connection.
	tried := 0

	for _, k := range a.inAgent {
		if k.tried.Load() {
			tried++
		}
	}

	switch {
	case a.selected != nil || tried == 0:
	case len(a.inAgent) == 1:
		notes = append(notes, "the only key of the SSH agent was tried")
	default:
		notes = append(notes, fmt.Sprintf("%d of the %d keys of the SSH agent were tried, and ssh_key_path with the file of a public key selects one", tried, len(a.inAgent)))
	}

	if len(notes) == 0 {
		return err
	}

	return fmt.Errorf("%w (%s)", err, strings.Join(notes, "; "))
}

// offeredNothing tells a login that failed on this machine: the other side saw no key and no
// password.
func (a *attempt) offeredNothing() bool {
	a.mu.Lock()
	defer a.mu.Unlock()

	return a.empty && a.Password == ""
}

// hasCertificate tells whether a new certificate can change the answer of the other side. It
// cannot when that did not come to the question for a key, as with a host key that was refused.
func (a *attempt) hasCertificate() bool {
	a.mu.Lock()
	defer a.mu.Unlock()

	return a.asked && (a.CertificatePath != "" || len(a.certificates) > 0)
}

func sameKey(a, b ssh.PublicKey) bool { return bytes.Equal(a.Marshal(), b.Marshal()) }

// selects tells whether a key of the agent is one to use: each of them without a selection,
// and otherwise the selected key, and the certificates for it.
func (c *credentials) selects(k *agentKey) bool {
	return c.selected == nil || sameKey(k.key, c.selected) || k.cert != nil && sameKey(k.cert.Key, c.selected)
}

// agentKeys asks the agent for the keys to use.
func (c *credentials) agentKeys(line *agentLine) ([]*agentKey, error) {
	all, err := line.keys()
	if err != nil {
		return nil, err
	}

	return c.choose(all)
}

// choose returns those of the keys of the agent that this login uses. It leaves all as it is,
// as other logins choose from it too.
func (c *credentials) choose(all []*agentKey) ([]*agentKey, error) {
	var keys []*agentKey

	for _, k := range all {
		if c.selects(k) {
			keys = append(keys, k)
		}
	}

	switch {
	case len(keys) > 0:
		return keys, nil
	case len(all) > 0:
		return nil, fmt.Errorf("the SSH agent does not have the key of ssh_key_path (%s, %s)", c.KeyPath, ssh.FingerprintSHA256(c.selected))
	default:
		return nil, errNoAgentKey
	}
}
