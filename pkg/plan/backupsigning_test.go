// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"reflect"
	"strings"
	"testing"
)

func TestBackupSigningFormats(t *testing.T) {
	want := &BackupSigningConfig{KeyFile: "keys/backup.pem", TrustedKeys: []string{"keys/one.pub", "keys/two.pub"}}
	for format, text := range map[Format]string{
		FormatYAML: `
backup:
  signing:
    key_file: keys/backup.pem
    trusted_keys: [keys/one.pub, keys/two.pub]
inventory: {masters: [{host: 10.0.0.1}]}
`,
		FormatHCL: `
backup {
  signing {
    key_file     = "keys/backup.pem"
    trusted_keys = ["keys/one.pub", "keys/two.pub"]
  }
}
inventory {
  masters {
    host = "10.0.0.1"
  }
}
`,
	} {
		p, err := Parse([]byte(text), format, t.TempDir())
		if err != nil {
			t.Fatalf("%s: %v", format, err)
		}
		if !reflect.DeepEqual(p.Backup.Signing, want) {
			t.Errorf("%s: %+v, want %+v", format, p.Backup.Signing, want)
		}
	}
}

// The keys are files next to the plan: a key in the plan itself is refused,
// without a part of it in the error.
func TestBackupSigningValidate(t *testing.T) {
	for want, s := range map[string]*BackupSigningConfig{
		"": {KeyFile: "keys/backup.pem", TrustedKeys: []string{"one.pub"}},
		"backup.signing.key_file must be the path of a file":     {KeyFile: "-----BEGIN PRIVATE KEY-----\nabc\n-----END PRIVATE KEY-----"},
		"backup.signing.trusted_keys must be the paths of files": {TrustedKeys: []string{"one.pub", "-----BEGIN PUBLIC KEY-----\nabc"}},
		"backup.signing.trusted_keys: an entry is empty":         {TrustedKeys: []string{""}},
	} {
		p := validPlan()
		p.Backup = &BackupConfig{
			Enabled: true, Destination: BackupDestinationConfig{Name: "nas", Type: "directory", Path: "/srv"},
			Encryption: BackupEncryptionConfig{Recipients: []string{goodRecipient}}, Signing: s,
		}
		err := p.Validate()
		if want == "" {
			if err != nil {
				t.Errorf("a good block: %v", err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "abc") {
			t.Errorf("got %v, want %q", err, want)
		}
	}
}

// The recipients are the only key of the encryption: Norca makes no age key, so a plan that asks
// for one must not load as if it had one.
func TestBackupEncryptionMakesNoKey(t *testing.T) {
	for format, text := range map[Format]string{
		FormatYAML: "backup:\n  encryption:\n    auto_generate_age_key: true\n    recipients: [age1abc]\n",
		FormatHCL:  "backup {\n  encryption {\n    auto_generate_age_key = true\n    recipients = [\"age1abc\"]\n  }\n}\n",
	} {
		_, err := Parse([]byte(text), format, t.TempDir())
		if err == nil || !strings.Contains(err.Error(), `unknown key "auto_generate_age_key"`) {
			t.Errorf("%s: got %v", format, err)
		}
	}
}
