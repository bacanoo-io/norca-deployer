// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"bytes"
	"crypto/mlkem"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

const backupYAML = `
backup:
  enabled: true
  interval: 1h
  jitter: 5m
  timeout: 20m
  retry_interval: 2m
  part_size: 16MiB
  upload_concurrency: 3
  include_keyring: false
  verify_checksum: true
  browse_cache_ttl: 10m
  approval_ttl: 12h
  destinations:
    - name: minio
      endpoint: https://s3.example:9000
      bucket: backups
      region: eu-1
      ca_file: certs/s3.pem
      sse: aws:kms
      kms_key: one
      prune: false
      auth: {type: keys, access_key: AK, secret_key: SK, session_token: ST}
    - name: aws
      type: s3
      bucket: other
      auth: {type: file, file: keys/aws, profile: norca}
      encryption: {recipients: [age1qypqxpq9qcrsszg2pvxq6rs0zqg3yyc5z5tpwxqergd3c8g7rusqmwn7f2]}
    - name: nas
      type: directory
      path: /srv
  encryption: {recipients: [age1ql3z7hjy54pw3hyww5ayyfg7zqgvc7w3j2elw8zmrj2kg5sfn9aqmcac8p]}
  retention: {keep_daily: 3, min_keep: 0, keep_failed: 2}
inventory: {masters: [{host: 10.0.0.1}]}
`

const backupHCL = `
backup {
  enabled            = true
  interval           = "1h"
  jitter             = "5m"
  timeout            = "20m"
  retry_interval     = "2m"
  part_size          = "16MiB"
  upload_concurrency = 3
  include_keyring    = false
  verify_checksum    = true
  browse_cache_ttl   = "10m"
  approval_ttl       = "12h"
  destination {
    name     = "minio"
    endpoint = "https://s3.example:9000"
    bucket   = "backups"
    region   = "eu-1"
    ca_file  = "certs/s3.pem"
    sse      = "aws:kms"
    kms_key  = "one"
    prune    = false
    auth {
      type          = "keys"
      access_key    = "AK"
      secret_key    = "SK"
      session_token = "ST"
    }
  }
  destination {
    name   = "aws"
    type   = "s3"
    bucket = "other"
    auth {
      type    = "file"
      file    = "keys/aws"
      profile = "norca"
    }
    encryption {
      recipients = ["age1qypqxpq9qcrsszg2pvxq6rs0zqg3yyc5z5tpwxqergd3c8g7rusqmwn7f2"]
    }
  }
  destination {
    name = "nas"
    type = "directory"
    path = "/srv"
  }
  encryption {
    recipients = ["age1ql3z7hjy54pw3hyww5ayyfg7zqgvc7w3j2elw8zmrj2kg5sfn9aqmcac8p"]
  }
  retention {
    keep_daily  = 3
    min_keep    = 0
    keep_failed = 2
  }
}
inventory {
  masters {
    host = "10.0.0.1"
  }
}
`

