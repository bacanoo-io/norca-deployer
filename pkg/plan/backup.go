// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"errors"
	"fmt"
	"maps"
	"reflect"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/hashicorp/cronexpr"

	"github.com/bacanoo-io/norca-deployer/internal/backupstore"
	"github.com/bacanoo-io/norca-deployer/internal/crypto"
)

// BackupConfig is the backup block of every server. A key that the plan does not have
// is not written, so the default of Norca applies.
type BackupConfig struct {
	Enabled bool `yaml:"enabled" json:"enabled"`
	// Schedule is a cron expression in UTC, Interval the time between two backups.
	// A plan has one of them at most.
	Schedule string `yaml:"schedule" json:"schedule"`
	Interval string `yaml:"interval,omitempty" json:"interval,omitempty"`
	// Jitter is the most by which the times of a region move, so that regions with one store
	// do not write to it at the same time.
	Jitter string `yaml:"jitter,omitempty" json:"jitter,omitempty"`
	// Timeout is the most that one backup takes, RetryInterval the wait after one that failed.
	Timeout       string `yaml:"timeout,omitempty" json:"timeout,omitempty"`
	RetryInterval string `yaml:"retry_interval,omitempty" json:"retry_interval,omitempty"`
	// PartSize ("16MiB") and UploadConcurrency are those of the uploads in parts.
	PartSize          string `yaml:"part_size,omitempty" json:"part_size,omitempty"`
	UploadConcurrency int    `yaml:"upload_concurrency,omitempty" json:"upload_concurrency,omitempty"`
	// IncludeKeyring puts the keys of the cluster into each backup (default true in Norca).
	IncludeKeyring *bool `yaml:"include_keyring,omitempty" json:"include_keyring,omitempty"`
	// VerifyChecksum loads each object again after its upload and compares it.
	VerifyChecksum *bool `yaml:"verify_checksum,omitempty" json:"verify_checksum,omitempty"`
	// BrowseCacheTTL is how long a server keeps a backup in memory that somebody looks into.
	BrowseCacheTTL string `yaml:"browse_cache_ttl,omitempty" json:"browse_cache_ttl,omitempty"`
	// ApprovalTTL is how long a full restore waits for its approval.
	ApprovalTTL string `yaml:"approval_ttl,omitempty" json:"approval_ttl,omitempty"`

	// Destination is the one destination of most plans, and Destinations are more of them. In
	// HCL the block destination can be repeated. AllDestinations has all.
	Destination  BackupDestinationConfig   `yaml:"destination,omitempty" json:"destination,omitzero"`
	Destinations []BackupDestinationConfig `yaml:"destinations,omitempty" json:"destinations,omitempty"`
	Encryption   BackupEncryptionConfig    `yaml:"encryption" json:"encryption"`
	Retention    *BackupRetentionConfig    `yaml:"retention,omitempty" json:"retention,omitempty"`

	// PreferObserver makes the leader ask an observer server (server_settings
	// role observer) to take the scheduled and manual backups.
	PreferObserver bool `yaml:"prefer_observer,omitempty" json:"prefer_observer,omitempty"`

	Signing *BackupSigningConfig `yaml:"signing,omitempty" json:"signing,omitempty"`
}

// BackupSigningConfig signs the backups, so that a server can tell one of its
// region from one that somebody else wrote to the destination. The files are
// on the machine of the deployer, relative to the plan.
type BackupSigningConfig struct {
	// KeyFile is the private key, encrypted with the master key or not. It is
	// uploaded to every server.
	KeyFile string `yaml:"key_file,omitempty" json:"key_file,omitempty"`
	// TrustedKeys are files with the public keys of which one must have
	// signed a backup that the servers have no record of.
	TrustedKeys []string `yaml:"trusted_keys,omitempty" json:"trusted_keys,omitempty"`
}

// The types of a backup destination.
const (
	BackupTypeS3        = "s3"
	BackupTypeDirectory = "directory"
)

