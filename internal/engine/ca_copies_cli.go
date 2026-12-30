// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"bytes"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// The certificate of the operator, certs/cli.pem, on a machine with cli: true. It is there as a pair
// with its key, beside the CA file. The key opens the API of the cluster, so it is on the machine
// only once: no old one stays when the new one is in its place.

// cliPair is the pair of the directory of the plan.
type cliPair struct {
	cert      *x509.Certificate
	certPEM   []byte
	keyPEM    []byte
	unusable  error // why nobody gets it
	forWrites bool  // the key was read too
}

// readCLIPair reads the pair of the directory. A run that only reads does not open the key.
func (r *Runner) readCLIPair() *cliPair {
	dir := filepath.Join(r.plan.BaseDir(), "certs")
	p := &cliPair{forWrites: r.reading == nil}
	fail := func(format string, args ...any) *cliPair {
		p.unusable = fmt.Errorf("the machine gets no "+config.CLICertName+": "+format+". Run apply first", args...)
		return p
	}
	var err error
	if p.certPEM, err = os.ReadFile(filepath.Join(dir, config.CLICertName)); errors.Is(err, os.ErrNotExist) {
		return fail("certs/%s is not there yet", config.CLICertName)
	} else if err != nil {
		return fail("%w", err)
	}
	if p.cert, err = parseCertificatePEM(p.certPEM); err != nil {
		return fail("certs/%s cannot be used: %w", config.CLICertName, err)
	}
	if p.cert.CheckSignatureFrom(r.ca.Certificate) != nil {
		return fail("certs/%s is not signed by the CA that signs now", config.CLICertName)
	}
	if why := notValidNow(p.cert); why != "" {
		return fail("certs/%s %s", config.CLICertName, why)
	}
	if !p.forWrites {
		return p
	}
	if p.keyPEM, err = os.ReadFile(filepath.Join(dir, config.CLIKeyName)); err != nil {
		return fail("%w", err)
	}
	if !isKeyOf(p.certPEM, p.keyPEM) {
		return fail("certs/%s is not the key of certs/%s", config.CLIKeyName, config.CLICertName)
	}
	return p
}

// pairCopy is the pair as a machine has it.
type pairCopy struct {
	cert, key remoteFile
	// whole: the files are a pair.
	whole bool
	// lacks is why the machine needs the pair, "" when it has the current one.
	lacks string
	// err is why the files stay as they are, or what went wrong.
	err  error
	sent bool
}

// due says that the machine needs the pair and can get it.
func (p *pairCopy) due() bool { return p != nil && p.err == nil && p.lacks != "" }

// lookAtPair compares the pair of a machine with that of the directory.
func (cs *caCopies) lookAtPair(c *caCopy) *pairCopy {
	p := &pairCopy{}
	p.err = cs.comparePair(c, p)
	return p
}

func (cs *caCopies) comparePair(c *caCopy, p *pairCopy) (err error) {
	if cs.cli.unusable != nil {
		return cs.cli.unusable
	}
	files := c.files()
	certPath, keyPath := c.CLIPaths(c.path)
	if p.cert, err = files.look(certPath); err != nil {
		return err
	}
	if p.key, err = files.look(keyPath); err != nil {
		return err
	}
	// Whoever made a link says where it leads, also after this look.
	for _, f := range []struct {
		remoteFile
		name string
	}{{p.cert, certPath}, {p.key, keyPath}} {
		if f.link {
			return fmt.Errorf("%s and %s stay as they are: %s is a link. Remove it, and the machine gets the pair", certPath, config.CLIKeyName, f.name)
		}
	}
	used := []string{c.file.path}
	if c.client != nil {
		used = append(used, c.client.cert.path, c.client.key.path)
	}
	for _, f := range []string{p.cert.path, p.key.path} {
		if slices.Contains(used, f) {
			return fmt.Errorf("%s stays as it is: something else uses it", f)
		}
	}
	var cert, key, oldCert, oldKey []byte
	for _, f := range []struct {
		path string
		data *[]byte
	}{{p.cert.path, &cert}, {p.key.path, &key}, {p.cert.path + keptSuffix, &oldCert}, {p.key.path + keptSuffix, &oldKey}} {
		if *f.data, _, err = readNodeFile(c.conn, f.path); err != nil {
			return err
		}
	}
	p.whole = isKeyOf(cert, key)
	switch {
	case hasMore(cert):
		return fmt.Errorf("%s stays as it is: it has more than a certificate", p.cert.path)
	case hasMore(key):
		return fmt.Errorf("%s stays as it is: it has more than a key", p.key.path)
	case cert != nil && !cs.isClientPEM(cert):
		return fmt.Errorf("%s stays as it is: it is not a client certificate of this cluster", p.cert.path)
	case key != nil && !p.whole && !isKeyOf(cs.cli.certPEM, key) && !cs.stopped(cert, oldCert, oldKey):
		return fmt.Errorf("%s stays as it is: it is not the key of the %s there, or of that of this directory", p.key.path, config.CLICertName)
	case cert == nil && key == nil:
		p.lacks = "it does not have certs/" + config.CLICertName + " yet"
	case !p.whole || !cs.isCLICert(cert):
		p.lacks = "its " + config.CLICertName + " and the key are not the current ones"
	case oldKey != nil:
		p.lacks = "a copy of its old key is still there"
	}
	return nil
}