func TestBackupFormats(t *testing.T) {
	want := &BackupConfig{
		Enabled: true, Interval: "1h", Jitter: "5m", Timeout: "20m", RetryInterval: "2m", PartSize: "16MiB", UploadConcurrency: 3,
		IncludeKeyring: new(false), VerifyChecksum: new(true), BrowseCacheTTL: "10m", ApprovalTTL: "12h",
		Destinations: []BackupDestinationConfig{
			{Name: "minio", Endpoint: "https://s3.example:9000", Bucket: "backups", Region: "eu-1", CAFile: "certs/s3.pem",
				SSE: "aws:kms", KMSKey: "one", Prune: new(false),
				Auth: &BackupAuthConfig{Type: "keys", AccessKey: "AK", SecretKey: "SK", SessionToken: "ST"}},
			{Name: "aws", Type: "s3", Bucket: "other", Auth: &BackupAuthConfig{Type: "file", File: "keys/aws", Profile: "norca"},
				Encryption: &BackupEncryptionConfig{Recipients: []string{"age1qypqxpq9qcrsszg2pvxq6rs0zqg3yyc5z5tpwxqergd3c8g7rusqmwn7f2"}}},
			{Name: "nas", Type: "directory", Path: "/srv"},
		},
		Encryption: BackupEncryptionConfig{Recipients: []string{goodRecipient}},
		Retention:  &BackupRetentionConfig{KeepDaily: 3, MinKeep: new(0), KeepFailed: new(2)},
	}
	for format, text := range map[Format]string{FormatYAML: backupYAML, FormatHCL: backupHCL} {
		t.Run(string(format), func(t *testing.T) {
			p, err := Parse([]byte(text), format, t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(p.Backup, want) {
				t.Errorf("got  %+v\nwant %+v", p.Backup, want)
			}
			p.SetDefaults()
			if err := p.Validate(); err != nil {
				t.Errorf("refused: %v", err)
			}
		})
	}
}

// One block destination stays the key destination, and more of them are a list with the
// entries of destinations after them.
func TestBackupDestinationBlocks(t *testing.T) {
	const one = "  destination {\n    name = \"a\"\n    bucket = \"b\"\n  }\n"
	const two = "  destination {\n    name = \"c\"\n    bucket = \"d\"\n  }\n"
	const list = "  destinations = [{ name = \"e\", bucket = \"f\" }]\n"
	const block = "  destinations {\n    name = \"g\"\n    bucket = \"h\"\n  }\n"
	for _, tc := range []struct {
		name, text string
		single     bool
		want       []string
	}{
		{"one", one, true, []string{"a"}},
		{"two", one + two, false, []string{"a", "c"}},
		{"one and a list", one + list, true, []string{"a", "e"}},
		{"two and a list", one + two + list, false, []string{"a", "c", "e"}},
		{"two and a block of the list", one + two + block, false, []string{"a", "c", "g"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, err := Parse([]byte("inventory {\n  masters {\n    host = \"10.0.0.1\"\n  }\n}\nbackup {\n"+tc.text+"}\n"), FormatHCL, t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			var names []string
			for _, d := range p.Backup.AllDestinations() {
				names = append(names, d.Name)
			}
			if !slices.Equal(names, tc.want) || (p.Backup.Destination.Name != "") != tc.single {
				t.Errorf("got %q, destination %q", names, p.Backup.Destination.Name)
			}
		})
	}
	_, err := Parse([]byte("backup {\n"+one+"  destination {\n    nam = \"x\"\n  }\n}\n"), FormatHCL, t.TempDir())
	if err == nil || !strings.Contains(err.Error(), `unknown key "nam"`) {
		t.Errorf("a wrong key: %v", err)
	}
}

// goodRecipient is the example of the documents of age.
const goodRecipient = "age1ql3z7hjy54pw3hyww5ayyfg7zqgvc7w3j2elw8zmrj2kg5sfn9aqmcac8p"

func goodBackup(ds ...BackupDestinationConfig) *BackupConfig {
	return &BackupConfig{Enabled: true, Destinations: ds, Encryption: BackupEncryptionConfig{Recipients: []string{goodRecipient}}}
}

func s3With(mod func(d *BackupDestinationConfig)) *BackupConfig {
	d := BackupDestinationConfig{Name: "s3", Bucket: "bkt-b"}
	mod(&d)
	return goodBackup(d)
}

func auth(a BackupAuthConfig) *BackupConfig {
	return s3With(func(d *BackupDestinationConfig) { d.Auth = &a })
}

func dirWith(mod func(d *BackupDestinationConfig)) *BackupConfig {
	d := BackupDestinationConfig{Name: "nas", Type: "directory", Path: "/srv"}
	mod(&d)
	return goodBackup(d)
}

func block(mod func(b *BackupConfig)) *BackupConfig {
	b := goodBackup(BackupDestinationConfig{Name: "s3", Bucket: "bkt-b"})
	mod(b)
	return b
}

func TestBackupValidate(t *testing.T) {
	const at = "backup.destinations[s3]"
	for _, tc := range []struct {
		name string
		b    *BackupConfig
		want string // "" is a good one
	}{
		{"nothing", &BackupConfig{Enabled: true}, "backup.destination.name is required"},
		{"off", &BackupConfig{Interval: "x"}, ""},
		{"schedule and interval", block(func(b *BackupConfig) { b.Schedule, b.Interval = "0 3 * * *", "1h" }), "backup: schedule and interval cannot both be set"},
		{"interval too short", block(func(b *BackupConfig) { b.Interval = "59s" }), "backup.interval"},
		{"interval", block(func(b *BackupConfig) { b.Interval = "1m" }), ""},
		{"interval no duration", block(func(b *BackupConfig) { b.Interval = "1" }), "backup.interval"},
		{"jitter", block(func(b *BackupConfig) { b.Jitter = "-1s" }), "backup.jitter"},
		{"no jitter", block(func(b *BackupConfig) { b.Jitter = "0s" }), ""},
		{"timeout", block(func(b *BackupConfig) { b.Timeout = "0s" }), "backup.timeout"},
		{"retry", block(func(b *BackupConfig) { b.RetryInterval = "0s" }), "backup.retry_interval"},
		{"browse", block(func(b *BackupConfig) { b.BrowseCacheTTL = "-1s" }), "backup.browse_cache_ttl"},
		{"no browse cache", block(func(b *BackupConfig) { b.BrowseCacheTTL = "0s" }), ""},
		{"approval short", block(func(b *BackupConfig) { b.ApprovalTTL = "30s" }), "backup.approval_ttl"},
		{"approval long", block(func(b *BackupConfig) { b.ApprovalTTL = "169h" }), "backup.approval_ttl"},
		{"approval", block(func(b *BackupConfig) { b.ApprovalTTL = "168h" }), ""},
		{"part small", block(func(b *BackupConfig) { b.PartSize = "5MB" }), "backup.part_size"},
		{"part large", block(func(b *BackupConfig) { b.PartSize = "6GiB" }), "backup.part_size"},
		{"part no size", block(func(b *BackupConfig) { b.PartSize = "big" }), "backup.part_size"},
		{"part", block(func(b *BackupConfig) { b.PartSize = "5MiB" }), ""},
		{"uploads", block(func(b *BackupConfig) { b.UploadConcurrency = 65 }), "backup.upload_concurrency"},
		{"uploads negative", block(func(b *BackupConfig) { b.UploadConcurrency = -1 }), "backup.upload_concurrency"},
		{"uploads most", block(func(b *BackupConfig) { b.UploadConcurrency = 64 }), ""},
		{"keep", block(func(b *BackupConfig) { b.Retention = &BackupRetentionConfig{KeepWeekly: -1} }), "backup.retention.keep_weekly"},
		{"min_keep", block(func(b *BackupConfig) { b.Retention = &BackupRetentionConfig{MinKeep: new(-1)} }), "backup.retention.min_keep"},
		{"keep_failed", block(func(b *BackupConfig) { b.Retention = &BackupRetentionConfig{KeepFailed: new(-1)} }), "backup.retention.keep_failed"},

		{"no name", goodBackup(BackupDestinationConfig{Bucket: "bkt-b"}), "backup.destinations[0].name is required"},
		{"name twice", goodBackup(BackupDestinationConfig{Name: "a", Bucket: "bkt-b"}, BackupDestinationConfig{Name: "a", Bucket: "bkt-c"}), `backup: the destination "a" is given twice`},
		{"name twice in both keys", &BackupConfig{Enabled: true, Destination: BackupDestinationConfig{Name: "a", Bucket: "bkt-b"},
			Destinations: []BackupDestinationConfig{{Name: "a", Bucket: "bkt-c"}}, Encryption: BackupEncryptionConfig{Recipients: []string{goodRecipient}}}, `the destination "a" is given twice`},
		{"name with a line", goodBackup(BackupDestinationConfig{Name: "a\nb", Bucket: "bkt-b"}), "backup.destinations[0].name has a line break"},
		{"no bucket", s3With(func(d *BackupDestinationConfig) { d.Bucket = "" }), at + ".bucket is required"},
		{"type", s3With(func(d *BackupDestinationConfig) { d.Type = "ftp" }), at + `.type "ftp"`},
		{"endpoint", s3With(func(d *BackupDestinationConfig) { d.Endpoint = "ftp://h" }), at + ".endpoint"},
		{"endpoint without host", s3With(func(d *BackupDestinationConfig) { d.Endpoint = "https://" }), at + ".endpoint"},
		{"endpoint host", s3With(func(d *BackupDestinationConfig) { d.Endpoint = "h:9000" }), ""},
		{"endpoint with a login", s3With(func(d *BackupDestinationConfig) { d.Endpoint = "https://a:b@h" }), at + ".endpoint must not have a login"},
		{"host with a login", s3With(func(d *BackupDestinationConfig) { d.Endpoint = "a:b@h" }), at + ".endpoint must not have a login"},
		{"endpoint http", s3With(func(d *BackupDestinationConfig) { d.Endpoint = "http://h:9000" }), ""},
		{"sse", s3With(func(d *BackupDestinationConfig) { d.SSE = "aes" }), at + ".sse"},
		{"sse aes", s3With(func(d *BackupDestinationConfig) { d.SSE = "AES256" }), ""},
		{"kms without sse", s3With(func(d *BackupDestinationConfig) { d.KMSKey = "k" }), at + `.kms_key needs sse = "aws:kms"`},
		{"kms with aes", s3With(func(d *BackupDestinationConfig) { d.KMSKey, d.SSE = "k", "AES256" }), at + ".kms_key"},
		{"prefix", s3With(func(d *BackupDestinationConfig) { d.Prefix = "x/${name}" }), at + ".prefix"},
		{"prefix region", s3With(func(d *BackupDestinationConfig) { d.Prefix = "x/${region}" }), ""},
		{"ca text", s3With(func(d *BackupDestinationConfig) { d.CAFile = "-----BEGIN CERTIFICATE-----" }), at + ".ca_file must be the path"},
		{"ca name", goodBackup(BackupDestinationConfig{Name: "a/b", Bucket: "bkt-b", CAFile: "ca.pem"}), "with a ca_file or a login the name"},
		{"login name", goodBackup(BackupDestinationConfig{Name: "a]b", Bucket: "bkt-b", Auth: &BackupAuthConfig{Type: "file", File: "f"}}), "with a ca_file or a login the name"},
		{"any name without them", goodBackup(BackupDestinationConfig{Name: "a b", Bucket: "bkt-b"}), ""},
		{"ca case", goodBackup(BackupDestinationConfig{Name: "a", Bucket: "bkt-b", CAFile: "ca.pem"}, BackupDestinationConfig{Name: "A", Bucket: "bkt-b", CAFile: "ca.pem"}), "only in upper and lower case"},
		{"recipients of its own, empty", s3With(func(d *BackupDestinationConfig) { d.Encryption = &BackupEncryptionConfig{} }), at + ".encryption.recipients"},
		{"no recipients", &BackupConfig{Enabled: true, Destinations: []BackupDestinationConfig{{Name: "a", Bucket: "bkt-b"}}}, "backup.encryption.recipients"},
		{"recipients of its own only", &BackupConfig{Enabled: true, Destinations: []BackupDestinationConfig{
			{Name: "a", Bucket: "bkt-b", Encryption: &BackupEncryptionConfig{Recipients: []string{goodRecipient}}}}}, ""},

		// What only one line of the log of an agent would say, after the restart.
		{"bucket short", s3With(func(d *BackupDestinationConfig) { d.Bucket = "b" }), at + ".bucket"},
		{"bucket with a slash", s3With(func(d *BackupDestinationConfig) { d.Bucket = "a/b" }), at + ".bucket"},
		{"bucket of numbers", s3With(func(d *BackupDestinationConfig) { d.Bucket = "192.168.1.1" }), at + ".bucket"},
		{"bucket two points", s3With(func(d *BackupDestinationConfig) { d.Bucket = "a..b" }), at + ".bucket"},
		{"bucket as Ceph has it", s3With(func(d *BackupDestinationConfig) { d.Bucket = "Norca_Backups" }), ""},
		{"part with spaces", block(func(b *BackupConfig) { b.PartSize = " 6MiB " }), "backup.part_size"},
		{"variable in the name", goodBackup(BackupDestinationConfig{Name: "a${b", Bucket: "bkt"}), `backup.destinations[0].name must not have "${" in it`},
		{"variable in the bucket", s3With(func(d *BackupDestinationConfig) { d.Bucket = "a${b" }), at + ".bucket"},
		{"variable in the region", s3With(func(d *BackupDestinationConfig) { d.Region = "a${b" }), at + ".region"},
		{"variable in the key", s3With(func(d *BackupDestinationConfig) { d.KMSKey, d.SSE = "a${b", "aws:kms" }), at + ".kms_key"},
		{"variable in the path", dirWith(func(d *BackupDestinationConfig) { d.Path = "/srv/${b" }), "backup.destinations[nas].path"},

		{"directory", dirWith(func(*BackupDestinationConfig) {}), ""},
		{"directory relative", dirWith(func(d *BackupDestinationConfig) { d.Path = "srv" }), "backup.destinations[nas].path must be an absolute path"},
		{"directory prefix", dirWith(func(d *BackupDestinationConfig) { d.Prefix = `a\..\b` }), "backup.destinations[nas].prefix"},
		{"directory auth", dirWith(func(d *BackupDestinationConfig) { d.Auth = &BackupAuthConfig{Type: "node"} }), "backup.destinations[nas].auth is for an s3"},
		{"directory region", dirWith(func(d *BackupDestinationConfig) { d.Region = "x" }), "backup.destinations[nas].region is for an s3"},
		{"directory ca", dirWith(func(d *BackupDestinationConfig) { d.CAFile = "x" }), "backup.destinations[nas].ca_file is for an s3"},
		{"directory sse", dirWith(func(d *BackupDestinationConfig) { d.SSE = "AES256" }), "backup.destinations[nas].sse is for an s3"},
		{"directory bucket", dirWith(func(d *BackupDestinationConfig) { d.Bucket = "x" }), "backup.destinations[nas].bucket is for an s3"},

		{"node", auth(BackupAuthConfig{Type: "node"}), ""},
		{"keys", auth(BackupAuthConfig{Type: "keys", AccessKey: "a", SecretKey: "s"}), ""},
		{"file", auth(BackupAuthConfig{Type: "file", File: "f"}), ""},
		{"no type", auth(BackupAuthConfig{AccessKey: "a", SecretKey: "s"}), at + ".auth.type must be keys, file or node"},
		{"other type", auth(BackupAuthConfig{Type: "role"}), at + ".auth.type must be keys, file or node"},
		{"no access key", auth(BackupAuthConfig{Type: "keys", SecretKey: "s"}), at + ".auth.access_key is required"},
		{"no secret key", auth(BackupAuthConfig{Type: "keys", AccessKey: "a"}), at + ".auth.secret_key is required"},
		{"no file", auth(BackupAuthConfig{Type: "file"}), at + ".auth.file is required"},
		{"file with keys", auth(BackupAuthConfig{Type: "keys", AccessKey: "a", SecretKey: "s", File: "f"}), at + ".auth.file is for the type file"},
		{"profile with keys", auth(BackupAuthConfig{Type: "keys", AccessKey: "a", SecretKey: "s", Profile: "f"}), at + ".auth.profile is for the type file"},
		{"keys with file", auth(BackupAuthConfig{Type: "file", File: "f", SecretKey: "s"}), at + ".auth.secret_key is for the type keys"},
		{"keys with node", auth(BackupAuthConfig{Type: "node", SessionToken: "s"}), at + ".auth.session_token is for the type keys"},
		{"line in a key", auth(BackupAuthConfig{Type: "keys", AccessKey: "a", SecretKey: "s\nx"}), at + ".auth.secret_key has a line break"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := validPlan()
			p.Backup = tc.b
			err := p.Validate()
			switch {
			case tc.want == "" && err != nil:
				t.Errorf("refused: %v", err)
			case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
				t.Errorf("got %v, want %q", err, tc.want)
			}
		})
	}
}

// The path of a directory is one of the platform of each server.
func TestBackupValidate_Platform(t *testing.T) {
	for _, tc := range []struct {
		platform, path, want string
	}{
		{"linux", "/srv", ""},
		{"linux", `C:\b`, "10.0.0.1"},
		{"linux", `\\nas\b`, "10.0.0.1"},
		{"windows", `C:\b`, ""},
		{"windows", "C:/b", ""},
		{"windows", `\\nas\b`, ""},
		{"windows", "/srv", "10.0.0.1"},
	} {
		p := validPlan()
		p.Inventory.Masters[0].Platform = tc.platform
		p.Backup = dirWith(func(d *BackupDestinationConfig) { d.Path = tc.path })
		err := p.validateBackup()
		if (err == nil) != (tc.want == "") || err != nil && !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s on %s: %v", tc.path, tc.platform, err)
		}
	}
}

