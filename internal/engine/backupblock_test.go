// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"strings"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/platform/storage"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// backupBlock is the backup block that the generator writes for a server.
func backupBlock(t *testing.T, b *config.BackupConfig, platform string) string {
	t.Helper()
	plan := &config.DeploymentPlan{
		Inventory: config.InventoryConfig{Masters: []config.NodeConfig{{Host: "10.0.0.1", Hostname: "m1", Platform: platform}}},
		Backup:    b,
	}
	plan.SetDefaults()
	node := &plan.Inventory.Masters[0]
	hcl := GenerateNorcaConfig(node, plan, storage.ResolveNodePaths(node, plan), true, GenOptions{})
	at := strings.Index(hcl, "\n  backup {\n")
	if at < 0 {
		t.Fatalf("no backup block:\n%s", hcl)
	}
	block, _, _ := strings.Cut(hcl[at:], "\n  }\n")
	return block + "\n  }\n"
}

// A plan of before keeps the text of its block to the last space: another text restarts the
// servers.
func TestBackupBlock_OneDestination(t *testing.T) {
	const want = `
  backup {
    enabled  = true
    schedule = "0 3 * * *"
    prefer_observer = true

    destination "s3" {
      type             = ""
      endpoint         = "https://h:9000"
      bucket           = "b"
      prefix           = "p/${region}"
      force_path_style = true
    }

    encryption {
      recipients = [
        "age1a",
        "age1b",
      ]
    }

    retention {
      keep_hourly  = 1
      keep_daily   = 2
      keep_weekly  = 3
      keep_monthly = 4
    }
  }
`
	got := backupBlock(t, &config.BackupConfig{
		Enabled: true, Schedule: "0 3 * * *", PreferObserver: true,
		Destination: config.BackupDestinationConfig{Name: "s3", Endpoint: "https://h:9000", Bucket: "b", Prefix: "p/${region}", ForcePathStyle: true},
		Encryption:  config.BackupEncryptionConfig{Recipients: []string{"age1a", "age1b"}},
		Retention:   &config.BackupRetentionConfig{KeepHourly: 1, KeepDaily: 2, KeepWeekly: 3, KeepMonthly: 4},
	}, "linux")
	if got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}

	const noSchedule = `
  backup {
    enabled  = true
    schedule = ""

    destination "nas" {
      type             = "directory"
      path             = "/srv"
    }

    encryption {
      recipients = [
        "age1a",
      ]
    }
  }
`
	got = backupBlock(t, &config.BackupConfig{
		Enabled:     true,
		Destination: config.BackupDestinationConfig{Name: "nas", Type: "directory", Path: "/srv"},
		Encryption:  config.BackupEncryptionConfig{Recipients: []string{"age1a"}},
	}, "linux")
	if got != noSchedule {
		t.Errorf("got:\n%s\nwant:\n%s", got, noSchedule)
	}
}

func TestBackupBlock_AllSettings(t *testing.T) {
	const want = `
  backup {
    enabled  = true
    interval           = "1h"
    jitter             = "5m"
    timeout            = "20m"
    retry_interval     = "2m"
    part_size          = "16MiB"
    upload_concurrency = 3
    include_keyring    = false
    verify_checksum    = true
    browse_cache_ttl   = "0s"
    approval_ttl       = "12h"

    destination "minio" {
      type             = "s3"
      bucket           = "b"
      region           = "eu-1"
      force_path_style = false
      sse              = "aws:kms"
      kms_key          = "one"
      prune            = false
      encryption {
        recipients = [
          "age1b",
        ]
      }
    }

    destination "nas" {
      type             = "directory"
      path             = "/srv"
    }

    encryption {
      recipients = [
        "age1a",
      ]
    }

    retention {
      min_keep     = 0
      keep_failed  = 2
    }
  }
`
	got := backupBlock(t, &config.BackupConfig{
		Enabled: true, Interval: "1h", Jitter: "5m", Timeout: "20m", RetryInterval: "2m", PartSize: "16MiB", UploadConcurrency: 3,
		IncludeKeyring: new(false), VerifyChecksum: new(true), BrowseCacheTTL: "0s", ApprovalTTL: "12h",
		Destinations: []config.BackupDestinationConfig{
			{Name: "minio", Type: "s3", Bucket: "b", Region: "eu-1", SSE: "aws:kms", KMSKey: "one", Prune: new(false),
				Encryption: &config.BackupEncryptionConfig{Recipients: []string{"age1b"}}},
			{Name: "nas", Type: "directory", Path: "/srv"},
		},
		Encryption: config.BackupEncryptionConfig{Recipients: []string{"age1a"}},
		Retention:  &config.BackupRetentionConfig{MinKeep: new(0), KeepFailed: new(2)},
	}, "linux")
	if got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
}
