// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package libvirt

import (
	"io"
	"os"
	"reflect"
	"strings"
	"testing"
)

// fakeConn is a node that holds files.
type fakeConn struct{ files map[string][]byte }

func (c *fakeConn) ExecuteCommand(string) (string, error) { return "", nil }
func (c *fakeConn) CopyFile(r io.Reader, p string, _ os.FileMode) error {
	data, err := io.ReadAll(r)
	c.files[p] = data
	return err
}
func (c *fakeConn) ReadFile(p string) ([]byte, error) {
	if d, ok := c.files[p]; ok {
		return d, nil
	}
	return nil, os.ErrNotExist
}
func (c *fakeConn) FileExists(p string) (bool, error)  { _, ok := c.files[p]; return ok, nil }
func (c *fakeConn) MkdirAll(string, os.FileMode) error { return nil }
func (c *fakeConn) Close() error                       { return nil }

func TestRecordRoundTrip(t *testing.T) {
	conn := &fakeConn{files: map[string][]byte{}}
	if rec, ok, err := ReadRecord(conn); err != nil || ok || rec == nil || !reflect.DeepEqual(*rec, Record{}) {
		t.Fatalf("no record: %+v, %t, %v", rec, ok, err)
	}
	want := &Record{
		Files:  []string{"/etc/pki/CA/cacert.pem"},
		Keys:   []RecordedKey{{File: "/etc/libvirt/qemu.conf", Key: "migrate_tls_force", HadActive: true, Previous: "migrate_tls_force = 0", Written: "migrate_tls_force = 1"}},
		Tokens: []RecordedToken{{File: "/etc/conf.d/libvirtd", Key: "LIBVIRTD_OPTS", Token: "--listen", Written: `LIBVIRTD_OPTS="--listen"`}},
		Units:  []string{"virtproxyd-tls.socket"},
		CRB:    true,
		TLS:    true,
	}
	s := want.Step()
	if len(s.Files) != 1 || s.Files[0].Path != RecordPath || s.Files[0].Mode != 0o600 {
		t.Fatalf("step files: %+v", s.Files)
	}
	if len(s.Dirs) != 1 || s.Dirs[0].Path != "/var/lib/norca-deployer" || s.Dirs[0].Mode != 0o700 {
		t.Fatalf("step dirs: %+v", s.Dirs)
	}
	conn.files[RecordPath] = s.Files[0].Content
	got, ok, err := ReadRecord(conn)
	if err != nil || !ok || !reflect.DeepEqual(got, want) {
		t.Fatalf("read back: %+v, %t, %v; want %+v", got, ok, err, want)
	}

	conn.files[RecordPath] = []byte("{not json")
	if _, _, err := ReadRecord(conn); err == nil || !strings.Contains(err.Error(), RecordPath) {
		t.Fatalf("a broken record: %v", err)
	}
}