func TestBackupValidate_Recipients(t *testing.T) {
	const at, own = "backup.encryption.recipients", "backup.destinations[s3].encryption.recipients"
	hybrid := testHybridRecipient(t)
	for _, tc := range []struct {
		name string
		rs   []string
		want string // after the key, "" is good
	}{
		{"one", []string{goodRecipient}, ""},
		{"two", []string{goodRecipient, goodRecipient}, ""},
		{"of quantum computers", []string{hybrid}, ""},
		{"lines and a comment", []string{"# ops\n" + goodRecipient + "\r\n", ""}, ""},
		{"none", []string{""}, " must have an age recipient"},
		{"only a comment", []string{"# x"}, " must have an age recipient"},
		{"short", []string{"age1notakey"}, "[0] has a typing error"},
		{"one sign", []string{goodRecipient, goodRecipient[:20] + "q" + goodRecipient[21:]}, "[1] has a typing error"},
		{"space", []string{" " + goodRecipient}, "[0] is no age recipient"},
		{"space after", []string{goodRecipient + " "}, "[0] has a typing error"},
		{"upper case", []string{strings.ToUpper(goodRecipient)}, "[0] is no age recipient"},
		{"ssh", []string{"ssh-ed25519 AAAA"}, "[0] is no age recipient"},
		{"private key", []string{"AGE-SECRET-KEY-1FINDME"}, "[0] is a private key"},
		{"private key in a text", []string{" age-secret-key-1findme"}, "[0] is a private key"},
		{"any text", []string{"findme"}, "[0] is no age recipient"},
		{"plugin", []string{testBech32("age1yubikey", make([]byte, 33))}, "[0] has a typing error"},
		{"other length", []string{testBech32("age", make([]byte, 31))}, "[0] has a typing error"},
		{"no key of its form", []string{testBech32("age1pq", bytes.Repeat([]byte{255}, 1216))}, "[0] has a typing error"},
		{"both forms", []string{goodRecipient, hybrid}, " has two forms of recipients"},
	} {
		for key, b := range map[string]*BackupConfig{
			at:  block(func(b *BackupConfig) { b.Encryption.Recipients = tc.rs }),
			own: s3With(func(d *BackupDestinationConfig) { d.Encryption = &BackupEncryptionConfig{Recipients: tc.rs} }),
		} {
			p := validPlan()
			p.Backup = b
			err := p.Validate()
			switch {
			case tc.want == "" && err != nil:
				t.Errorf("%s: %v", tc.name, err)
			case tc.want != "" && (err == nil || !strings.Contains(err.Error(), key+tc.want)):
				t.Errorf("%s: got %v, want %s%s", tc.name, err, key, tc.want)
			case err != nil && strings.Contains(strings.ToLower(err.Error()), "findme"):
				t.Errorf("%s: the value is shown: %v", tc.name, err)
			}
		}
	}
}