// BackupDestinationConfig is a store to which the servers write each backup.
type BackupDestinationConfig struct {
	Name string `yaml:"name" json:"name"`
	// Type is BackupTypeS3 (also when it is empty) or BackupTypeDirectory.
	Type           string `yaml:"type" json:"type"`
	Path           string `yaml:"path,omitempty" json:"path,omitempty"` // absolute path for type "directory"
	Endpoint       string `yaml:"endpoint,omitempty" json:"endpoint,omitempty"`
	Bucket         string `yaml:"bucket,omitempty" json:"bucket,omitempty"`
	Prefix         string `yaml:"prefix,omitempty" json:"prefix,omitempty"`
	Region         string `yaml:"region,omitempty" json:"region,omitempty"`
	ForcePathStyle bool   `yaml:"force_path_style,omitempty" json:"force_path_style,omitempty"`
	// CAFile is a PEM file on the machine of the deployer, relative to the plan, with the CAs
	// of the endpoint. It is uploaded to every server.
	CAFile string `yaml:"ca_file,omitempty" json:"ca_file,omitempty"`
	// SSE is the encryption that the store does: AES256, or aws:kms with KMSKey.
	SSE    string `yaml:"sse,omitempty" json:"sse,omitempty"`
	KMSKey string `yaml:"kms_key,omitempty" json:"kms_key,omitempty"`
	// Prune lets the retention delete backups here (default true in Norca).
	Prune *bool `yaml:"prune,omitempty" json:"prune,omitempty"`
	// Auth is the login of the store. Without it the servers find one by themselves.
	Auth *BackupAuthConfig `yaml:"auth,omitempty" json:"auth,omitempty"`
	// Encryption has other recipients than the block for this destination.
	Encryption *BackupEncryptionConfig `yaml:"encryption,omitempty" json:"encryption,omitempty"`
}

// The types of BackupAuthConfig.
const (
	// BackupAuthKeys has the login in the plan.
	BackupAuthKeys = "keys"
	// BackupAuthFile has it in an AWS credentials file beside the plan.
	BackupAuthFile = "file"
	// BackupAuthNode leaves it to the servers: the environment of the agent, or the role of
	// the machine.
	BackupAuthNode = "node"
)

// BackupAuthConfig is where the login of an S3 store comes from.
type BackupAuthConfig struct {
	Type string `yaml:"type" json:"type"`
	// AccessKey, SecretKey and SessionToken are for BackupAuthKeys, encrypted with the master
	// key or not.
	AccessKey    string `yaml:"access_key,omitempty" json:"access_key,omitempty"`
	SecretKey    string `yaml:"secret_key,omitempty" json:"secret_key,omitempty"`
	SessionToken string `yaml:"session_token,omitempty" json:"session_token,omitempty"`
	// File is for BackupAuthFile: a path relative to the plan. The file can be encrypted with
	// the master key. Profile is "default" when it is empty.
	File    string `yaml:"file,omitempty" json:"file,omitempty"`
	Profile string `yaml:"profile,omitempty" json:"profile,omitempty"`
}

// BackupEncryptionConfig has the age recipients of the backups.
type BackupEncryptionConfig struct {
	Recipients []string `yaml:"recipients,omitempty" json:"recipients,omitempty"`
}

// BackupRetentionConfig is how many backups the servers keep.
type BackupRetentionConfig struct {
	KeepHourly  int `yaml:"keep_hourly,omitempty" json:"keep_hourly,omitempty"`
	KeepDaily   int `yaml:"keep_daily,omitempty" json:"keep_daily,omitempty"`
	KeepWeekly  int `yaml:"keep_weekly,omitempty" json:"keep_weekly,omitempty"`
	KeepMonthly int `yaml:"keep_monthly,omitempty" json:"keep_monthly,omitempty"`
	// MinKeep of the newest backups are never deleted, and KeepFailed records of failed ones
	// stay. 0 is a value of its own here.
	MinKeep    *int `yaml:"min_keep,omitempty" json:"min_keep,omitempty"`
	KeepFailed *int `yaml:"keep_failed,omitempty" json:"keep_failed,omitempty"`
}