// stopped says that a run ended in the middle of a change of the pair: the old one is there beside
// the files, as only send-ca does it. It takes the names away one after the other, so the old
// certificate can still be in its place.
func (cs *caCopies) stopped(cert, oldCert, oldKey []byte) bool {
	if oldCert == nil {
		oldCert = cert
	}
	return cs.isClientPEM(oldCert) && isKeyOf(oldCert, oldKey)
}

// hasMore says that a file has something beside its first block. send-ca does not write such files:
// somebody put it together and needs the rest.
func hasMore(data []byte) bool {
	block, rest := pem.Decode(data)
	return block != nil && (!bytes.HasPrefix(bytes.TrimSpace(data), []byte("-----BEGIN ")) || len(bytes.TrimSpace(rest)) > 0)
}

func (cs *caCopies) isCLICert(data []byte) bool {
	cert, err := parseCertificatePEM(data)
	return err == nil && cert.Equal(cs.cli.cert)
}

// isClientPEM says that a file begins with a client certificate of a CA of this cluster, also one of
// an earlier CA. The certificates of the servers can log in as a client too, but have other names.
func (cs *caCopies) isClientPEM(data []byte) bool {
	cert, err := parseCertificatePEM(data)
	if err != nil || cert.IsCA || !slices.Contains(cert.ExtKeyUsage, x509.ExtKeyUsageClientAuth) ||
		!strings.HasPrefix(cert.Subject.CommonName, "client.") || !strings.HasSuffix(cert.Subject.CommonName, ".norca") {
		return false
	}
	return trustedBy(cert, cs.trusted) || trustedBy(cert, cs.others)
}

// sendPair writes the pair. mark is the file that says that a service has to restart, if one does.
func (cs *caCopies) sendPair(c *caCopy, mark string) error {
	p := c.pair
	if err := c.files().writePair(p, c.file.path, cs.cli.certPEM, cs.cli.keyPEM, mark); err != nil {
		return fmt.Errorf("%s and its key cannot be written: %w", p.cert.path, err)
	}
	p.lacks, p.sent = "", true
	return nil
}

// strictWindows makes an empty file that only the owner of the CA file, the administrators and the
// system can open. It has these rights from its first moment, as a file that is open already does
// not see a later list.
const strictWindows = `$owner = (Get-Item -Force -LiteralPath $ca).GetAccessControl('Owner').GetOwner([Security.Principal.SecurityIdentifier]).Value
$acl = New-Object Security.AccessControl.FileSecurity
$acl.SetAccessRuleProtection($true, $false)
foreach ($sid in @($owner, 'S-1-5-32-544', 'S-1-5-18') | Select-Object -Unique) {
  $acl.AddAccessRule((New-Object Security.AccessControl.FileSystemAccessRule((New-Object Security.Principal.SecurityIdentifier($sid)), 'FullControl', 'Allow')))
}
(New-Object IO.FileStream($key, [IO.FileMode]::CreateNew, [Security.AccessControl.FileSystemRights]::Write, [IO.FileShare]::None, 4096, [IO.FileOptions]::None, $acl)).Close()
New-Item -ItemType File -Path $cert | Out-Null
foreach ($file in @($key, $cert)) {
  if ((Get-Item -Force -LiteralPath $file).GetAccessControl('Owner').GetOwner([Security.Principal.SecurityIdentifier]).Value -ne $owner) {
    icacls $file /setowner ('*' + $owner) /q | Out-Null
    if ($LASTEXITCODE) { throw 'the CA file there belongs to somebody else, and the pair cannot get its owner' }
  }
}`

