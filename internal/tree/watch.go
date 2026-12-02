// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package tree

import (
	"errors"
	"fmt"
	"os"
	"time"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// DefaultWatchListen is the address of the API of tree watch (design §11a).
const DefaultWatchListen = ":9096"

// The task environment of a Norca job: a watcher running as one knows its
// own job from them.
const (
	envJobID     = "NORCA_JOB_ID"
	envNamespace = "NORCA_NAMESPACE"
)

// WatchConfig is the watch block of the startup configuration: the one tree
// binding tree watch runs and the process around it (design §11a). The
// binding block has the keys of a binding of rigger.gitops; its tree block
// may be left out.
type WatchConfig struct {
	// Listen is the address of the API (default :9096; --listen wins).
	Listen string `yaml:"listen"`
	// APITokenEnv names the environment variable with the token of the API
	// (default NORCA_WORKBOOK_API_TOKEN); without a token the API answers on
	// the loopback interface only.
	APITokenEnv string `yaml:"api_token_env"`
	TLSCert     string `yaml:"tls_cert"`
	TLSKey      string `yaml:"tls_key"`
	// Debounce merges the pushes of this window into one run (default 5s).
	Debounce string `yaml:"debounce"`
	// LogBufferSize is the number of log entries the API keeps (default 500).
	LogBufferSize int `yaml:"log_buffer_size"`
	// Self is the watcher's own job: it is never applied, healed or pruned
	// by the watcher (design §11a, self-management). Unset, a watcher that
	// runs as a Norca job takes its job from the task environment.
	Self *SelfJob `yaml:"self"`
	// Bindings is the one tree binding (binding "name" { ... }).
	Bindings      []config.GitOpsBinding      `yaml:"binding"`
	Notifications []config.GitOpsNotification `yaml:"notification"`
}

// SelfJob names a job by its namespace and ID.
type SelfJob struct {
	Namespace string `yaml:"namespace"`
	Job       string `yaml:"job"`
}

// String is namespace/job.
func (s *SelfJob) String() string { return s.Namespace + "/" + s.Job }

// check checks the watch block; nil has nothing to check.
func (w *WatchConfig) check() []error {
	if w == nil {
		return nil
	}

	var errs []error

	switch len(w.Bindings) {
	case 0:
		errs = append(errs, errors.New(`watch: a binding block names the workbook to watch: binding "platform" { ... }`))
	case 1:
		b := w.Bindings[0]
		if b.Name == "" {
			errs = append(errs, errors.New(`watch: the binding block has a label: binding "platform" { ... }`))
		}

		if b.Namespace != "" {
			errs = append(errs, fmt.Errorf("watch: binding %s: a workbook binding has no namespace: each stack has its own", b.Name))
		}

		if f := config.GeneratedForm(b.Values); f != "" {
			errs = append(errs, fmt.Errorf("watch: binding %s: values: %q: a generated value or NKey is read from the state directory of a plan, "+
				"which the watch block has none of: give the value with !enc: or !file:", b.Name, f))
		}

		if b.IsSource() {
			errs = append(errs, fmt.Errorf("watch: binding %s: a workbook is watched in a repository, not as a published stack (source)", b.Name))
		} else if b.Namespace == "" && b.Name != "" {
			tb := w.Binding()
			if err := config.ValidateGitOpsBinding(&tb); err != nil {
				errs = append(errs, fmt.Errorf("watch: %w", err))
			}
		}
	default:
		errs = append(errs, fmt.Errorf("watch: one binding block, not %d: workbook watch runs one workbook (gitops daemon runs several bindings)", len(w.Bindings)))
	}

	if w.Debounce != "" {
		if d, err := time.ParseDuration(w.Debounce); err != nil || d < 0 {
			errs = append(errs, fmt.Errorf("watch: debounce %q is no duration", w.Debounce))
		}
	}

	if w.LogBufferSize < 0 {
		errs = append(errs, errors.New("watch: log_buffer_size can't be negative"))
	}

	if (w.TLSCert == "") != (w.TLSKey == "") {
		errs = append(errs, errors.New("watch: tls_cert and tls_key go together"))
	}

	if s := w.Self; s != nil && (s.Namespace == "" || s.Job == "") {
		errs = append(errs, errors.New("watch: self names the namespace and the job"))
	}

	return errs
}

// warnings warn of what the run of the binding asks the servers: a binding
// without verify sends them its tree unsigned (config.GitOpsVerifyWarning).
// A watch block that check refused, and none, have no warnings.
func (w *WatchConfig) warnings() []string {
	if w == nil || len(w.Bindings) != 1 {
		return nil
	}

	b := w.Binding()
	if msg := config.GitOpsVerifyWarning(&b); msg != "" {
		return []string{"watch: " + msg}
	}

	return nil
}

// Binding is the tree binding of the watch block, with its tree block set.
func (w *WatchConfig) Binding() config.GitOpsBinding {
	b := w.Bindings[0]
	if b.Tree == nil {
		b.Tree = &config.GitOpsTree{}
	}

	return b
}

// DebounceDuration is the debounce window; 0 is the daemon's default.
func (w *WatchConfig) DebounceDuration() time.Duration {
	d, _ := time.ParseDuration(w.Debounce)

	return d
}

// SelfJob is the watcher's own job: the self block, else the job of the
// task environment when the watcher runs as a Norca job; nil when neither
// names one.
func (w *WatchConfig) SelfJob() *SelfJob {
	if w != nil && w.Self != nil {
		return w.Self
	}

	job := os.Getenv(envJobID)
	if job == "" {
		return nil
	}

	ns := os.Getenv(envNamespace)
	if ns == "" {
		ns = "default"
	}

	return &SelfJob{Namespace: ns, Job: job}
}

// Dir is the directory of the startup configuration: relative paths of the
// watch block (!file:, TLS files) are below it.
func (c *Config) Dir() string {
	if c.dir == "" {
		return "."
	}

	return c.dir
}