// AllDestinations are the destinations of the plan: that of destination, then those of
// destinations.
func (b *BackupConfig) AllDestinations() []BackupDestinationConfig {
	if b == nil {
		return nil
	}
	var res []BackupDestinationConfig
	if b.Destination != (BackupDestinationConfig{}) {
		res = append(res, b.Destination)
	}
	return append(res, b.Destinations...)
}

// CanHaveFiles says whether the name of the destination can be that of a profile and of files on
// the servers, which a login and a CA need.
func (d *BackupDestinationConfig) CanHaveFiles() bool { return locationNameRe.MatchString(d.Name) }

// IsS3 says whether the destination is an S3 store.
func (d *BackupDestinationConfig) IsS3() bool { return d.Type == "" || d.Type == BackupTypeS3 }

// AuthType is the type of the login, BackupAuthNode without one.
func (d *BackupDestinationConfig) AuthType() string {
	if d.Auth == nil {
		return BackupAuthNode
	}
	return d.Auth.Type
}

// destinationsKey and destinationKey are the keys of BackupConfig for its destinations.
const (
	destinationKey  = "destination"
	destinationsKey = "destinations"
)

// repeatedDestinations gives the backup block of an HCL plan whose block destination is
// there more than once the list destinations, as YAML has it. One block stays.
func repeatedDestinations(backup map[string]any) map[string]any {
	blocks, _ := backup[destinationKey].([]map[string]any)
	if len(blocks) < 2 {
		return backup
	}
	list := make([]any, 0, len(blocks))
	for _, b := range blocks {
		list = append(list, b)
	}
	switch more := backup[destinationsKey].(type) {
	case nil:
	case []map[string]any:
		for _, b := range more {
			list = append(list, b)
		}
	case []any:
		list = append(list, more...)
	default:
		return backup // the shape says what is wrong with it
	}
	res := maps.Clone(backup)
	delete(res, destinationKey)
	res[destinationsKey] = list
	return res
}

var backupType = reflect.TypeFor[BackupConfig]()

// at names a destination in an error or a warning.
func (b *BackupConfig) at(i int) string {
	all := b.AllDestinations()
	if b.Destination != (BackupDestinationConfig{}) {
		if i == 0 {
			return "backup.destination"
		}
		if !isPlainName(all[i].Name) {
			return fmt.Sprintf("backup.destinations[%d]", i-1)
		}
	}
	if !isPlainName(all[i].Name) {
		return fmt.Sprintf("backup.destinations[%d]", i)
	}
	return "backup.destinations[" + all[i].Name + "]"
}

// DestinationAt is the key of the plan of a destination, by its place in AllDestinations,
// for a message.
func (b *BackupConfig) DestinationAt(i int) string { return b.at(i) }

const (
	minPartSize = 5 << 20
	maxPartSize = 5 << 30
	// maxUploads is the most parts that Norca uploads at the same time.
	maxUploads = 64
)

