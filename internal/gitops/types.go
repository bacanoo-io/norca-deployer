// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/netpath"
)

// AuthCredentials holds authentication details for Git repositories.
type AuthCredentials struct {
	Username      string
	Password      string
	Token         string
	SSHPrivateKey string
	KnownHosts    string
}

// TLSConfig defines TLS options for Git and webhook requests.
type TLSConfig struct {
	InsecureSkipVerify bool
	CACertPEM          string
}

// FetchOptions contains parameters for an in-memory fetch of a stack
// directory.
type FetchOptions struct {
	Provider  string // forgejo, gitea, github, gitlab
	URL       string
	Branch    string
	Tag       string
	Ref       string
	CommitSHA string
	Subpath   string
	Auth      *AuthCredentials
	TLS       *TLSConfig
	APIURL    string // Custom base API URL for GitHub Enterprise or GitLab
	// Path is the hop of the connection layer to the Git server; nil
	// connects directly, or through the proxy variables of the
	// environment.
	Path *netpath.Path

	// ProjectPath is the project of a GitLab repository, by default the path
	// of its URL.
	ProjectPath string

	// VerifyKeys are armored PGP public keys. With them the stack needs a
	// signed commit or tag of one of them. An archive has no signatures, so
	// it is always cloned.
	VerifyKeys []string

	// SigningTags are the patterns of the tags that may vouch for the commit
	// CommitSHA beside a tag that the options name, as webhook.filter_tags
	// writes them (PinnedOptions).
	SigningTags []string

	// RootFile is the file the subpath must have at its root: stack.hcl
	// when empty, workbook.hcl for a tree binding.
	RootFile string

	// Layers are directories of the repository, below its root, whose files
	// are fetched too (FetchResult.Layers): the layers of a workbook outside
	// its subpath. They count against the limits of the stack directory.
	Layers []string
}

// FetchResult is a fetched stack directory, in memory.
type FetchResult struct {
	Provider  string
	CommitSHA string

	// Ref is the branch, the tag or the revision that was fetched; empty
	// when only a commit was named.
	Ref string

	// Files are the files of the stack directory, by their paths below it.
	Files map[string][]byte

	// Subpath is the stack directory in the repository, cleaned and with
	// its region put in: "" for the root.
	Subpath string

	// Layers are the files of FetchOptions.Layers outside the subpath, by
	// their paths in the repository; nil when none were asked.
	Layers map[string][]byte

	// Signer is who signed the commit or the tag, when it was verified, and
	// Signed what carries the signature: "commit" or "tag <name>".
	Signer string
	Signed string

	// ArchiveError is why the archive API of the host was not used, when
	// it was asked and the repository was cloned instead.
	ArchiveError string
}

// Signature says what was verified: "commit signed by <key>" or "tag <name>
// signed by <key>". It is empty when nothing was.
func (r *FetchResult) Signature() string {
	if r.Signer == "" {
		return ""
	}
	return r.Signed + " signed by " + r.Signer
}

// WebhookEvent represents an ingested and verified webhook payload.
type WebhookEvent struct {
	Provider    string
	Event       string // push, release
	Ref         string // e.g. refs/heads/main or refs/tags/v1.0.0
	Branch      string
	Tag         string
	Deleted     bool // the push deleted the branch or tag
	CommitSHA   string
	Author      string
	Message     string
	RepoURL     string
	RawPayload  []byte
	DeliveredAt time.Time

	// repo is the repository that the binding named when the push was accepted for
	// it (Schedule), and accepted is when that was, also for a gitops sync.
	repo     string
	accepted time.Time
	// gaveWay says that a sync request ran before the push already (giveWay).
	gaveWay bool
	// ofRequest says that the run is for the pending sync request of the status, which
	// has the time of it.
	ofRequest bool
}

// LogEntry represents an in-memory execution or audit event.
type LogEntry struct {
	ID          string    `json:"id"`
	Timestamp   time.Time `json:"timestamp"`
	BindingName string    `json:"binding_name"`
	Provider    string    `json:"provider"`
	Trigger     string    `json:"trigger"` // "webhook" | "on-demand"
	CommitSHA   string    `json:"commit_sha,omitempty"`
	Stack       string    `json:"stack,omitempty"`     // the stack, once a plan of the servers named it
	Operation   string    `json:"operation,omitempty"` // the operation of the servers, once it started
	Author      string    `json:"author,omitempty"`
	Message     string    `json:"message,omitempty"`
	Phase       string    `json:"phase"` // "TRIGGER", "FETCH", "VERIFY", "CHECK", "PLAN", "APPLY", "OPERATION", "SUCCESS", "FAILED", "MAINTAIN", "NODES"
	Details     string    `json:"details"`
	DurationMs  int64     `json:"duration_ms,omitempty"`
	Error       string    `json:"error,omitempty"`

	// seq is the number the ring gave the entry, in the order it logged it.
	seq uint64
}