// pairPlaces makes the places of the upload on Windows.
func (m remoteFiles) pairPlaces(ca, cert, key string) error {
	cmd := holdWindows + m.hold(key) + "$ca = " + m.quote(ca) + "; $cert = " + m.quote(cert) + "; $key = " + m.quote(key) + "\n" + strictWindows +
		"\n" + sameRights("$ca", "$cert")
	if out, err := connector.Change(m.conn, "files beside "+ca+" are made", cmd); err != nil {
		return fmt.Errorf("%w (output: %s)", err, strings.TrimSpace(out))
	}
	return nil
}

// swapPosix puts the pair in its place. The key goes first when there is an old one, so nobody finds
// the new certificate with the old key. What fails brings the old pair back. The pair gets the owner
// of the CA file, which has to be a file for that: a link could name the file of somebody else.
const swapPosix = `norca_staged=
norca_moved=
norca_end() {
  if [ "$norca_moved" = yes ]; then
    for norca_file in "$norca_key" "$norca_cert"; do
      if [ ! -e "norca-old/$norca_file" ] || norca_put "norca-old/$norca_file"; then rm -f "../$norca_file$norca_kept"; fi
    done
  fi
  cd /
  if [ -n "$norca_staged" ]; then norca_unstage "$norca_dir" "$norca_stage" || :; fi
  rm -rf "$norca_up"
}
trap norca_end EXIT
norca_owner=$(norca_in "$norca_ca_dir"; set -f; set -- $(ls -ldn "./$norca_ca"); case $1 in -*) echo "$3:$4" ;; esac)
[ -n "$norca_owner" ] || norca_fail 'the CA file there is a link now, or no file'
norca_staged=yes
norca_stage "$norca_dir" "$norca_stage"
norca_make() {
  ( set -C; : >"norca-new/$2" )
  chmod "$3" "norca-new/$2"
  cat "$norca_up/$1" >"norca-new/$2"
  norca_give "$norca_owner" "norca-new/$2" 'the CA file there belongs to somebody else, and the pair cannot get its owner'
  chcon --reference="$norca_ca_dir/$norca_ca" "norca-new/$2" 2>/dev/null || :
}
norca_make key "$norca_key" 0600
norca_make cert "$norca_cert" 0644
for norca_file in "$norca_key" "$norca_cert"; do
  if [ "$norca_whole" != yes ] && norca_there "$norca_file$norca_kept"; then norca_pin "$norca_file$norca_kept" "norca-old/$norca_file"
  elif norca_there "$norca_file"; then norca_pin "$norca_file" "norca-old/$norca_file"; fi
done
norca_moved=yes
for norca_file in "$norca_key" "$norca_cert"; do
  if [ -e "norca-old/$norca_file" ]; then
    ln "norca-old/$norca_file" "norca-new/$norca_file$norca_kept" 2>/dev/null || cp -p "norca-old/$norca_file" "norca-new/$norca_file$norca_kept"
    norca_put "norca-new/$norca_file$norca_kept"
  fi
done
if [ -n "$norca_mark" ]; then norca_set_mark "$norca_mark_dir" "$norca_mark"; fi
if norca_there "$norca_key"; then
  norca_put "norca-new/$norca_key"
  norca_put "norca-new/$norca_cert"
else
  norca_put "norca-new/$norca_cert"
  norca_put "norca-new/$norca_key"
fi
norca_moved=done
rm -f "../$norca_key$norca_kept" "../$norca_cert$norca_kept"`