// validateBackup mirrors the checks of the Norca server, which refuses to
// start with an invalid backup block.
func (p *DeploymentPlan) validateBackup() error {
	b := p.Backup
	if b == nil || !b.Enabled {
		return nil
	}
	all := b.AllDestinations()
	if len(all) == 0 {
		return fmt.Errorf("backup.destination.name is required")
	}
	if err := b.validateSettings(); err != nil {
		return err
	}
	seen := map[string]bool{}
	files := map[string]bool{}
	for i := range all {
		d, at := &all[i], b.at(i)
		if d.Name == "" {
			return fmt.Errorf("%s.name is required", at)
		}
		if strings.ContainsFunc(d.Name, unicode.IsControl) {
			return fmt.Errorf("%s.name has a line break or another control character", at)
		}
		if seen[d.Name] {
			return fmt.Errorf("backup: the destination %s is given twice", shownName(d.Name))
		}
		seen[d.Name] = true
		if err := d.validate(at); err != nil {
			return err
		}
		if d.CAFile != "" {
			// The names of the files on Windows have no upper and lower case.
			if name := strings.ToLower(d.Name); files[name] {
				return fmt.Errorf("%s: the name %s differs only in upper and lower case from another destination with a ca_file", at, shownName(d.Name))
			} else {
				files[name] = true
			}
		}
		if d.Encryption == nil || len(b.Encryption.Recipients) > 0 {
			if err := b.Encryption.validateRecipients("backup.encryption.recipients"); err != nil {
				return err
			}
		}
		if d.Type != BackupTypeDirectory {
			continue
		}
		for i := range p.Inventory.Masters {
			m := &p.Inventory.Masters[i]
			if windows := m.Platform == "windows"; !isAbsOn(d.Path, windows) {
				return fmt.Errorf("%s.path must be an absolute path on each server, and it is none on %s (%s)", at, NodeKey(m), m.Platform)
			}
		}
	}
	return b.Signing.validate()
}

// isAbsOn says whether a path is absolute for the agent of a platform.
func isAbsOn(path string, windows bool) bool {
	if windows {
		return windowsAbsRe.MatchString(path) || strings.HasPrefix(path, `\\`) || strings.HasPrefix(path, "//")
	}
	return strings.HasPrefix(path, "/")
}

// validateSettings checks what is not about a destination.
func (b *BackupConfig) validateSettings() error {
	if b.Schedule != "" && b.Interval != "" {
		return errors.New("backup: schedule and interval cannot both be set")
	}
	if b.Schedule != "" {
		expr, err := cronexpr.Parse(b.Schedule)
		if err != nil {
			return fmt.Errorf("backup.schedule %q: %w", b.Schedule, err)
		}
		if expr.Next(time.Now().UTC()).IsZero() {
			return fmt.Errorf("backup.schedule %q never comes", b.Schedule)
		}
	}
	const week = 7 * 24 * time.Hour
	for _, d := range []struct {
		key, value string
		min, max   time.Duration
		what       string
	}{
		{"interval", b.Interval, time.Minute, 0, "at least 1m"},
		{"jitter", b.Jitter, 0, 0, "not negative"},
		{"timeout", b.Timeout, 1, 0, "positive"},
		{"retry_interval", b.RetryInterval, 1, 0, "positive"},
		{"browse_cache_ttl", b.BrowseCacheTTL, 0, 0, "not negative"},
		{"approval_ttl", b.ApprovalTTL, time.Minute, week, "between 1m and 168h"},
	} {
		if d.value == "" {
			continue
		}
		v, err := time.ParseDuration(d.value)
		if err != nil || v < d.min || d.max > 0 && v > d.max {
			return fmt.Errorf("backup.%s %q must be a Go duration, %s", d.key, d.value, d.what)
		}
	}
	if b.PartSize != "" {
		n, err := ParseByteSize(b.PartSize)
		if err != nil || strings.TrimSpace(b.PartSize) != b.PartSize || n < minPartSize || n > maxPartSize {
			return fmt.Errorf("backup.part_size %q must be a size between 5MiB and 5GiB", b.PartSize)
		}
	}
	if b.UploadConcurrency < 0 || b.UploadConcurrency > maxUploads {
		return fmt.Errorf("backup.upload_concurrency must be between 1 and %d, not %d", maxUploads, b.UploadConcurrency)
	}
	if r := b.Retention; r != nil {
		value := func(v *int) int {
			if v == nil {
				return 0
			}
			return *v
		}
		for _, k := range []struct {
			key   string
			value int
		}{
			{"keep_hourly", r.KeepHourly}, {"keep_daily", r.KeepDaily}, {"keep_weekly", r.KeepWeekly},
			{"keep_monthly", r.KeepMonthly}, {"min_keep", value(r.MinKeep)}, {"keep_failed", value(r.KeepFailed)},
		} {
			if k.value < 0 {
				return fmt.Errorf("backup.retention.%s must not be negative", k.key)
			}
		}
	}
	return nil
}

