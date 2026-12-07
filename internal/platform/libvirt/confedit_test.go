// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package libvirt

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
)

const qemuFile = "/etc/libvirt/qemu.conf"

// shippedQEMU is a fragment of the qemu.conf a package ships: every managed
// key commented out.
const shippedQEMU = `# Defaults for the QEMU driver.

#migrate_tls_force = 0

# The address migrations listen on.
#migration_address = "0.0.0.0"

#migration_port_min = 49152
#migration_port_max = 49215
`

func shipped() []Default {
	return []Default{
		{qemuFile, "migrate_tls_force", "0", false},
		{qemuFile, "migration_address", "0.0.0.0", false},
		{qemuFile, "migration_port_min", "49152", false},
		{qemuFile, "migration_port_max", "49215", false},
	}
}

func TestEditKeysAbsentAppends(t *testing.T) {
	out, rec, err := EditKeys([]byte(shippedQEMU), qemuFile, []Key{{"migration_port_min", "50000"}}, shipped(), nil)
	if err != nil {
		t.Fatal(err)
	}
	want := shippedQEMU + "\n# managed by norca-deployer\nmigration_port_min = 50000\n"
	if string(out) != want {
		t.Fatalf("out:\n%s\nwant:\n%s", out, want)
	}
	if !strings.Contains(string(out), "#migration_port_min = 49152\n") {
		t.Error("the commented line changed")
	}
	if !reflect.DeepEqual(rec, []RecordedKey{{File: qemuFile, Key: "migration_port_min", Written: "migration_port_min = 50000"}}) {
		t.Fatalf("rec: %+v", rec)
	}
}