// Nobody has the private key of a recipient in an example, so validate refuses it, and only it.
func TestExampleCluster(t *testing.T) {
	for _, format := range []Format{FormatYAML, FormatHCL} {
		dir := filepath.Join("..", "..", "examples", "nodes")
		data, err := os.ReadFile(filepath.Join(dir, "cluster."+string(format)))
		if err != nil {
			t.Fatal(err)
		}
		p, err := Parse(data, format, dir)
		if err != nil {
			t.Fatal(err)
		}
		p.Backup.Enabled = true
		if err := p.Validate(); err == nil || !strings.Contains(err.Error(), "backup.encryption.recipients[0]") {
			t.Errorf("%s: %v", format, err)
		}
		p.Backup.Encryption.Recipients = []string{goodRecipient}
		if err := p.Validate(); err != nil {
			t.Errorf("%s with a recipient: %v", format, err)
		}
	}
}

func testHybridRecipient(t *testing.T) string {
	t.Helper()
	key, err := mlkem.NewDecapsulationKey768(make([]byte, mlkem.SeedSize))
	if err != nil {
		t.Fatal(err)
	}
	return testBech32("age1pq", append(key.EncapsulationKey().Bytes(), make([]byte, 32)...))
}

// testBech32 writes what bech32Decode reads. The checksum is found by the reader.
func testBech32(prefix string, data []byte) string {
	var values []byte
	acc, bits := 0, 0
	for _, b := range data {
		acc, bits = acc<<8|int(b), bits+8
		for bits >= 5 {
			bits -= 5
			values = append(values, byte(acc>>bits&31))
		}
		acc &= 1<<bits - 1
	}
	if bits > 0 {
		values = append(values, byte(acc<<(5-bits)&31))
	}
	sum := bech32Sum(prefix, append(slices.Clone(values), 0, 0, 0, 0, 0, 0)) ^ 1
	for i := range 6 {
		values = append(values, byte(sum>>(5*(5-i))&31))
	}
	res := prefix + "1"
	for _, v := range values {
		res += string(bech32Signs[v])
	}
	return res
}