//nolint:gosec // G101: a script about the file of a key, not a credential
const swapWindows = `$pair = @($key, $cert)
if ($whole) { foreach ($file in $pair) { if (Test-Path -LiteralPath ($file + $kept)) { Remove-Item -Force -LiteralPath ($file + $kept) } } }
if ($mark) { New-Item -Force -ItemType File -Path $mark | Out-Null }
try {
  foreach ($file in $pair) {
    if ((Test-Path -LiteralPath $file) -and -not (Test-Path -LiteralPath ($file + $kept))) { Move-Item -LiteralPath $file -Destination ($file + $kept) }
  }
  Move-Item -Force -LiteralPath $upKey -Destination $key
  Move-Item -Force -LiteralPath $upCert -Destination $cert
} catch {
  $why = $_
  foreach ($file in $pair) { if (Test-Path -LiteralPath ($file + $kept)) { Move-Item -Force -LiteralPath ($file + $kept) -Destination $file } }
  throw $why
}
foreach ($file in $pair) { if (Test-Path -LiteralPath ($file + $kept)) { Remove-Item -Force -LiteralPath ($file + $kept) } }`

// writePair puts the pair in its place. The old one is there under other names only until the new one
// is in its place.
func (m remoteFiles) writePair(p *pairCopy, ca string, certPEM, keyPEM []byte, mark string) error {
	if m.windows {
		return m.writePairWindows(p, ca, certPEM, keyPEM, mark)
	}
	dir, key := place(p.key.path)
	certDir, cert := place(p.cert.path)
	if certDir != dir {
		return errors.New("the certificate and the key are not in one directory. Run the command again")
	}
	up, err := m.upload(uploadPart{"key", keyPEM}, uploadPart{"cert", certPEM})
	if err != nil {
		return err
	}
	caDir, caName := place(ca)
	markDir, markName := place(mark)
	whole := "no"
	if p.whole {
		whole = "yes"
	}
	cmd := safePosix + m.vars([2]string{"ca_dir", caDir}, [2]string{"ca", caName}, [2]string{"dir", dir}, [2]string{"cert", cert}, [2]string{"key", key},
		[2]string{"up", up}, [2]string{"mark_dir", markDir}, [2]string{"mark", markName}, [2]string{"kept", keptSuffix}, [2]string{"whole", whole},
		[2]string{"stage", key + uploadSuffix + callName()}) + swapPosix
	if out, err := connector.Change(m.conn, p.cert.path+" and its key are written", cmd); err != nil {
		return errors.Join(fmt.Errorf("%w (output: %s)", err, strings.TrimSpace(out)), m.removeUpload(up))
	}
	return nil
}

func (m remoteFiles) writePairWindows(p *pairCopy, ca string, certPEM, keyPEM []byte, mark string) error {
	id := uploadSuffix + callName()
	upCert, upKey := p.cert.path+id, p.key.path+id
	err := m.pairPlaces(ca, upCert, upKey)
	if err == nil {
		err = m.conn.CopyFile(bytes.NewReader(keyPEM), upKey, 0o600)
	}
	if err == nil {
		err = m.conn.CopyFile(bytes.NewReader(certPEM), upCert, 0o600)
	}
	if err == nil {
		err = m.swapPair(p, upCert, upKey, mark)
	}
	if err != nil {
		return errors.Join(err, m.remove(upKey), m.remove(upCert))
	}
	return nil
}

func (m remoteFiles) swapPair(p *pairCopy, upCert, upKey, mark string) error {
	var cmd strings.Builder
	cmd.WriteString(holdWindows + m.hold(p.key.path))
	for _, v := range [][2]string{{"cert", p.cert.path}, {"key", p.key.path}, {"upCert", upCert}, {"upKey", upKey}, {"mark", mark}, {"kept", keptSuffix}} {
		fmt.Fprintf(&cmd, "$%s = %s; ", v[0], m.quote(v[1]))
	}
	fmt.Fprintf(&cmd, "$whole = $%t\n%s", p.whole, swapWindows)
	if out, err := connector.Change(m.conn, p.cert.path+" and its key are written", cmd.String()); err != nil {
		return fmt.Errorf("%w (output: %s)", err, strings.TrimSpace(out))
	}
	return nil
}
