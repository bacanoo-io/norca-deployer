// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"bytes"
	"crypto/x509"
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
	p, files := c.pair, c.files()
	files.clean(p.cert.path, p.key.path)
	id := ".norca-" + callName()
	upCert, upKey := p.cert.path+id, p.key.path+id
	err := files.pairPlaces(c.file.path, upCert, upKey)
	if err == nil {
		err = c.conn.CopyFile(bytes.NewReader(cs.cli.keyPEM), upKey, 0o600)
	}
	if err == nil {
		err = c.conn.CopyFile(bytes.NewReader(cs.cli.certPEM), upCert, 0o600)
	}
	if err == nil {
		err = files.swapPair(p, c.file.path, upCert, upKey, mark)
	}
	if err != nil {
		return errors.Join(fmt.Errorf("%s and its key cannot be written: %w", p.cert.path, err), files.remove(upKey), files.remove(upCert))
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

// pairPlaces makes the places of the upload on Windows. Elsewhere, the upload has its mode from the
// start.
func (m remoteFiles) pairPlaces(ca, cert, key string) error {
	if !m.windows {
		return nil
	}
	cmd := windowsStops + "$ca = " + m.quote(ca) + "; $cert = " + m.quote(cert) + "; $key = " + m.quote(key) + "\n" + strictWindows +
		"\n" + sameRights("$ca", "$cert")
	if out, err := connector.Change(m.conn, "files beside "+ca+" are made", cmd); err != nil {
		return fmt.Errorf("%w (output: %s)", err, strings.TrimSpace(out))
	}
	return nil
}

// swapPosix puts the pair in its place. The key goes first when there is an old one, so nobody finds
// the new certificate with the old key. What fails brings the old pair back.
const swapPosix = `set -e
norca_done=
norca_end() {
  rm -f "$norca_up_cert" "$norca_up_key"
  if [ -z "$norca_done" ]; then
    for norca_file in "$norca_key" "$norca_cert"; do
      if [ "$norca_file$norca_kept" -ef "$norca_file" ]; then rm -f "$norca_file$norca_kept" # two names of one file
      elif [ -e "$norca_file$norca_kept" ]; then mv -f "$norca_file$norca_kept" "$norca_file"; fi
    done
  fi
}
norca_ids() ( set -f; set -- $(ls -ldn "$1"); echo "$3:$4" )
trap 'rm -f "$norca_up_cert" "$norca_up_key"' EXIT
norca_owner=$(norca_ids "$norca_ca")
for norca_file in "$norca_up_key" "$norca_up_cert"; do
  if [ "$(norca_ids "$norca_file")" != "$norca_owner" ]; then
    chown "$norca_owner" "$norca_file" || { echo 'the CA file there belongs to somebody else, and the pair cannot get its owner' >&2; exit 1; }
  fi
  chcon --reference="$norca_ca" "$norca_file" 2>/dev/null || :
done
chmod 0600 "$norca_up_key"
chmod 0644 "$norca_up_cert"
if [ "$norca_whole" = yes ]; then rm -f "$norca_key$norca_kept" "$norca_cert$norca_kept"; fi
trap norca_end EXIT
for norca_file in "$norca_key" "$norca_cert"; do
  if [ -e "$norca_file" ] && [ ! -e "$norca_file$norca_kept" ]; then
    ln "$norca_file" "$norca_file$norca_kept" 2>/dev/null || cp -p "$norca_file" "$norca_file$norca_kept"
  fi
done
if [ -n "$norca_mark" ]; then rm -f "$norca_mark"; ( set -C; : >"$norca_mark" ); fi
if [ -e "$norca_key" ]; then
  mv -f "$norca_up_key" "$norca_key"
  mv -f "$norca_up_cert" "$norca_cert"
else
  mv -f "$norca_up_cert" "$norca_cert"
  mv -f "$norca_up_key" "$norca_key"
fi
norca_done=yes
rm -f "$norca_key$norca_kept" "$norca_cert$norca_kept"`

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

// swapPair puts the upload in the place of the pair. The old pair is there under other names only
// until the new one is in its place.
func (m remoteFiles) swapPair(p *pairCopy, ca, upCert, upKey, mark string) error {
	var cmd strings.Builder
	if m.windows {
		cmd.WriteString(windowsStops)
		for _, v := range [][2]string{{"cert", p.cert.path}, {"key", p.key.path}, {"upCert", upCert}, {"upKey", upKey}, {"mark", mark}, {"kept", keptSuffix}} {
			fmt.Fprintf(&cmd, "$%s = %s; ", v[0], m.quote(v[1]))
		}
		fmt.Fprintf(&cmd, "$whole = $%t\n%s", p.whole, swapWindows)
	} else {
		whole := "no"
		if p.whole {
			whole = "yes"
		}
		for _, v := range [][2]string{{"ca", ca}, {"cert", p.cert.path}, {"key", p.key.path}, {"up_cert", upCert}, {"up_key", upKey},
			{"mark", mark}, {"kept", keptSuffix}, {"whole", whole}} {
			fmt.Fprintf(&cmd, "norca_%s=%s\n", v[0], m.quote(v[1]))
		}
		cmd.WriteString(swapPosix)
	}
	if out, err := connector.Change(m.conn, p.cert.path+" and its key are written", cmd.String()); err != nil {
		return fmt.Errorf("%w (output: %s)", err, strings.TrimSpace(out))
	}
	return nil
}