// A login in the wrong key, or a wrong one, is never in the answer.
func TestBackupErrorsShowNoLogin(t *testing.T) {
	const secret = "FindMe/Secret+Key="
	for name, a := range map[string]BackupAuthConfig{
		"type":         {Type: secret, AccessKey: secret, SecretKey: secret},
		"no access":    {Type: "keys", SecretKey: secret},
		"no secret":    {Type: "keys", AccessKey: secret},
		"wrong place":  {Type: "file", File: secret, Profile: secret, SecretKey: secret},
		"line":         {Type: "keys", AccessKey: secret, SecretKey: secret + "\n"},
		"line of file": {Type: "file", File: secret + "\n"},
	} {
		p := validPlan()
		p.Backup = auth(a)
		if err := p.Validate(); err == nil || strings.Contains(err.Error(), secret) {
			t.Errorf("%s: %v", name, err)
		}
	}
	p := validPlan()
	p.Backup = s3With(func(d *BackupDestinationConfig) { d.Endpoint = "ftp://user:" + secret + "@h" })
	if err := p.Validate(); err == nil || strings.Contains(err.Error(), secret) {
		t.Errorf("endpoint: %v", err)
	}
}

func TestBackupWarnings(t *testing.T) {
	const enc = "!enc:v1:aes-gcm:abc"
	for _, tc := range []struct {
		name string
		b    *BackupConfig
		want []string
	}{
		{"encrypted", auth(BackupAuthConfig{Type: "keys", AccessKey: "AK", SecretKey: enc}), nil},
		{"clear", auth(BackupAuthConfig{Type: "keys", AccessKey: "AK", SecretKey: "FindMe"}), []string{"backup.destinations[s3].auth.secret_key is not encrypted"}},
		{"token", auth(BackupAuthConfig{Type: "keys", AccessKey: "AK", SecretKey: enc, SessionToken: enc}), []string{"backup.destinations[s3].auth.session_token: a session token expires"}},
		{"node", auth(BackupAuthConfig{Type: "node"}), nil},
	} {
		p := validPlan()
		p.Backup = tc.b
		var got []string
		for _, w := range p.Warnings() {
			if strings.HasPrefix(w, "backup") {
				got = append(got, w)
			}
		}
		if len(got) != len(tc.want) {
			t.Errorf("%s: got %q", tc.name, got)
			continue
		}
		for i := range got {
			if !strings.HasPrefix(got[i], tc.want[i]) || strings.Contains(got[i], "FindMe") {
				t.Errorf("%s: got %q", tc.name, got[i])
			}
		}
	}
	p := validPlan()
	p.Backup = auth(BackupAuthConfig{Type: "keys", AccessKey: "AK", SecretKey: "x"})
	p.Backup.Enabled = false
	for _, w := range p.Warnings() {
		if strings.HasPrefix(w, "backup") {
			t.Errorf("off: %s", w)
		}
	}
}