// bucketRe is what the S3 client of Norca takes, which is more than Amazon does.
var (
	bucketRe   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{1,61}[A-Za-z0-9]$`)
	fourPartRe = regexp.MustCompile(`^([0-9]+\.){3}[0-9]+$`)
)

func isBucketName(s string) bool {
	return bucketRe.MatchString(s) && !fourPartRe.MatchString(s) &&
		!strings.Contains(s, "..") && !strings.Contains(s, ".-") && !strings.Contains(s, "-.")
}

func (d *BackupDestinationConfig) validate(at string) error {
	for _, k := range []struct{ key, value string }{
		{"name", d.Name}, {"bucket", d.Bucket}, {"region", d.Region}, {"path", d.Path}, {"kms_key", d.KMSKey},
	} {
		if strings.Contains(k.value, "${") {
			return fmt.Errorf(`%s.%s must not have "${" in it, with which a variable begins for Norca`, at, k.key)
		}
	}
	switch d.Type {
	case "", BackupTypeS3:
		if d.Bucket == "" {
			return fmt.Errorf("%s.bucket is required for an s3 destination", at)
		}
		if !isBucketName(d.Bucket) {
			return fmt.Errorf("%s.bucket is no name of a bucket: it must have 3 to 63 letters, digits, '.', '-' or '_', and begin and end with a letter or a digit", at)
		}
		if d.Path != "" {
			return fmt.Errorf("%s.path is for a directory destination; an s3 destination takes bucket and prefix", at)
		}
		if err := d.validateS3(at); err != nil {
			return err
		}
	case BackupTypeDirectory:
		if !isAbsOn(d.Path, false) && !isAbsOn(d.Path, true) {
			return fmt.Errorf("%s.path must be an absolute path for a directory destination", at)
		}
		for _, k := range []struct {
			key string
			set bool
		}{
			{"endpoint", d.Endpoint != ""}, {"bucket", d.Bucket != ""}, {"region", d.Region != ""},
			{"force_path_style", d.ForcePathStyle}, {"ca_file", d.CAFile != ""}, {"sse", d.SSE != ""},
			{"kms_key", d.KMSKey != ""}, {"auth", d.Auth != nil},
		} {
			if k.set {
				return fmt.Errorf("%s.%s is for an s3 destination; a directory destination takes path and prefix", at, k.key)
			}
		}
		for part := range strings.FieldsFuncSeq(d.Prefix, func(r rune) bool { return r == '/' || r == '\\' }) {
			if part == ".." {
				return fmt.Errorf(`%s.prefix must not contain ".."`, at)
			}
		}
	default:
		return fmt.Errorf("%s.type %s must be s3 or directory", at, shownName(d.Type))
	}
	if strings.Contains(strings.ReplaceAll(d.Prefix, "${region}", ""), "${") {
		return fmt.Errorf("%s.prefix can have only ${region} in it", at)
	}
	if d.Encryption != nil {
		return d.Encryption.validateRecipients(at + ".encryption.recipients")
	}
	return nil
}

func (d *BackupDestinationConfig) validateS3(at string) error {
	if _, err := backupstore.ParseEndpoint(d.Endpoint); err != nil {
		return fmt.Errorf("%s.endpoint %w", at, err)
	}
	switch d.SSE {
	case "", "AES256", "aws:kms":
	default:
		return fmt.Errorf("%s.sse %s must be AES256 or aws:kms", at, shownName(d.SSE))
	}
	if d.KMSKey != "" && d.SSE != "aws:kms" {
		return fmt.Errorf(`%s.kms_key needs sse = "aws:kms"`, at)
	}
	if strings.Contains(d.CAFile, "-----BEGIN") {
		return fmt.Errorf("%s.ca_file must be the path of a file, not the certificate", at)
	}
	if err := d.Auth.validate(at + ".auth"); err != nil {
		return err
	}
	// The name is a part of the name of a file on the servers, or that of a profile in one.
	if (d.CAFile != "" || d.AuthType() != BackupAuthNode) && !d.CanHaveFiles() {
		return fmt.Errorf("%s: with a ca_file or a login the name must be letters, digits, '_', '.' or '-', and begin with a letter or a digit", at)
	}
	return nil
}

// validate shows no value: a login can stand in the wrong key.
func (a *BackupAuthConfig) validate(at string) error {
	if a == nil {
		return nil
	}
	keys := []struct{ key, value, of string }{
		{"access_key", a.AccessKey, BackupAuthKeys}, {"secret_key", a.SecretKey, BackupAuthKeys}, {"session_token", a.SessionToken, BackupAuthKeys},
		{"file", a.File, BackupAuthFile}, {"profile", a.Profile, BackupAuthFile},
	}
	switch a.Type {
	case BackupAuthKeys, BackupAuthFile, BackupAuthNode:
	default:
		return fmt.Errorf("%s.type must be %s, %s or %s", at, BackupAuthKeys, BackupAuthFile, BackupAuthNode)
	}
	for _, k := range keys {
		if k.value != "" && k.of != a.Type {
			return fmt.Errorf("%s.%s is for the type %s, not for %s", at, k.key, k.of, a.Type)
		}
		if strings.ContainsAny(k.value, "\r\n\x00") {
			return fmt.Errorf("%s.%s has a line break", at, k.key)
		}
	}
	switch {
	case a.Type == BackupAuthKeys && a.AccessKey == "":
		return fmt.Errorf("%s.access_key is required for the type %s", at, a.Type)
	case a.Type == BackupAuthKeys && a.SecretKey == "":
		return fmt.Errorf("%s.secret_key is required for the type %s", at, a.Type)
	case a.Type == BackupAuthFile && a.File == "":
		return fmt.Errorf("%s.file is required for the type %s: an AWS credentials file beside the plan", at, a.Type)
	}
	return nil
}

// validate refuses keys in the place of their files: a private key must not
// be in the plan, nor a part of it in an error.
func (s *BackupSigningConfig) validate() error {
	if s == nil {
		return nil
	}
	if strings.Contains(s.KeyFile, "-----BEGIN") {
		return fmt.Errorf("backup.signing.key_file must be the path of a file, not the key")
	}
	for _, f := range s.TrustedKeys {
		if f == "" {
			return fmt.Errorf("backup.signing.trusted_keys: an entry is empty")
		}
		if strings.Contains(f, "-----BEGIN") {
			return fmt.Errorf("backup.signing.trusted_keys must be the paths of files, not the keys")
		}
	}
	return nil
}

// backupWarnings name a login that anybody can read who can read the plan, and one that ends.
func (p *DeploymentPlan) backupWarnings() []string {
	b := p.Backup
	if b == nil || !b.Enabled {
		return nil
	}
	var res []string
	for i, d := range b.AllDestinations() {
		if d.AuthType() != BackupAuthKeys {
			continue
		}
		at := b.at(i) + ".auth"
		if !strings.HasPrefix(strings.TrimSpace(d.Auth.SecretKey), crypto.EncryptedPrefix) {
			res = append(res, at+".secret_key is not encrypted: whoever can read the plan has the login of the backup store. "+
				"Encrypt it with norca-deployer secret encrypt")
		}
		if d.Auth.SessionToken != "" {
			res = append(res, at+".session_token: a session token expires, and the backups stop then. "+
				"Use a login without one, or apply a new token before that")
		}
	}
	return res
}