func TestEditKeysReplacesShippedDefault(t *testing.T) {
	in := "a = 1\nmigrate_tls_force = 0\nb = 2\n"
	out, rec, err := EditKeys([]byte(in), qemuFile, []Key{{"migrate_tls_force", "1"}}, shipped(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if string(out) != "a = 1\nmigrate_tls_force = 1\nb = 2\n" {
		t.Fatalf("out: %q", out)
	}
	if !reflect.DeepEqual(rec, []RecordedKey{{File: qemuFile, Key: "migrate_tls_force", HadActive: true, Previous: "migrate_tls_force = 0", Written: "migrate_tls_force = 1"}}) {
		t.Fatalf("rec: %+v", rec)
	}
}

// Review Focus 1: spacing, quotes and a trailing comment do not hide the
// shipped default.
func TestEditKeysShippedDefaultSpellings(t *testing.T) {
	tests := []struct {
		line string
		key  Key
		prev string
	}{
		{"migration_port_min=49152", Key{"migration_port_min", "50000"}, "migration_port_min=49152"},
		{"migration_port_min = 49152 # x", Key{"migration_port_min", "50000"}, "migration_port_min = 49152 # x"},
		{"  migration_port_min\t=\t49152", Key{"migration_port_min", "50000"}, "  migration_port_min\t=\t49152"},
		{"migration_address = '0.0.0.0'", Key{"migration_address", `"10.1.2.3"`}, "migration_address = '0.0.0.0'"},
		{`migration_address = "0.0.0.0"`, Key{"migration_address", `"10.1.2.3"`}, `migration_address = "0.0.0.0"`},
		{`migration_address = "0.0.0.0" # any`, Key{"migration_address", `"10.1.2.3"`}, `migration_address = "0.0.0.0" # any`},
	}
	for _, tt := range tests {
		out, rec, err := EditKeys([]byte(tt.line+"\n"), qemuFile, []Key{tt.key}, shipped(), nil)
		if err != nil {
			t.Errorf("%q: %v", tt.line, err)
			continue
		}
		if string(out) != tt.key.Name+" = "+tt.key.Value+"\n" {
			t.Errorf("%q: out %q", tt.line, out)
		}
		if len(rec) != 1 || !rec[0].HadActive || rec[0].Previous != tt.prev {
			t.Errorf("%q: rec %+v", tt.line, rec)
		}
	}
	// A '#' inside quotes is not a comment.
	_, _, err := EditKeys([]byte("migration_address = \"a#b\"\n"), qemuFile, []Key{{"migration_address", `"10.1.2.3"`}}, shipped(), nil)
	if ce, ok := errors.AsType[*ConflictError](err); !ok || ce.Value != `"a#b"` {
		t.Errorf("hash in quotes: %v", err)
	}
	// The wanted value, spelled differently, is left alone.
	out, rec, err := EditKeys([]byte("migration_address='10.1.2.3'\n"), qemuFile, []Key{{"migration_address", `"10.1.2.3"`}}, shipped(), nil)
	if err != nil || len(rec) != 0 || string(out) != "migration_address='10.1.2.3'\n" {
		t.Errorf("wanted spelled otherwise: %q %+v %v", out, rec, err)
	}
}

func TestEditKeysConflict(t *testing.T) {
	_, _, err := EditKeys([]byte("migration_port_min = 50100\n"), qemuFile, []Key{{"migration_port_min", "50000"}}, shipped(), nil)
	if _, ok := errors.AsType[*ConflictError](err); !ok {
		t.Fatalf("err: %v", err)
	}
	want := qemuFile + ": migration_port_min is set to 50100, neither the shipped default nor the deployer's; remove it or set it yourself to 50000"
	if err.Error() != want {
		t.Fatalf("message:\n%s\nwant:\n%s", err, want)
	}
}

func TestEditKeysIdempotent(t *testing.T) {
	keys := []Key{{"migrate_tls_force", "1"}, {"migration_port_min", "50000"}, {"migration_address", `"10.1.2.3"`}}
	first, rec, err := EditKeys([]byte(shippedQEMU+"migrate_tls_force = 0\n"), qemuFile, keys, shipped(), nil)
	if err != nil || len(rec) != 3 {
		t.Fatalf("first: %v %+v", err, rec)
	}
	second, rec, err := EditKeys(first, qemuFile, keys, shipped(), nil)
	if err != nil || len(rec) != 0 || string(second) != string(first) {
		t.Fatalf("second: %v %+v\n%s\nvs\n%s", err, rec, second, first)
	}
}

func TestRestoreKeys(t *testing.T) {
	in := shippedQEMU + "migrate_tls_force = 0\n"
	keys := []Key{{"migrate_tls_force", "1"}, {"migration_port_min", "50000"}, {"migration_address", `"10.1.2.3"`}}
	out, rec, err := EditKeys([]byte(in), qemuFile, keys, shipped(), nil)
	if err != nil {
		t.Fatal(err)
	}
	back, notes := RestoreKeys(out, rec)
	if string(back) != in || len(notes) != 0 {
		t.Fatalf("restored:\n%q\nwant:\n%q\nnotes %v", back, in, notes)
	}
}

// Every spelling of the shipped default, with CRLF lines and without a
// final newline, comes back byte for byte.
func TestRestoreKeysRoundTripSpellings(t *testing.T) {
	lines := []string{
		"migration_port_min=49152",
		"migration_port_min = 49152 # x",
		"  migration_port_min\t=\t49152",
		"migration_address = '0.0.0.0'",
		`migration_address = "0.0.0.0"  # any`,
	}
	keys := []Key{{"migration_port_min", "50000"}, {"migration_address", `"10.1.2.3"`}}
	for _, line := range lines {
		for _, tail := range []string{"\n", "", "\r\n"} {
			in := "# head\r\n" + line + "\r\n" + "#migrate_tls_force = 0"
			if tail == "\n" {
				in = "# head\n" + line + "\n#migrate_tls_force = 0\n"
			} else {
				in += tail
			}
			out, rec, err := EditKeys([]byte(in), qemuFile, keys, shipped(), nil)
			if err != nil {
				t.Fatalf("%q: %v", in, err)
			}
			// The file has one of the two keys active; the other is appended.
			if len(rec) != 2 {
				t.Fatalf("%q: rec %+v", in, rec)
			}
			if strings.Contains(tail, "\r") && strings.Contains(strings.ReplaceAll(string(out), "\r\n", ""), "\n") {
				t.Errorf("%q: a bare LF in a CRLF file: %q", in, out)
			}
			back, notes := RestoreKeys(out, rec)
			if string(back) != in || len(notes) != 0 {
				t.Errorf("round trip of %q:\n got %q\nnotes %v", in, back, notes)
			}
		}
	}
}

// What the operator changed after the edit stays.
func TestRestoreKeysOperatorChangeLeftAlone(t *testing.T) {
	in := "migrate_tls_force = 0\n"
	out, rec, err := EditKeys([]byte(in), qemuFile, []Key{{"migrate_tls_force", "1"}, {"migration_port_min", "50000"}}, shipped(), nil)
	if err != nil {
		t.Fatal(err)
	}
	changed := strings.NewReplacer("migrate_tls_force = 1", "migrate_tls_force = 1 # mine", "migration_port_min = 50000", "migration_port_min = 51000").Replace(string(out))
	back, notes := RestoreKeys([]byte(changed), rec)
	if string(back) != changed {
		t.Fatalf("an operator change was overwritten:\n%s", back)
	}
	if len(notes) != 2 || !strings.Contains(notes[0], "migrate_tls_force") || !strings.Contains(notes[1], "migration_port_min") {
		t.Fatalf("notes: %v", notes)
	}
}

func TestEditKeysDuplicateRefused(t *testing.T) {
	in := "migration_port_min = 49152\n# x\nmigration_port_min = 50100\n"
	_, _, err := EditKeys([]byte(in), qemuFile, []Key{{"migration_port_min", "50000"}}, shipped(), nil)
	ce, ok := errors.AsType[*ConflictError](err)
	if !ok || !reflect.DeepEqual(ce.Lines, []int{1, 3}) {
		t.Fatalf("err: %v", err)
	}
	for _, s := range []string{qemuFile, "migration_port_min", "1, 3", "50100"} {
		if !strings.Contains(err.Error(), s) {
			t.Errorf("message lacks %q: %v", s, err)
		}
	}
}

func TestEditKeysDuplicateAllowed(t *testing.T) {
	in := "migration_port_min = 49152\nmigration_port_min=50000\nmigration_port_min = 49152 # again\n"
	out, rec, err := EditKeys([]byte(in), qemuFile, []Key{{"migration_port_min", "50000"}}, shipped(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if string(out) != "migration_port_min = 50000\nmigration_port_min=50000\nmigration_port_min = 50000\n" || len(rec) != 2 {
		t.Fatalf("out %q rec %+v", out, rec)
	}
	back, notes := RestoreKeys(out, rec)
	if string(back) != in || len(notes) != 0 {
		t.Fatalf("restored %q notes %v", back, notes)
	}
}

func TestAddRemoveToken(t *testing.T) {
	const file = "/etc/conf.d/libvirtd"
	tests := []struct{ name, in, added string }{
		{"quoted", "# opts\nLIBVIRTD_OPTS=\"--verbose\"\n", "# opts\nLIBVIRTD_OPTS=\"--verbose --listen\"\n"},
		{"empty operator line", "# opts\nLIBVIRTD_OPTS=\"\"\n", "# opts\nLIBVIRTD_OPTS=\"--listen\"\n"},
		{"single quotes and comment", "LIBVIRTD_OPTS='--verbose'  # x\n", "LIBVIRTD_OPTS='--verbose --listen'  # x\n"},
		{"bare", "LIBVIRTD_OPTS=--verbose\n", "LIBVIRTD_OPTS=\"--verbose --listen\"\n"},
		{"bare with comment, CRLF", "LIBVIRTD_OPTS=--verbose # y\r\n", "LIBVIRTD_OPTS=\"--verbose --listen\" # y\r\n"},
		{"no final newline", "LIBVIRTD_OPTS=\"-v\"", "LIBVIRTD_OPTS=\"-v --listen\""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, rec := AddToken([]byte(tt.in), file, "LIBVIRTD_OPTS", "--listen")
			if rec == nil || string(out) != tt.added {
				t.Fatalf("add: %q %+v", out, rec)
			}
			if rec.Previous == "" {
				t.Fatalf("an existing line is recorded as appended: %+v", rec)
			}
			back, note := RemoveToken(out, *rec)
			if string(back) != tt.in || note != "" {
				t.Fatalf("remove: %q %q", back, note)
			}
		})
	}

	// A missing key (only commented out) is appended, and removed again.
	shippedConf := "# comment\n#LIBVIRTD_OPTS=\"--listen\"\n"
	out, rec := AddToken([]byte(shippedConf), file, "LIBVIRTD_OPTS", "--listen")
	if rec == nil || rec.Previous != "" || !strings.Contains(string(out), "\nLIBVIRTD_OPTS=\"--listen\"\n") {
		t.Fatalf("append: %q %+v", out, rec)
	}
	if back, note := RemoveToken(out, *rec); string(back) != shippedConf || note != "" {
		t.Fatalf("remove appended: %q %q", back, note)
	}

	// Already there: unchanged, not recorded.
	has := "LIBVIRTD_OPTS=\"--listen --verbose\"\n"
	out, rec = AddToken([]byte(has), file, "LIBVIRTD_OPTS", "--listen")
	if rec != nil || string(out) != has {
		t.Fatalf("present: %q %+v", out, rec)
	}

	// An operator change after the edit stays.
	out, rec = AddToken([]byte("LIBVIRTD_OPTS=\"-v\"\n"), file, "LIBVIRTD_OPTS", "--listen")
	changed := strings.Replace(string(out), "-v", "-vv", 1)
	back, note := RemoveToken([]byte(changed), *rec)
	if string(back) != changed || !strings.Contains(note, "LIBVIRTD_OPTS") {
		t.Fatalf("changed: %q %q", back, note)
	}
}

// Review Focus 2: the wanted value changes between applies. The line of the
// first apply is the deployer's own: replaced, with the operator's original
// line still recorded.
func TestEditKeysValueChangeOnReapply(t *testing.T) {
	in := shippedQEMU + "migration_port_min=49152 # mine\n"
	k1 := []Key{{"migration_port_min", "50000"}, {"migration_address", `"10.1.2.3"`}}
	out1, rec1, err := EditKeys([]byte(in), qemuFile, k1, shipped(), nil)
	if err != nil {
		t.Fatal(err)
	}
	k2 := []Key{{"migration_port_min", "50100"}, {"migration_address", `"10.1.2.4"`}}
	if _, _, err := EditKeys(out1, qemuFile, k2, shipped(), nil); err == nil {
		t.Fatal("without the prior record the deployer's own line is a conflict")
	}
	out2, rec2, err := EditKeys(out1, qemuFile, k2, shipped(), rec1)
	if err != nil {
		t.Fatalf("value change refused: %v", err)
	}
	if !strings.Contains(string(out2), "migration_port_min = 50100\n") || !strings.Contains(string(out2), `migration_address = "10.1.2.4"`) {
		t.Fatalf("out:\n%s", out2)
	}
	if rec2[0].Previous != "migration_port_min=49152 # mine" || !rec2[0].HadActive || rec2[0].Written != "migration_port_min = 50100" {
		t.Fatalf("rec2: %+v", rec2)
	}
	merged := MergeRecords(rec1, rec2)
	back, notes := RestoreKeys(out2, merged)
	if string(back) != in || len(notes) != 0 {
		t.Fatalf("restored %q notes %v", back, notes)
	}
	// A repeated restore leaves the file and says nothing.
	again, notes := RestoreKeys(back, merged)
	if string(again) != in || len(notes) != 0 {
		t.Fatalf("second restore %q notes %v", again, notes)
	}
}

// An apply without a change leaves the merged record byte-identical.
func TestMergeRecordsNoChange(t *testing.T) {
	keys := []Key{{"migration_port_min", "50000"}, {"migrate_tls_force", "1"}}
	out, rec1, err := EditKeys([]byte(shippedQEMU+"migrate_tls_force = 0\n"), qemuFile, keys, shipped(), nil)
	if err != nil {
		t.Fatal(err)
	}
	_, rec2, err := EditKeys(out, qemuFile, keys, shipped(), rec1)
	if err != nil || len(rec2) != 0 {
		t.Fatalf("second apply: %v %+v", err, rec2)
	}
	before, _ := json.Marshal(rec1)
	after, _ := json.Marshal(MergeRecords(rec1, rec2))
	if string(before) != string(after) {
		t.Fatalf("record changed:\n%s\n%s", before, after)
	}
	toks := []RecordedToken{{File: "f", Key: "K", Token: "--listen", Written: "w"}}
	if got := MergeTokens(toks, nil); !reflect.DeepEqual(got, toks) {
		t.Fatalf("tokens: %+v", got)
	}
	got := MergeTokens(toks, []RecordedToken{{File: "f", Key: "K", Token: "--listen", Previous: "p", Written: "w2"}})
	if len(got) != 1 || got[0].Previous != "p" || got[0].Written != "w2" {
		t.Fatalf("token merge: %+v", got)
	}
}

// A shipped-valued line the operator adds between applies is recorded as
// its own entry; removal restores both lines.
func TestMergeRecordsNewLineBetweenApplies(t *testing.T) {
	keys := []Key{{"migration_port_min", "50000"}}
	in1 := "migration_port_min = 49152\n"
	out1, rec1, err := EditKeys([]byte(in1), qemuFile, keys, shipped(), nil)
	if err != nil {
		t.Fatal(err)
	}
	in2 := string(out1) + "migration_port_min = 49152 # new\n"
	out2, rec2, err := EditKeys([]byte(in2), qemuFile, keys, shipped(), rec1)
	if err != nil || len(rec2) != 1 || rec2[0].Previous != "migration_port_min = 49152 # new" {
		t.Fatalf("second apply: %v %+v", err, rec2)
	}
	merged := MergeRecords(rec1, rec2)
	if len(merged) != 2 || merged[0].Previous != "migration_port_min = 49152" {
		t.Fatalf("merged: %+v", merged)
	}
	back, notes := RestoreKeys(out2, merged)
	if want := in1 + "migration_port_min = 49152 # new\n"; string(back) != want || len(notes) != 0 {
		t.Fatalf("restored %q notes %v", back, notes)
	}
}

// The options the operator set between two applies stay when the token is
// removed: the later apply's record is the line as the operator left it
// (doc/errors.md 6.3).
func TestRemoveTokenKeepsTheOptionsOfTheOperator(t *testing.T) {
	const file = "/etc/default/libvirtd"
	out, rec1 := AddToken([]byte("LIBVIRTD_OPTS=\"\"\n"), file, "LIBVIRTD_OPTS", "--listen")
	if rec1 == nil || string(out) != "LIBVIRTD_OPTS=\"--listen\"\n" {
		t.Fatalf("first apply: %q %+v", out, rec1)
	}
	// The operator replaces the options with their own.
	out, rec2 := AddToken([]byte("LIBVIRTD_OPTS=\"-v\"\n"), file, "LIBVIRTD_OPTS", "--listen")
	if rec2 == nil {
		t.Fatalf("second apply: %q", out)
	}
	merged := MergeTokens([]RecordedToken{*rec1}, []RecordedToken{*rec2})
	if len(merged) != 1 {
		t.Fatalf("merged %+v", merged)
	}
	got, note := RemoveToken(out, merged[0])
	if string(got) != "LIBVIRTD_OPTS=\"-v\"\n" || note != "" {
		t.Fatalf("after the removal %q (note %q), want the operator's -v", got, note)
	}
}
