// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/bacanoo-io/norca-deployer/internal/values"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// A run of a binding has the servers apply a stack (the Rigger stacks API
// of Norca): it sends them the files of the stack directory, they plan it,
// and unless the stack is in sync or the binding only plans, they apply it
// as an operation, which the run follows to its end.

const (
	// deployTimeout is how long a run waits for another operation of its
	// stack to end.
	deployTimeout = 10 * time.Minute

	// conflictWait is the wait before the next try while another operation
	// of the stack runs.
	conflictWait = 5 * time.Second

	// requestTimeout bounds a plan and the start of an apply: the servers
	// bound theirs by ten minutes.
	requestTimeout = 11 * time.Minute

	// logWait is how long the servers hold a read of the log of an
	// operation for its next records, readTimeout what a read may take
	// beyond that.
	logWait     = 10 * time.Second
	readTimeout = time.Minute

	// pollInterval is the wait before the next read of an operation whose
	// last read failed or brought nothing.
	pollInterval = 2 * time.Second

	// maxApplies is how many operations a run starts: an operation that
	// ends Interrupted (the leader changed) is applied again.
	maxApplies = 3

	// maxReadFailures is how many reads in a row may fail while an
	// operation is followed; a change of leader fails some.
	maxReadFailures = 10

	// maxMessageBytes bounds a text of the servers in a log or an error.
	maxMessageBytes = 4096
)

// The phases of an operation of the servers.
const (
	opRunning     = "Running"
	opSucceeded   = "Succeeded"
	opInterrupted = "Interrupted"
)

// The phases of the events of a run.
const (
	PhaseFetch     = "FETCH"
	PhaseVerify    = "VERIFY"
	PhaseCheck     = "CHECK" // the servers' check of which stacks changed
	PhasePlan      = "PLAN"
	PhaseApply     = "APPLY"
	PhaseOperation = "OPERATION"
)

// How a run ended without an error.
const (
	// OutcomeInSync: the plan had nothing to do.
	OutcomeInSync = "in-sync"
	// OutcomePlanned: the binding only plans, and the plan has changes.
	OutcomePlanned = "planned"
	// OutcomeApplied: an operation applied the stack.
	OutcomeApplied = "applied"
	// OutcomeDestroyed: an operation uninstalled the releases of the stack.
	OutcomeDestroyed = "destroyed"
)

// ErrRetryLater marks a failure that passes by itself, such as an upgrade
// of the servers in progress: the binding retries the commit after its
// backoff.
var ErrRetryLater = errors.New("retry later")

// ErrOperationRuns is the error of a run that waited long enough for another
// operation of its stack. It is an ErrRetryLater too.
var ErrOperationRuns = fmt.Errorf("%w: another operation of the stack still runs", ErrRetryLater)

// Event is a step of a run, for the log of the caller. Stack, Commit and
// Operation are set once the run knows them.
type Event struct {
	Phase     string
	Details   string
	Stack     string
	Commit    string
	Operation string
}

// Result is how a run ended.
type Result struct {
	// spec is what the run deployed besides the commit (deployPrint).
	spec string

	Outcome   string
	Stack     string
	Commit    string
	Operation string
	// Releases are what the operation did to each release, as it ended.
	Releases []ReleaseOutcome
	// Stacks are the outcomes of the stacks of a tree binding.
	Stacks []StackOutcome `json:"stacks,omitempty"`
	// Outputs are the outputs of the stack an apply left, the sensitive
	// ones left out.
	Outputs map[string]json.RawMessage `json:"outputs,omitempty"`
	// Frozen is the reason of the freeze file of the commit: the run only
	// planned.
	Frozen string `json:"frozen,omitempty"`
	// Gated are the releases the run applied whose deployments wait for
	// approval: the binding is AwaitingApproval until they are decided.
	Gated []GatedRelease `json:"gated,omitempty"`
	// Unchanged: the servers' check found the stack as they applied it
	// last; it was not sent, and the run is OutcomeInSync.
	Unchanged bool `json:"unchanged,omitempty"`
	// SendReason is why the servers' check had the stack sent, in words.
	SendReason string `json:"send_reason,omitempty"`
}

// StackOutcome is how a stack of a tree binding's run ended.
type StackOutcome struct {
	Stack     string `json:"stack"`
	Namespace string `json:"namespace,omitempty"`
	Outcome   string `json:"outcome"`
	Operation string `json:"operation,omitempty"`
	// Reason says why a stack with changes was not applied (OutcomeHeld).
	Reason string `json:"reason,omitempty"`
	// SendReason is why the servers' check had the stack sent, in words:
	// the stack of a release kept without prune is sent until an apply with
	// prune removes it, and is in sync meanwhile.
	SendReason string `json:"send_reason,omitempty"`
}

// OutcomeHeld is a stack of a tree binding that the run planned and left
// for a person: its plan changes a kind outside the policy's auto_apply,
// or a stack before it was held.
const OutcomeHeld = "held"

// OutcomeUnchanged is a stack of a tree binding that the servers' check
// found as they applied it last: it was not sent, and is in sync.
const OutcomeUnchanged = "unchanged"

// ReleaseOutcome is what an operation did to a release: its action
// (install, upgrade, remove, ...) and the revision it made.
type ReleaseOutcome struct {
	Release  ReleaseRef
	Action   string
	Revision uint64
	Skipped  bool
	Failed   bool
}

// String says how the run ended, for a log.
func (r *Result) String() string {
	at := ""
	if r.Commit != "" {
		at = " at commit " + shortCommit(r.Commit)
	}
	what := "stack " + r.Stack
	if r.Stacks != nil {
		what = fmt.Sprintf("workbook %s (%d stacks)", r.Stack, len(r.Stacks))
	}
	switch {
	case r.Outcome == OutcomeInSync && r.Unchanged:
		return fmt.Sprintf("%s%s is in sync: %s", what, at, NotSent)
	case r.Outcome == OutcomeInSync:
		return fmt.Sprintf("%s%s is in sync", what, at)
	case r.Outcome == OutcomePlanned:
		return fmt.Sprintf("%s%s planned, nothing applied", what, at)
	}
	waits := ""
	if len(r.Gated) > 0 {
		waits = "; waiting for approval: " + gatedText(r.Gated)
	}
	if r.Stacks != nil {
		return fmt.Sprintf("%s%s applied, the last operation %s%s", what, at, r.Operation, waits)
	}
	return fmt.Sprintf("%s%s applied by the operation %s%s", what, at, r.Operation, waits)
}

// Origin is where the files of a stack came from, as the servers record it
// in the operation; they write the commit into the releases of the stack's
// own modules. They verify nothing of it.
type Origin struct {
	// Repository is the address of the repository, without credentials.
	Repository string `json:"repository,omitempty"`
	// Ref is the branch, the tag or the revision that was fetched.
	Ref string `json:"ref,omitempty"`
	// Commit is the commit, as the servers take one.
	Commit string `json:"commit,omitempty"`
	// Signer is who signed the commit or the tag, when it was verified.
	Signer string `json:"signer,omitempty"`
}

// originCommitRe is a commit as the servers take one in an origin.
var originCommitRe = regexp.MustCompile(`^[0-9a-f]{7,64}$`)

// maxSignerBytes is the longest signer the servers take.
const maxSignerBytes = 255

// OriginOf returns the origin of a fetched stack. The servers refuse an
// address with credentials, and keep what they are sent for everyone who
// reads the operation.
func OriginOf(repoURL string, res *FetchResult) *Origin {
	o := &Origin{Repository: SanitizeURL(repoURL), Ref: res.Ref, Signer: originSigner(res.Signer)}
	if c := strings.ToLower(res.CommitSHA); originCommitRe.MatchString(c) {
		o.Commit = c
	}
	return o
}

// originSigner is the name of a key as the servers take a signer: without
// control characters, within their bound.
func originSigner(name string) string {
	name = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, name)
	return clip(name, maxSignerBytes)
}

// clip cuts a text to at most n bytes, at a character. Whoever takes the secrets out
// of a text does it before: of a secret that lies over the cut its beginning stays,
// which nobody finds any more.
func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// StackRun is a fetched stack on its way to the servers.
type StackRun struct {
	// Binding names the binding in the events and the errors.
	Binding string
	// Sensitive are the secret values the stack was sent (resolved value
	// forms): they are taken out of the outputs the run reports.
	Sensitive []string
	// Namespace and Region are where the request is sent: those of the
	// rigger block of the stack, or the servers refuse it.
	Namespace string
	Region    string
	// Files are the files of the stack directory, by their paths below it,
	// or, with Dir, those of a repository, by their paths in it. They go to
	// the servers as one package (Packer.Pack), with every source the lock
	// file of the stack pins.
	Files map[string][]byte
	// Dir is the stack directory in Files when they are those of a
	// repository: its stack takes local modules and parts outside it
	// (../modules). "" when Files are those of the stack directory.
	Dir string
	// Packer packs Files: that of the run, which packs the same files
	// once; nil packs them with a temporary cache, reading every source
	// anonymously.
	Packer *Packer
	// Package is the archive of a stack packed already (Packer.PackDir):
	// it is sent as it is, instead of Files.
	Package []byte
	// Source and Version name a published stack instead of files: the
	// address the servers fetch it from and the exact version.
	Source  string
	Version string
	// Values are the values of the variables of the stack.
	Values map[string]any
	// Prune uninstalls the releases the stack owns and no longer has.
	Prune bool
	// PurgeSecrets lets an apply delete the secrets of a namespace that it
	// deletes; without it the run stops at a plan that would.
	PurgeSecrets bool
	// PlanOnly stops after the plan.
	PlanOnly bool
	// Commit is the commit that was fetched, for the events and the errors.
	Commit string
	Origin *Origin
	// Label is what the errors name the run by; empty is "gitops binding
	// <Binding>". A run of a tree names its stack.
	Label string
	// Adopt takes over releases other owners have, and resources that exist
	// and no release owns (gitops run --adopt, workbook apply --adopt,
	// apply --adopt).
	Adopt bool
	// AdoptFlag is the flag of the command that runs the stack which takes
	// over for one run ("norca-deployer apply --adopt"): a refused take-over
	// names it. Empty for a run that has none, a binding's.
	AdoptFlag string
	// Check, when set, looks at the plan before an apply starts and stops
	// the run with its error: the guards of a tree run on the plan the
	// apply is made of, not on an older one. A plan with nothing to do is
	// not checked.
	Check func(*StackPlan) error
	// ConflictWait is how long the run waits for another operation of the
	// stack; 0 is deployTimeout.
	ConflictWait time.Duration
	// Isolation, when set, asks the servers before the stack is sent: no
	// signature vouches for its files, so they are sent only to servers
	// that evaluate stacks in a process of their own (Runner.Run sets it).
	Isolation *IsolationCheck
	// Full has Sync send the stack without asking the servers first whether
	// it changed since their last apply (CheckStacks): --full, the binding
	// option full, a heal, and a caller that asked already (a workbook run
	// asks for all its stacks at once).
	Full bool
}

// adoptAdvice is how a run of the stack takes over what it was refused.
func (run *StackRun) adoptAdvice() string {
	if run.AdoptFlag == "" {
		return "a run takes it over only with --adopt (gitops run --adopt, workbook apply --adopt; a binding never does)"
	}

	return "take it over with " + run.AdoptFlag + ", for this run only"
}

// label is what the errors of the run name it by.
func (run *StackRun) label() string {
	if run.Label != "" {
		return run.Label
	}
	return "gitops binding " + run.Binding
}

// stackRequest is the body of a plan and of an apply.
type stackRequest struct {
	Source     string          `json:",omitempty"`
	Version    string          `json:",omitempty"`
	Files      []byte          `json:",omitempty"`
	ValuesJSON json.RawMessage `json:",omitempty"`
	Prune      bool
	Adopt      bool `json:",omitempty"`
	// PurgeSecrets lets the servers delete the secrets of a namespace that
	// goes; without it they refuse an apply that would.
	PurgeSecrets bool    `json:",omitempty"`
	Origin       *Origin `json:",omitempty"`
}

// The answers of the servers, as far as a run reads them.
type (
	stackPlanResponse struct {
		Plan     *StackPlan
		Warnings []string
	}

	// StackPlan is the plan of a stack as the servers answer it: what an
	// apply would do to each release, to the secrets of the stack, and the
	// values it would generate.
	StackPlan struct {
		Stack    string        `json:"stack"`
		Region   string        `json:"region"`
		Releases []ReleasePlan `json:"releases"`
		Generate []string      `json:"generate"`
		Secrets  []SecretPlan  `json:"secrets"`
		Outputs  []Output      `json:"outputs"`
	}

	// Output is an output of a stack; Value is nil for a sensitive one.
	Output struct {
		Name        string          `json:"name"`
		Description string          `json:"description,omitempty"`
		Value       json.RawMessage `json:"value,omitempty"`
		Sensitive   bool            `json:"sensitive,omitempty"`
	}

	// ReleaseRef names a release.
	ReleaseRef struct {
		Namespace string `json:"namespace"`
		Name      string `json:"name"`
	}

	// ModuleRef names the module of a release and its version.
	ModuleRef struct {
		Name    string `json:"name"`
		Version string `json:"version"`
	}

	// ReleasePlan is what an apply would do to a release: install,
	// upgrade, unchanged, disabled or remove.
	ReleasePlan struct {
		Release ReleaseRef `json:"release"`
		Action  string     `json:"action"`
		Module  ModuleRef  `json:"module"`
		// Changes are the changes per resource of an upgrade, as the
		// servers' dry run answers them; an install has none.
		Changes []ResourceChange `json:"changes"`
		// TakesOver says whose the release is when an apply would take it
		// over.
		TakesOver string `json:"takes_over"`
		// Warnings are what the servers' dry run said of the release
		// (a configuration that leaves it and keeps its values, a quota
		// still in use, ...).
		Warnings []string `json:"warnings,omitempty"`
		// Drift are the drifted resources of an upgrade whose content is
		// that of the current revision: the servers plan a drifted release
		// as an upgrade, which applies it again. Empty for a release whose
		// content changed, and from servers that skip a drifted release
		// of unchanged content.
		Drift []Drift `json:"drift,omitempty"`
	}

	// ResourceChange is the change of one resource of a release: create,
	// update or delete.
	ResourceChange struct {
		Kind   string `json:"kind"`
		Name   string `json:"name"`
		Action string `json:"action"`
		// Error is why the servers would refuse the change; Diff the
		// lines of a job's diff. Servers before Rigger's G27 send neither.
		Error string   `json:"error,omitempty"`
		Diff  []string `json:"diff,omitempty"`
		// NotChecked says why the servers did not compare the resource:
		// the token of the plan may not read (or write) it. The change is
		// then no finding of the plan, only what the token could not see.
		NotChecked string `json:"not_checked,omitempty"`
		// Owner is the release ("<namespace>/<name>") that owns the
		// resource now when that is another one, or Unowned for one that
		// exists and no release owns: an apply takes it over only with
		// adopt.
		Owner string `json:"owner,omitempty"`
		// Purge says which secrets and secret engines an apply deletes with
		// a namespace, as counts ("2 secret(s), 1 secret engine(s)"): it
		// does so only with PurgeSecrets.
		Purge string `json:"purge,omitempty"`
	}

	// SecretPlan is what an apply would do to a secret of the stack:
	// create, keep or overwrite.
	SecretPlan struct {
		Path   string `json:"path"`
		Action string `json:"action"`
	}

	// StackStatus is the status of a stack: the releases it owns, their
	// current revision and drift.
	StackStatus struct {
		Stack    string
		Releases []ReleaseStatus
	}

	// ReleaseStatus is a release a stack owns and what drifted of it.
	ReleaseStatus struct {
		Revision Revision `json:"revision"`
		Drift    []Drift  `json:"drift"`
	}

	// Revision is the current revision of a release; Owner is the stack
	// as <namespace>/<name>.
	Revision struct {
		Release ReleaseRef `json:"release"`
		Number  uint64     `json:"number"`
		Module  ModuleRef  `json:"module"`
		Owner   string     `json:"owner"`
		Status  string     `json:"status"`
	}

	// Drift is what differs of a resource of a release from its revision.
	Drift struct {
		Kind   string `json:"kind"`
		Name   string `json:"name"`
		Detail string `json:"detail"`
	}

	// operation is an operation: the answer of an apply, and the object
	// rigger.norca.io/Operation, whose spec and status have the same keys.
	operation struct {
		Name   string `json:"name"`
		Status struct {
			Phase    string             `json:"phase"`
			Error    string             `json:"error"`
			Plan     []operationRelease `json:"plan"`
			Outcomes []operationRelease `json:"outcomes"`
		} `json:"status"`
	}

	operationRelease struct {
		Namespace string `json:"namespace"`
		Release   string `json:"release"`
		Action    string `json:"action"`
		// Revision is a number with a fraction in the object: its status
		// is stored without a type, and the servers write 1 as 1.0.
		Revision float64 `json:"revision"`
		Skipped  bool    `json:"skipped"`
		Failed   bool    `json:"failed"`
	}

	operationLog struct {
		Lines []struct {
			Seq  uint64
			Line map[string]any
		}
		Phase    string
		Finished bool
		// LogUnavailable says why the page has no records.
		LogUnavailable string
	}
)

// The actions of a plan that change nothing.
const (
	actionUnchanged = "unchanged"
	actionDisabled  = "disabled"
	actionRemove    = "remove"
	secretKeep      = "keep"
)

// apiError is an answer of the servers that is not the one asked for.
type apiError struct {
	Status int
	Body   string
}

// StatusError is the error of an answer of the servers with this status, which is not
// the one that was wanted.
func StatusError(status int, body string) error { return &apiError{Status: status, Body: body} }

func (e *apiError) Error() string {
	text := clip(strings.TrimSpace(e.Body), maxMessageBytes)
	return fmt.Sprintf("HTTP %d: %s", e.Status, cmp.Or(text, http.StatusText(e.Status), "no text"))
}

// runningOperation is how the servers word the conflict of a stack that has
// an operation (riggerOperations.reserve in norca/norca/rigger_operation.go
// of Norca): "the stack <name> has a running operation, <operation>: ...".
const runningOperation = "has a running operation"

// Unowned is the Owner of a planned change of a resource that exists and
// that no release owns: made by hand, or by norca-deployer apply of a node
// plan (ReleaseOwnerNone of Norca).
const Unowned = "(no release)"

// StatusOf is the HTTP status of an error that is an answer of the servers, 0 for
// another one.
func StatusOf(err error) int {
	if e, ok := errors.AsType[*apiError](err); ok {
		return e.Status
	}
	return 0
}

// TakeOverMark is how a text plan marks a change of a resource an apply
// would take over: "(takes over: <owner>)" for one of another release,
// "(takes over: no release)" for one that exists and no release owns, ""
// for none.
func TakeOverMark(c ResourceChange) string {
	switch c.Owner {
	case "":
		return ""
	case Unowned:
		return "(takes over: no release)"
	default:
		return "(takes over: " + c.Owner + ")"
	}
}

// PurgeMark is how a text plan marks the delete of a namespace whose secrets
// go with it, "" for any other change.
func PurgeMark(c ResourceChange) string {
	if c.Purge == "" {
		return ""
	}

	return "(deletes its secrets too: " + c.Purge + ")"
}

// IsAdoptRefusal reports the servers' refusal of an apply that would take
// over a release, or a resource of another release or of none, without
// adopt: an HTTP 409 whose text names adopt.
func IsAdoptRefusal(err error) bool {
	e, ok := errors.AsType[*apiError](err)
	return ok && e.Status == http.StatusConflict && strings.Contains(e.Body, "adopt")
}

// isConflict reports the answer of the servers while another operation of
// the stack runs. Their other conflicts do not end by waiting, and are
// errors at once: a registry that was never synced, a release that became
// another's.
func isConflict(err error) bool {
	e, ok := errors.AsType[*apiError](err)
	return ok && e.Status == http.StatusConflict && strings.Contains(e.Body, runningOperation)
}

// answerError is an answer of the servers that this program can't read: a
// later try gets the same answer.
type answerError struct{ err error }

func (e *answerError) Error() string { return "the answer of the servers: " + e.err.Error() }
func (e *answerError) Unwrap() error { return e.err }

// isTransient reports a failure that a later try may not have: no answer,
// or an answer of a server in trouble (no leader). An answer that can't be
// read is none.
func isTransient(err error) bool {
	if _, unreadable := errors.AsType[*answerError](err); unreadable {
		return false
	}
	e, ok := errors.AsType[*apiError](err)
	return !ok || e.Status >= http.StatusInternalServerError || e.Status == http.StatusTooManyRequests
}

// Runner runs bindings against a cluster.
type Runner struct {
	Client APIClient
	// Report receives the steps of a run; nil drops them.
	Report func(Event)
	// Tree runs a tree binding; without it one is refused.
	Tree TreeApplier
	// Adopt takes over releases another stack or manager owns, and
	// resources that exist and no release owns: gitops run --adopt, never a
	// policy (a push must not take over releases). A tree binding's applier
	// reads it from the context of its run (AdoptOf).
	Adopt bool
	// AdoptFlag is the flag of the command that runs the bindings and takes
	// over for one run ("norca-deployer gitops run --adopt"): a refused
	// take-over names it (StackRun.AdoptFlag). Empty for a daemon's runs.
	AdoptFlag string
	// Unattended marks runs nobody started by hand (a webhook, the poll, a
	// change window): without verify keys such a run sends its stack even
	// to plan it only to servers that evaluate stacks in a process of their
	// own, as a run that applies does.
	Unattended bool

	// Sources are where the stacks of a run fetch their sources (Packer);
	// the zero value fetches into a temporary cache, anonymously.
	Sources Sources

	// Full sends every stack of a run without asking the servers first
	// whether it changed since their last apply (--full); the binding
	// option full does so for its runs.
	Full bool

	// isolation asks the servers of each region once for all the runs of
	// the runner (apply runs every binding of a plan with one).
	isolation IsolationCheck
}

// TreeApplier applies a fetched tree: a tree binding's run after the fetch
// and the verification (platform-management-design.md §11). The tree is
// built into stacks by norca-deployer workbook, which this package does not
// know.
type TreeApplier interface {
	// A non-nil isolation is asked before each stack of the tree is sent:
	// no signature vouches for the tree (StackRun.Isolation).
	ApplyTree(ctx context.Context, b *config.GitOpsBinding, fetched *FetchResult, origin *Origin, client APIClient, report func(Event), isolation *IsolationCheck) (*Result, error)
}

// TreeHealer is a TreeApplier that heals the drift of a tree binding's
// releases whose write-only secrets changed (writeOnlySecretTypes), which
// a rollback can't restore: a revision holds no secrets. HealTree builds
// the fetched tree with its value forms, so the secrets are resolved
// again, and applies the stacks of the drifted releases with the client
// it is given (the daemon's token), only when their plans apply those
// releases again as they were deployed; the guards of a run hold. The
// policy decided the heal: auto_apply does not hold a stack of it.
type TreeHealer interface {
	HealTree(ctx context.Context, b *config.GitOpsBinding, fetched *FetchResult, origin *Origin, client APIClient, report func(Event),
		isolation *IsolationCheck, drifted []DriftedRelease) (*Result, error)
}

// TreeLayers is a TreeApplier whose trees may take directories of the
// repository outside their subpath: the layers of a workbook, such as a
// region's workbook/regions/eu on top of workbook/fleet. LayerDirs names
// them from the fetched tree at subpath, by their paths in the repository;
// none when the tree has no layers. A layer that leaves the repository is
// an error.
type TreeLayers interface {
	LayerDirs(subpath string, files map[string][]byte) ([]string, error)
}

// treeManifest is the file at the root of a tree.
const treeManifest = "workbook.hcl"

// Run is one run of a binding: it fetches the stack directory as opts say,
// verifies the signature of its commit or tag, and has the servers plan and
// apply it (Sync). The secrets of the binding are resolved; opts are its
// fetch options, as an event or a flag changed them.
func (r *Runner) Run(ctx context.Context, b *config.GitOpsBinding, opts *FetchOptions, values map[string]any) (*Result, error) {
	res, err := r.run(ctx, b, opts, values)
	if res != nil {
		res.spec = deployPrint(b)
	}
	return res, err
}

func (r *Runner) run(ctx context.Context, b *config.GitOpsBinding, opts *FetchOptions, values map[string]any) (*Result, error) {
	// The binding's region first: a run the servers would refuse fetches
	// nothing.
	if err := r.checkRegion(ctx, b); err != nil {
		return nil, err
	}

	// --full is the binding option full for this run: the tree applier
	// reads it from the binding.
	if r.Full && !b.Full() {
		b = b.WithFull()
	}

	if b.IsSource() {
		return r.runSource(ctx, b, opts, values)
	}

	if b.IsTree() && r.Tree == nil {
		return nil, fmt.Errorf("gitops binding %s: a workbook binding needs the workbook commands of this program", b.Name)
	}

	// The region of the values files and of the subpath first: a run that
	// cannot read it fetches nothing.
	region, err := r.runRegion(ctx, b, opts)
	if err != nil {
		return nil, err
	}

	if opts, err = regionPath(b, opts, region); err != nil {
		return nil, err
	}

	res, err := r.fetch(ctx, b, opts)
	if err != nil {
		return nil, err
	}

	if err := r.syncRegistries(ctx, b); err != nil {
		return nil, fmt.Errorf("gitops binding %s: %w", b.Name, err)
	}

	// A freeze file at the root of the tree or the stack: the commit is
	// only planned until a commit removes it.
	frozen := takeFreeze(res)
	if frozen != "" {
		r.report(Event{Phase: PhasePlan, Details: fmt.Sprintf("%s is frozen (%s): %s; it is only planned", fetchedWhat(b), FreezeFile, frozen), Commit: res.CommitSHA})
		b = b.WithMode(config.GitOpsModePlanOnly)
	}

	isolation := r.isolationFor(b, opts)
	packer := r.packerFor(opts)
	defer packer.Close()

	if b.IsTree() {
		treeCtx := WithAdoptFlag(WithPacker(ctx, packer), r.AdoptFlag)
		if r.Adopt {
			// --adopt is this run's: the binding never carries it.
			treeCtx = WithAdopt(treeCtx)
		}
		out, err := r.Tree.ApplyTree(treeCtx, withRegion(b, region), res, OriginOf(opts.URL, res), r.Client, r.report, isolation)
		if err != nil {
			return nil, fmt.Errorf("gitops binding %s at commit %s: %w", b.Name, shortCommit(res.CommitSHA), err)
		}
		out.Frozen = frozen
		return out, nil
	}

	merged, err := valuesOf(b, region, res.Files, values)
	if err != nil {
		return nil, fmt.Errorf("gitops binding %s: %w", b.Name, err)
	}

	files, dir := stackFilesOf(res)

	run := &StackRun{
		Binding:   b.Name,
		Sensitive: b.SecretValues,
		Namespace: b.Namespace,
		Region:    b.Region,
		Files:     files,
		Dir:       dir,
		Packer:    packer,
		Values:    merged,
		Adopt:     r.Adopt,
		AdoptFlag: r.AdoptFlag,
		Prune:     b.Prune(),
		PlanOnly:  b.PlanOnly(),
		Commit:    res.CommitSHA,
		Origin:    OriginOf(opts.URL, res),
		Isolation: isolation,
		Full:      b.Full(),

		PurgeSecrets: b.PruneData(),
	}

	out, err := r.syncAndTest(ctx, b, run)
	if out != nil {
		out.Frozen = frozen
	}
	return out, err
}

// packerFor is the packer of a run of the binding whose repository opts
// name: the credentials, the TLS and the git path of its repository go to
// the sources on the same host, as the fetch of the binding uses them.
func (r *Runner) packerFor(opts *FetchOptions) *Packer {
	return &Packer{sources: r.Sources, git: CredentialsFor(opts), route: routeFor(opts)}
}

type packerKey struct{}

// WithPacker is ctx with the packer of a run, for the stacks a workbook
// binding builds (TreeApplier).
func WithPacker(ctx context.Context, p *Packer) context.Context {
	return context.WithValue(ctx, packerKey{}, p)
}

// PackerOf is the packer of the run of ctx (WithPacker); nil for none.
func PackerOf(ctx context.Context) *Packer {
	p, _ := ctx.Value(packerKey{}).(*Packer)
	return p
}

type adoptKey struct{}

// WithAdopt marks the run of ctx as one that takes over what another owner
// or no release has (gitops run --adopt): the tree applier of a workbook
// binding reads it (AdoptOf), since the binding never carries adopt.
func WithAdopt(ctx context.Context) context.Context {
	return context.WithValue(ctx, adoptKey{}, true)
}

// AdoptOf reports whether the run of ctx takes over what another owner or
// no release has (WithAdopt).
func AdoptOf(ctx context.Context) bool {
	adopt, _ := ctx.Value(adoptKey{}).(bool)
	return adopt
}

type adoptFlagKey struct{}

// WithAdoptFlag gives the run of ctx the flag of its command that takes
// over for one run (StackRun.AdoptFlag): the tree applier of a workbook
// reads it (AdoptFlagOf). "" changes nothing.
func WithAdoptFlag(ctx context.Context, flag string) context.Context {
	if flag == "" {
		return ctx
	}

	return context.WithValue(ctx, adoptFlagKey{}, flag)
}

// AdoptFlagOf is the flag of the command of the run of ctx that takes over
// (WithAdoptFlag); "" for none.
func AdoptFlagOf(ctx context.Context) string {
	flag, _ := ctx.Value(adoptFlagKey{}).(string)
	return flag
}

// fetchedWhat is what a binding fetches, for the events and the errors.
func fetchedWhat(b *config.GitOpsBinding) string {
	if b.IsTree() {
		return "the workbook"
	}
	return "the stack"
}

// fetch fetches the stack directory or the tree of a binding as opts say
// into memory, verifying the signature of its commit or tag, and reports
// it.
func (r *Runner) fetch(ctx context.Context, b *config.GitOpsBinding, opts *FetchOptions) (*FetchResult, error) {
	what := fetchedWhat(b)
	if b.IsTree() {
		opts.RootFile = treeManifest
	}

	source := fmt.Sprintf("%s (%s)", SanitizeURL(opts.URL), resolveRef(opts))
	if opts.Subpath != "" {
		source += ", directory " + opts.Subpath
	}
	r.report(Event{Phase: PhaseFetch, Details: "fetching " + what + " from " + source + " into memory", Commit: wantedCommit(opts)})

	res, err := FetchStackInMemory(ctx, opts)
	if err != nil {
		return nil, fmt.Errorf("gitops binding %s: fetching %s from %s: %w", b.Name, what, source, err)
	}
	if res.CommitSHA != "" && res.CommitSHA != wantedCommit(opts) {
		// At once: a run that fails after this failed for this commit.
		r.report(Event{Phase: PhaseFetch, Details: "fetched the commit " + shortCommit(res.CommitSHA), Commit: res.CommitSHA})
	}
	if res.ArchiveError != "" {
		r.report(Event{Phase: PhaseFetch, Details: "the archive API of the host was not used (" + res.ArchiveError + "): the repository was cloned", Commit: res.CommitSHA})
	}
	if b.IsTree() {
		if res, err = r.fetchLayers(ctx, b, opts, res); err != nil {
			return nil, err
		}
	} else if res, err = r.fetchStackDirs(ctx, b, opts, res); err != nil {
		return nil, err
	}
	if res.Signer != "" {
		r.report(Event{Phase: PhaseVerify, Details: res.Signature(), Commit: res.CommitSHA})
	}
	return res, nil
}

// fetchLayers fetches the workbook of a tree binding again with the layers
// its manifest names outside the subpath, at the commit of the first fetch:
// which directories they are is known only from the fetched manifest. The
// second fetch is verified as the first, and its limits hold for the
// workbook and its layers together. A workbook without layers is res.
func (r *Runner) fetchLayers(ctx context.Context, b *config.GitOpsBinding, opts *FetchOptions, res *FetchResult) (*FetchResult, error) {
	lt, ok := r.Tree.(TreeLayers)
	if !ok {
		return res, nil
	}
	dirs, err := lt.LayerDirs(res.Subpath, res.Files)
	if err != nil {
		return nil, fmt.Errorf("gitops binding %s: %w", b.Name, err)
	}
	if len(dirs) == 0 {
		return res, nil
	}

	more := *opts
	if res.CommitSHA != "" {
		more.CommitSHA = res.CommitSHA
	}
	more.Layers = dirs
	r.report(Event{Phase: PhaseFetch, Details: "fetching the layers " + strings.Join(dirs, ", ") + " of the workbook into memory", Commit: res.CommitSHA})

	all, err := FetchStackInMemory(ctx, &more)
	if err != nil {
		return nil, fmt.Errorf("gitops binding %s: fetching the layers of the workbook: %w", b.Name, err)
	}
	if all.ArchiveError != "" {
		r.report(Event{Phase: PhaseFetch, Details: "the archive API of the host was not used for the layers (" + all.ArchiveError + "): the repository was cloned", Commit: all.CommitSHA})
	}
	// Without a commit to pin it, the branch may have moved between the two
	// fetches: the manifest fetched second must name the same layers.
	again, err := lt.LayerDirs(all.Subpath, all.Files)
	if err != nil {
		return nil, fmt.Errorf("gitops binding %s: %w", b.Name, err)
	}
	if !slices.Equal(again, dirs) {
		return nil, fmt.Errorf("gitops binding %s: %w: the layers of the workbook changed between its two fetches (%s, then %s)",
			b.Name, ErrRetryLater, strings.Join(dirs, ", "), strings.Join(again, ", "))
	}
	return all, nil
}

// maxStackDirFetches bounds the fetches of the directories outside its
// subpath that a stack takes local modules and parts from: each finds those
// the modules fetched by the one before take in turn.
const maxStackDirFetches = 8

// fetchStackDirs fetches the stack of a binding again with the directories
// of the repository outside its subpath that it takes local modules and
// parts from (../modules), at the commit of the first fetch, as
// fetchLayers fetches the layers of a workbook: the stack is then packed
// from the repository, as norca rigger stack apply packs it from the
// checkout. Which directories they are is known only from the fetched
// files, and those of a module fetched may name more. Each fetch is
// verified as the first, and its limits hold for the stack and those
// directories together. A stack that takes nothing outside its subpath is
// res.
func (r *Runner) fetchStackDirs(ctx context.Context, b *config.GitOpsBinding, opts *FetchOptions, res *FetchResult) (*FetchResult, error) {
	if res.Subpath == "" {
		// A stack at the root of the repository has nothing outside it.
		return res, nil
	}

	var asked []string

	for fetches := 0; ; fetches++ {
		more, err := outsideDirs(ctx, res, asked)
		if err != nil {
			return nil, fmt.Errorf("gitops binding %s: %w", b.Name, err)
		}
		if len(more) == 0 {
			return res, nil
		}

		if fetches == maxStackDirFetches {
			return nil, fmt.Errorf("gitops binding %s: the local modules of the stack take directories outside it more than %d deep (%s)",
				b.Name, maxStackDirFetches, strings.Join(more, ", "))
		}

		asked = append(asked, more...)
		slices.Sort(asked)

		again := *opts
		if res.CommitSHA != "" {
			again.CommitSHA = res.CommitSHA
		}
		again.Layers = asked
		r.report(Event{Phase: PhaseFetch, Details: "fetching " + strings.Join(asked, ", ") + ", which the stack takes local modules from, into memory", Commit: res.CommitSHA})

		all, err := FetchStackInMemory(ctx, &again)
		if err != nil {
			return nil, fmt.Errorf("gitops binding %s: fetching the directories the stack takes local modules from: %w", b.Name, err)
		}
		if all.ArchiveError != "" {
			r.report(Event{Phase: PhaseFetch, Details: "the archive API of the host was not used for them (" + all.ArchiveError + "): the repository was cloned", Commit: all.CommitSHA})
		}
		// Without a commit to pin it, the branch may have moved between
		// the fetches: the stack fetched again must be the same.
		if all.CommitSHA != res.CommitSHA || !maps.EqualFunc(all.Files, res.Files, bytes.Equal) {
			return nil, fmt.Errorf("gitops binding %s: %w: the stack changed between its fetches", b.Name, ErrRetryLater)
		}
		res = all
	}
}

// outsideDirs are the directories of the repository outside the subpath of
// res that its stack reads its local modules and parts from, those its
// load looks for and does not find, but for those asked already: a
// directory asked has no more files. A directory below another is named
// rather than it.
func outsideDirs(ctx context.Context, res *FetchResult, asked []string) ([]string, error) {
	probe := &probeFS{fsys: mapFS(repositoryFiles(res)), missing: map[string]bool{}}
	if err := readStack(ctx, probe, res.Subpath); err != nil {
		return nil, err
	}

	var dirs []string
	for p := range probe.missing {
		if _, below := belowSubpath(p, res.Subpath); below || p == "." || p == res.Subpath || strings.HasPrefix(res.Subpath, p+"/") {
			continue
		}
		dirs = append(dirs, p)
	}

	// The deepest only: a module in modules/app is looked for as modules
	// and as modules/app.
	slices.Sort(dirs)
	dirs = slices.DeleteFunc(dirs, func(d string) bool {
		return slices.ContainsFunc(dirs, func(o string) bool { return strings.HasPrefix(o, d+"/") })
	})

	return slices.DeleteFunc(dirs, func(d string) bool {
		return slices.ContainsFunc(asked, func(a string) bool { return d == a || strings.HasPrefix(d, a+"/") })
	}), nil
}

// stackFilesOf are the files of the fetched stack of res and its directory
// in them: those of the stack directory alone ("") when nothing outside it
// was fetched, else those of the repository with the stack in its subpath.
func stackFilesOf(res *FetchResult) (map[string][]byte, string) {
	if len(res.Layers) == 0 {
		return res.Files, ""
	}
	return repositoryFiles(res), res.Subpath
}

// repositoryFiles are the fetched files of res by their paths in the
// repository: those of its subpath and of its layers.
func repositoryFiles(res *FetchResult) map[string][]byte {
	files := make(map[string][]byte, len(res.Files)+len(res.Layers))
	maps.Copy(files, res.Layers)
	for name, data := range res.Files {
		files[path.Join(res.Subpath, name)] = data
	}
	return files
}

// takeFreeze takes the freeze file out of the fetched files and returns its
// reason; "" when there is none.
func takeFreeze(res *FetchResult) string {
	data, ok := res.Files[FreezeFile]
	if !ok {
		return ""
	}
	delete(res.Files, FreezeFile)
	return FreezeReason(data)
}

// isolationFor is the isolation check of a run: no signature vouches for
// the stack (the options of a run decide, not the verify block of the
// plan), so the servers get it to apply, or to plan unattended, only when
// they evaluate stacks in a process of their own; a plan run by hand needs
// no such servers.
func (r *Runner) isolationFor(b *config.GitOpsBinding, opts *FetchOptions) *IsolationCheck {
	if len(opts.VerifyKeys) == 0 && (!b.PlanOnly() || r.Unattended) {
		return &r.isolation
	}
	return nil
}

// HealTree heals the drifted releases of a tree binding whose write-only
// secrets changed (Reconciler.heal): it fetches the commit opts pin (the
// binding's last good commit), verified as a run's, and has the tree
// healer apply the stacks of those releases again with the runner's
// client. A commit with a freeze file heals nothing.
func (r *Runner) HealTree(ctx context.Context, b *config.GitOpsBinding, opts *FetchOptions, drifted []DriftedRelease) (*Result, error) {
	healer, ok := r.Tree.(TreeHealer)
	if !b.IsTree() || !ok {
		return nil, fmt.Errorf("gitops binding %s: only the workbook commands of this program apply a workbook again to heal it", b.Name)
	}
	if wantedCommit(opts) == "" {
		return nil, fmt.Errorf("gitops binding %s: the heal names no commit to apply again", b.Name)
	}

	// The subpath may name the region, as in a run.
	region, err := r.runRegion(ctx, b, opts)
	if err != nil {
		return nil, err
	}
	if opts, err = regionPath(b, opts, region); err != nil {
		return nil, err
	}

	res, err := r.fetch(ctx, b, opts)
	if err != nil {
		return nil, err
	}
	if frozen := takeFreeze(res); frozen != "" {
		return nil, fmt.Errorf("gitops binding %s: the workbook at commit %s is frozen (%s): no drift is healed from it", b.Name, shortCommit(res.CommitSHA), frozen)
	}

	packer := r.packerFor(opts)
	defer packer.Close()

	out, err := healer.HealTree(WithPacker(ctx, packer), withRegion(b, region), res, OriginOf(opts.URL, res), r.Client, r.report, r.isolationFor(b, opts), drifted)
	if err != nil {
		return nil, fmt.Errorf("gitops binding %s at commit %s: %w", b.Name, shortCommit(res.CommitSHA), err)
	}
	return out, nil
}

// FreezeFile is the file at the root of a tree or a stack that freezes it:
// a binding only plans its commits while it is there, and heals no drift.
const FreezeFile = "freeze"

// FreezeReason is the first line of a freeze file, the reason of the freeze.
func FreezeReason(data []byte) string {
	for line := range strings.SplitSeq(string(data), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			return clip(line, 200)
		}
	}
	return "no reason given"
}

// syncAndTest syncs the stack of a binding and, with policy.test, tests
// what the apply changed; with on_test_failure = rollback it first reads
// the revisions to go back to.
func (r *Runner) syncAndTest(ctx context.Context, b *config.GitOpsBinding, run *StackRun) (*Result, error) {
	var before map[ReleaseRef]uint64
	if b.RollsBackTests() && !run.PlanOnly {
		var err error
		if before, err = r.revisions(ctx, run); err != nil {
			return nil, fmt.Errorf("gitops binding %s: the revisions before the run: %w", b.Name, err)
		}
	}

	out, err := r.Sync(ctx, run)
	if err != nil || out.Outcome != OutcomeApplied || !b.TestsAfterApply() {
		return out, err
	}

	return out, r.testApplied(ctx, b, out, before)
}

// revisions reads the deployed revision of each release a stack owns.
func (r *Runner) revisions(ctx context.Context, run *StackRun) (map[ReleaseRef]uint64, error) {
	st, err := r.Status(ctx, run)
	if err != nil {
		return nil, err
	}

	out := make(map[ReleaseRef]uint64, len(st.Releases))
	for _, rs := range st.Releases {
		out[rs.Revision.Release] = rs.Revision.Number
	}

	return out, nil
}

// testApplied runs the tests of the releases an applied operation
// installed or upgraded (policy.test, 5.10); the first failure ends it,
// wrapped in ErrTestFailed. With before (on_test_failure = rollback) the
// upgraded releases are then rolled back to those revisions, newest first;
// a release the run installed is left installed: removing it is a prune.
func (r *Runner) testApplied(ctx context.Context, b *config.GitOpsBinding, res *Result, before map[ReleaseRef]uint64) error {
	var failure error

	for _, o := range res.Releases {
		if o.Skipped || o.Failed || (o.Action != "install" && o.Action != "upgrade") {
			continue
		}

		if res.Waits(o.Release) {
			// The new version does not run before the approval.
			r.report(Event{Phase: PhaseApply, Details: "the release " + o.Release.Namespace + "/" + o.Release.Name + " is not tested: its deployment waits for approval"})

			continue
		}

		tr, err := TestRelease(ctx, r.Client, o.Release, b.Region)
		if err != nil {
			failure = err

			break
		}

		if !tr.Succeeded {
			failure = fmt.Errorf("%w: %s", ErrTestFailed, tr.Failure())

			break
		}

		r.report(Event{Phase: PhaseApply, Details: "the test of the release " + o.Release.Namespace + "/" + o.Release.Name + " passed"})
	}

	if failure == nil {
		return nil
	}

	failure = fmt.Errorf("gitops binding %s at commit %s: %w", b.Name, shortCommit(res.Commit), failure)
	if before == nil {
		return failure
	}

	var errs []error

	for _, o := range slices.Backward(res.Releases) {
		if o.Skipped || (o.Action != "install" && o.Action != "upgrade") {
			continue
		}

		name := o.Release.Namespace + "/" + o.Release.Name

		rev := before[o.Release]
		if rev == 0 {
			r.report(Event{Phase: PhaseApply, Details: "the release " + name + " was installed by this run and is left installed"})

			continue
		}

		now, err := RollbackRelease(ctx, r.Client, o.Release, b.Region, rev)
		if err != nil {
			errs = append(errs, err)

			continue
		}

		r.report(Event{Phase: PhaseApply, Details: fmt.Sprintf("rolled the release %s back to revision %d (now revision %d)", name, rev, now)})
	}

	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("%w; the rollback failed: %w", failure, err)
	}

	return fmt.Errorf("%w; the releases were rolled back", failure)
}

func (r *Runner) report(e Event) {
	if r.Report != nil {
		r.Report(e)
	}
}

// Sync has the servers bring the cluster to a fetched stack. Unless the run
// is Full it first asks the servers whether the stack changed since their
// last apply (CheckStacks): an unchanged one is not sent, and is in sync. It
// plans the stack; when the plan has nothing to do the stack is in sync, and
// a run that only plans stops there too. Otherwise it starts the apply and
// follows its operation to the end, passing on the records of its log. An
// operation that ends Interrupted is applied again, maxApplies times at
// most. While another operation of the stack runs (the HTTP 409 that names
// it) it waits and plans again, for deployTimeout at most. Every wait ends
// with ctx.
func (r *Runner) Sync(ctx context.Context, run *StackRun) (*Result, error) {
	s, err := r.newSync(ctx, run)
	if err != nil {
		return nil, err
	}

	if !run.Full {
		if res, err := s.check(ctx); res != nil || err != nil {
			return res, err
		}
	}

	return s.do(ctx)
}

// check asks the servers whether the stack of s changed since their last
// apply: the result of the run when it did not, nil when it is to be sent.
func (s *stackSync) check(ctx context.Context) (*Result, error) {
	entry, err := s.checkEntry(ctx)
	if err != nil {
		return nil, err
	}

	if entry.sent {
		// A published stack has no package to compare: it is sent.
		return nil, nil
	}

	checks, err := CheckStacks(ctx, []*CheckEntry{entry}, s.runner.report)
	if err != nil {
		return nil, s.errorf("%w", err)
	}

	c := checks[0]
	if c.Unchanged {
		s.stack = c.Stack
		s.report(PhasePlan, "the stack %s is %s: the servers applied it last as it is", s.stack, NotSent)

		res := s.result(OutcomeInSync)
		res.Unchanged = true

		return res, nil
	}

	// A new stack is sent without a word: it is the first apply.
	if s.sendReason = c.SendReason(); s.sendReason != "" && c.Reason != checkReasonNew {
		s.report(PhasePlan, "the stack %s is sent: %s", c.Stack, s.sendReason)
	}

	return nil, nil
}

// Plan has the servers plan a stack and returns their plan and warnings,
// applying nothing. While another operation of the stack runs it waits, as
// Sync does. A tree plans every stack this way before it applies one.
func (r *Runner) Plan(ctx context.Context, run *StackRun) (*StackPlan, []string, error) {
	s, err := r.newSync(ctx, run)
	if err != nil {
		return nil, nil, err
	}

	for {
		resp, err := s.plan(ctx)
		if isConflict(err) {
			if err := s.waitForOther(ctx, PhasePlan, err); err != nil {
				return nil, nil, err
			}
			continue
		}
		if err != nil {
			return nil, nil, s.errorf("plan: %w", err)
		}

		s.reportPlan(resp)
		return resp.Plan, resp.Warnings, nil
	}
}

// Status has the servers read the releases a stack owns, their revision
// and drift, changing nothing.
func (r *Runner) Status(ctx context.Context, run *StackRun) (*StackStatus, error) {
	s, err := r.newSync(ctx, run)
	if err != nil {
		return nil, err
	}

	var out StackStatus
	if err := s.call(ctx, requestTimeout, http.MethodPut, "/v1/rigger/stack/status", s.query(), s.body, &out); err != nil {
		return nil, s.errorf("status: %w", err)
	}
	return &out, nil
}

// newSync builds the request body of a run: the stack as a package, its
// values and its options. A run with an isolation check asks the servers
// first: every request that sends the stack starts here.
func (r *Runner) newSync(ctx context.Context, run *StackRun) (*stackSync, error) {
	s := &stackSync{runner: r, run: run}

	if run.Isolation != nil {
		if err := run.Isolation.Check(ctx, r.Client, run.Namespace, run.Region); err != nil {
			return nil, s.errorf("%w", err)
		}
	}

	req := stackRequest{Source: run.Source, Version: run.Version, Prune: run.Prune, Adopt: run.Adopt, PurgeSecrets: run.PurgeSecrets, Origin: run.Origin}
	switch {
	case run.Source != "":
	case run.Package != nil:
		req.Files = run.Package
	default:
		packer := run.Packer
		if packer == nil {
			packer = &Packer{}
		}
		pk, warnings, err := packer.packIn(ctx, run.Files, run.Dir)
		if err != nil {
			return nil, s.errorf("%w", err)
		}
		for _, w := range warnings {
			r.report(Event{Phase: PhaseVerify, Details: w, Commit: run.Commit})
		}
		req.Files, s.name = pk.archive, pk.stack
	}
	s.archive = req.Files
	var err error
	if len(run.Values) > 0 {
		if req.ValuesJSON, err = json.Marshal(run.Values); err != nil {
			return nil, s.errorf("values: %w", err)
		}
	}
	if s.body, err = json.Marshal(req); err != nil {
		return nil, s.errorf("%w", err)
	}

	return s, nil
}

// stackSync is the state of one Sync.
type stackSync struct {
	runner *Runner
	run    *StackRun
	body   []byte

	// archive is the package the body sends, nil for a published stack;
	// name the name of the stack it records, once known (checkEntry).
	archive []byte
	name    string
	// sendReason is why the servers' check had the stack sent, in words.
	sendReason string

	// stack is the name of the stack, once a plan answered it.
	stack string
	// operation is the operation that runs or ran last.
	operation string
	// conflictSince is when the servers first answered that another
	// operation of the stack runs; zero when they did not.
	conflictSince time.Time
	// lastPlan is the plan as it was reported last.
	lastPlan string
}

// errorf is an error of the run: it names the binding, the stack, the
// commit and the operation, as far as they are known.
func (s *stackSync) errorf(format string, args ...any) error {
	what := s.run.label()
	// A tree names the stack in its label already: named once.
	if s.stack != "" && !strings.HasSuffix(what, "stack "+s.stack) {
		what += ": stack " + s.stack
	}
	if s.run.Commit != "" {
		what += " at commit " + shortCommit(s.run.Commit)
	}
	if s.operation != "" {
		what += ": operation " + s.operation
	}
	return fmt.Errorf("%s: %w", what, fmt.Errorf(format, args...))
}

// shortCommit is a commit as a text names it.
func shortCommit(commit string) string {
	return clip(commit, 12)
}

func (s *stackSync) report(phase, format string, args ...any) {
	s.runner.report(Event{
		Phase: phase, Details: fmt.Sprintf(format, args...),
		Stack: s.stack, Commit: s.run.Commit, Operation: s.operation,
	})
}

func (s *stackSync) result(outcome string) *Result {
	return &Result{Outcome: outcome, Stack: s.stack, Commit: s.run.Commit, Operation: s.operation, SendReason: s.sendReason}
}

func (s *stackSync) do(ctx context.Context) (*Result, error) {
	// changed are the releases that operations which were interrupted
	// changed: they are of the run as much as those of the operation
	// that ends it (tests, gates, the applied commit), also when the plan
	// after them has nothing left to do.
	var changed []ReleaseOutcome
	for applies := 1; ; {
		plan, err := s.plan(ctx)
		if isConflict(err) {
			if err := s.waitForOther(ctx, PhasePlan, err); err != nil {
				return nil, err
			}
			continue
		}
		if err != nil {
			return nil, s.errorf("plan: %w", err)
		}

		if !s.reportPlan(plan) {
			if len(changed) > 0 {
				s.report(PhasePlan, "the stack %s is in sync: the interrupted operations did what was to do", s.stack)
				res := s.result(OutcomeApplied)
				res.Releases = changed
				res.Outputs = s.reportOutputs(plan.Plan.Outputs)
				res.Gated = s.gates(ctx, res.Releases)
				return res, nil
			}
			s.report(PhasePlan, "the stack %s is in sync: nothing to do", s.stack)
			return s.result(OutcomeInSync), nil
		}
		if s.run.PlanOnly {
			s.report(PhasePlan, "the binding only plans: nothing is applied")
			return s.result(OutcomePlanned), nil
		}
		// The servers refuse such an apply; the plan says it without a try.
		if err := s.run.checkTakeOver(plan.Plan); err != nil {
			return nil, s.errorf("%w", err)
		}
		if s.run.Check != nil {
			if err := s.run.Check(plan.Plan); err != nil {
				return nil, s.errorf("%w", err)
			}
		}
		if err := s.run.checkPurge(plan.Plan); err != nil {
			return nil, s.errorf("%w", err)
		}

		op, err := s.apply(ctx)
		if isConflict(err) {
			if err := s.waitForOther(ctx, PhaseApply, err); err != nil {
				return nil, err
			}
			continue
		}
		if err != nil {
			if IsAdoptRefusal(err) && !s.run.Adopt && s.run.AdoptFlag != "" {
				// The servers' refusal names adopt; the command that ran
				// has its own flag for it.
				return nil, s.errorf("apply: %w\n%s", err, s.run.adoptAdvice())
			}
			return nil, s.errorf("apply: %w", err)
		}
		s.conflictSince = time.Time{}
		s.operation = op.Name
		s.report(PhaseApply, "operation %s of the stack %s started: %d releases", op.Name, s.stack, len(op.Status.Plan))

		end, err := s.follow(ctx, op.Name)
		if err != nil {
			return nil, s.errorf("%w", err)
		}
		for _, o := range end.Status.Outcomes {
			if line, ok := outcomeLine(o); ok {
				s.report(PhaseApply, "%s", line)
			}
		}

		switch end.Status.Phase {
		case opSucceeded:
			s.report(PhaseApply, "operation %s succeeded", op.Name)
			res := s.result(OutcomeApplied)
			res.Releases = withChanged(changed, releaseOutcomes(end))
			res.Outputs = s.reportOutputs(plan.Plan.Outputs)
			// A job whose new version waits for approval ends the operation of
			// its release at the gate (deployed, Ready Unknown).
			res.Gated = s.gates(ctx, res.Releases)
			return res, nil
		case opInterrupted:
			changed = withChanged(changed, changedReleases(end))
			// The releases already done come back unchanged.
			if applies >= maxApplies {
				return nil, s.errorf("%s, as the %d before it", ending(end), applies-1)
			}
			applies++
			s.report(PhaseApply, "operation %s was %s: applying again, try %d of %d", op.Name, ending(end), applies, maxApplies)
			// What follows is of the next operation.
			s.operation = ""
		default:
			return nil, s.errorf("%w", endedError(end))
		}
	}
}

// ServersError is the first change of the plan p that the servers would not take, over all
// releases, also over one that stays. They refuse an apply of the whole plan for it. What
// changes in the cluster until then can cure it.
func (p *StackPlan) ServersError() error {
	for _, rp := range p.Releases {
		for _, c := range rp.Changes {
			if c.Error != "" {
				return fmt.Errorf("the servers refuse the %s %s of the release %s/%s: %s", c.Kind, c.Name, rp.Release.Namespace, rp.Release.Name, c.Error)
			}
		}
	}
	return nil
}

// Refusal is why an apply of the plan p stops before its first change without the word of
// the run (Adopt, PurgeSecrets), nil when it does not.
func (run *StackRun) Refusal(p *StackPlan) error {
	if err := run.checkTakeOver(p); err != nil {
		return err
	}
	if err := run.checkPurge(p); err != nil {
		return err
	}
	if run.Adopt {
		return nil
	}
	// The servers refuse a resource of another owner too.
	for _, rp := range p.Releases {
		for _, c := range rp.Changes {
			if c.Owner == "" || rp.Action == actionRemove && !run.Prune {
				continue
			}
			owner := c.Owner
			if owner == Unowned {
				owner = "no release"
			}
			return fmt.Errorf("the %s %s of the release %s/%s is of %s: %s", c.Kind, c.Name, rp.Release.Namespace, rp.Release.Name, owner, run.adoptAdvice())
		}
	}
	return nil
}

// checkTakeOver refuses a plan with a release of another owner without the word of
// the run (Adopt).
func (run *StackRun) checkTakeOver(p *StackPlan) error {
	for _, rp := range p.Releases {
		if rp.TakesOver != "" && !run.Adopt {
			return fmt.Errorf("the release %s/%s is of %s: %s", rp.Release.Namespace, rp.Release.Name, rp.TakesOver, run.adoptAdvice())
		}
	}
	return nil
}

// checkPurge refuses a plan whose apply would delete the secrets of a
// namespace without the word of the run (PurgeSecrets), and names each. The
// servers refuse such an apply too.
func (run *StackRun) checkPurge(p *StackPlan) error {
	if run.PurgeSecrets {
		return nil
	}

	var namespaces []string
	for _, rp := range p.Releases {
		if rp.Action == actionRemove && !run.Prune {
			// It stays, and its namespaces with it.
			continue
		}
		for _, c := range rp.Changes {
			if c.Purge != "" {
				namespaces = append(namespaces, fmt.Sprintf("%s %s (%s) of the release %s/%s", c.Kind, c.Name, c.Purge, rp.Release.Namespace, rp.Release.Name))
			}
		}
	}
	if len(namespaces) == 0 {
		return nil
	}

	return fmt.Errorf("the secrets of these namespaces would be deleted with them: %s; nothing is applied: a GitOps binding deletes them "+
		"with prune and prune_data in its policy, norca rigger stack apply with --purge-secrets", strings.Join(namespaces, ", "))
}

// changedReleases are the releases an operation changed: neither failed,
// nor skipped, nor unchanged.
func changedReleases(op *operation) []ReleaseOutcome {
	var out []ReleaseOutcome
	for _, o := range releaseOutcomes(op) {
		if !o.Failed && !o.Skipped && o.Action != actionUnchanged {
			out = append(out, o)
		}
	}
	return out
}

// withChanged is the outcomes of a later operation with the releases
// earlier ones changed: where the later one found such a release unchanged
// or skipped it, the earlier change is what the run did; a later change
// or failure counts.
func withChanged(changed, later []ReleaseOutcome) []ReleaseOutcome {
	out := make([]ReleaseOutcome, 0, len(later)+len(changed))
	for _, o := range later {
		i := slices.IndexFunc(changed, func(c ReleaseOutcome) bool { return c.Release == o.Release })
		if i >= 0 && !o.Failed && (o.Skipped || o.Action == actionUnchanged) {
			o = changed[i]
		}
		out = append(out, o)
	}
	for _, c := range changed {
		if !slices.ContainsFunc(later, func(o ReleaseOutcome) bool { return o.Release == c.Release }) {
			out = append(out, c)
		}
	}
	return out
}

// releaseOutcomes are the outcomes of an operation by release.
func releaseOutcomes(op *operation) []ReleaseOutcome {
	out := make([]ReleaseOutcome, 0, len(op.Status.Outcomes))
	for _, o := range op.Status.Outcomes {
		out = append(out, ReleaseOutcome{
			Release: ReleaseRef{Namespace: o.Namespace, Name: o.Release}, Action: o.Action,
			Revision: uint64(o.Revision), Skipped: o.Skipped, Failed: o.Failed,
		})
	}
	return out
}

// Destroy has the servers uninstall every release the stack owns, and
// follows the operation. Nothing is planned first: the operation is the
// servers' StackDestroy. While another operation of the stack runs it
// waits, as Sync does.
func (r *Runner) Destroy(ctx context.Context, run *StackRun) (*Result, error) {
	s, err := r.newSync(ctx, run)
	if err != nil {
		return nil, err
	}

	for {
		var op operation
		err := s.call(ctx, requestTimeout, http.MethodPut, "/v1/rigger/stack/destroy", s.query(), s.body, &op)
		if isConflict(err) {
			if err := s.waitForOther(ctx, PhaseApply, err); err != nil {
				return nil, err
			}
			continue
		}
		if err != nil {
			return nil, s.errorf("destroy: %w", err)
		}
		if op.Name == "" {
			return nil, s.errorf("destroy: the servers answered without an operation")
		}

		s.operation = op.Name
		s.report(PhaseApply, "operation %s destroys the stack: %d releases", op.Name, len(op.Status.Plan))

		end, err := s.follow(ctx, op.Name)
		if err != nil {
			return nil, s.errorf("%w", err)
		}
		for _, o := range end.Status.Outcomes {
			if line, ok := outcomeLine(o); ok {
				s.report(PhaseApply, "%s", line)
			}
		}
		if end.Status.Phase != opSucceeded {
			return nil, s.errorf("%w", endedError(end))
		}

		s.report(PhaseApply, "operation %s succeeded", op.Name)
		res := s.result(OutcomeDestroyed)
		res.Releases = releaseOutcomes(end)
		return res, nil
	}
}

// operationEnded is an operation the servers ended without success (failed,
// cancelled): the same commit ends so again, whatever its error says (a
// health check of a job that names a refused connection), so it is not
// transient. An interrupted one (its server lost the leadership) is.
type operationEnded struct{ msg string }

func (e *operationEnded) Error() string { return e.msg }

// endedError is the error of an operation that did not succeed.
func endedError(op *operation) error {
	if op.Status.Phase == opInterrupted {
		return errors.New(ending(op))
	}
	return &operationEnded{msg: ending(op)}
}

// ending is how an operation ended: its phase and its error.
func ending(op *operation) string {
	phase := strings.ToLower(op.Status.Phase)
	if op.Status.Error == "" {
		return phase
	}
	return phase + " (" + clip(op.Status.Error, maxMessageBytes) + ")"
}

// query is the namespace and the region of the stack as a query.
func (s *stackSync) query() url.Values {
	q := url.Values{}
	if s.run.Namespace != "" {
		q.Set("namespace", s.run.Namespace)
	}
	if s.run.Region != "" {
		q.Set("region", s.run.Region)
	}
	return q
}

// call sends a request and reads its answer into out.
func (s *stackSync) call(ctx context.Context, timeout time.Duration, method, path string, q url.Values, body []byte, out any) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	if len(q) > 0 {
		path += "?" + q.Encode()
	}
	status, answer, err := s.runner.Client.API(ctx, method, path, body)
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		// Here and not later: the text of the error is cut, and then nobody finds a value at its end.
		return &apiError{Status: status, Body: values.Redact(answer, s.run.Sensitive)}
	}
	if err := json.Unmarshal([]byte(answer), out); err != nil {
		return &answerError{err: err}
	}
	return nil
}

func (s *stackSync) plan(ctx context.Context) (*stackPlanResponse, error) {
	var out stackPlanResponse
	if err := s.call(ctx, requestTimeout, http.MethodPut, "/v1/rigger/stack/plan", s.query(), s.body, &out); err != nil {
		return nil, err
	}
	if out.Plan == nil {
		return nil, errors.New("the servers answered without a plan")
	}
	s.stack = out.Plan.Stack
	return &out, nil
}

func (s *stackSync) apply(ctx context.Context) (*operation, error) {
	var out operation
	if err := s.call(ctx, requestTimeout, http.MethodPut, "/v1/rigger/stack/apply", s.query(), s.body, &out); err != nil {
		return nil, err
	}
	if out.Name == "" {
		return nil, errors.New("the servers answered without an operation")
	}
	return &out, nil
}

// waitForOther waits before the next try while another operation of the
// stack runs, as cause says.
func (s *stackSync) waitForOther(ctx context.Context, phase string, cause error) error {
	now, limit := time.Now(), cmp.Or(s.run.ConflictWait, deployTimeout)
	if s.conflictSince.IsZero() {
		s.conflictSince = now
		s.report(phase, "another operation of the stack runs (%v): waiting for its end, %s at most", cause, limit)
	}
	rest := limit - now.Sub(s.conflictSince)
	if rest <= 0 {
		// The commit is good: the next poll tries again (ErrRetryLater),
		// not only a new commit.
		return s.errorf("%w after %s: %w", ErrOperationRuns, limit, cause)
	}
	if err := sleep(ctx, min(conflictWait, rest)); err != nil {
		return s.errorf("waiting for another operation of the stack: %w", err)
	}
	return nil
}

// follow passes on the log of an operation until it ends, and returns the
// operation as it ended. A read that fails is tried again: the leader may
// have changed, which ends the operation as Interrupted.
func (s *stackSync) follow(ctx context.Context, name string) (*operation, error) {
	path := "/v1/rigger/operation/" + url.PathEscape(name) + "/log"
	var after uint64
	noLog := false

	for failures := 0; ; {
		q := s.query()
		q.Set("wait", logWait.String())
		if after > 0 {
			q.Set("after", strconv.FormatUint(after, 10))
		}

		start := time.Now()
		var page operationLog
		if err := s.call(ctx, logWait+readTimeout, http.MethodGet, path, q, nil, &page); err != nil {
			if failures++; ctx.Err() != nil || !isTransient(err) || failures >= maxReadFailures {
				return nil, fmt.Errorf("reading its log: %w", err)
			}
			if err := sleep(ctx, pollInterval); err != nil {
				return nil, fmt.Errorf("reading its log: %w", err)
			}
			continue
		}
		failures = 0

		if page.LogUnavailable != "" && !noLog {
			noLog = true
			s.report(PhaseOperation, "the log of the operation can't be read (%s): following its phase", clip(page.LogUnavailable, maxMessageBytes))
		}
		for _, l := range page.Lines {
			after = max(after, l.Seq)
			if line, ok := logLine(l.Line); ok {
				s.report(PhaseOperation, "%s", line)
			}
		}
		if page.Finished {
			break
		}
		// The servers hold a read for its records; one that came back at
		// once with none is not asked again at once.
		if len(page.Lines) == 0 {
			if rest := pollInterval - time.Since(start); rest > 0 {
				if err := sleep(ctx, rest); err != nil {
					return nil, fmt.Errorf("reading its log: %w", err)
				}
			}
		}
	}

	return s.ended(ctx, name)
}

// ended reads an operation whose log is finished, until it is no longer
// Running.
func (s *stackSync) ended(ctx context.Context, name string) (*operation, error) {
	path := "/v1/object/rigger.norca.io/Operation/" + url.PathEscape(name)

	for failures := 0; ; {
		var op operation
		err := s.call(ctx, readTimeout, http.MethodGet, path, s.query(), nil, &op)
		switch {
		case err == nil && op.Status.Phase != opRunning && op.Status.Phase != "":
			op.Name = name
			return &op, nil
		case err == nil:
			failures = 0
		default:
			if failures++; ctx.Err() != nil || !isTransient(err) || failures >= maxReadFailures {
				return nil, fmt.Errorf("reading how it ended: %w", err)
			}
		}
		if err := sleep(ctx, pollInterval); err != nil {
			return nil, fmt.Errorf("reading how it ended: %w", err)
		}
	}
}

// LimitedView says that a plan has not all, as its token may not read it.
const LimitedView = "the token may not read all of it"

// Summary says in one line what an apply of the plan would do, "" for nothing. It
// has counts and no names. LimitedView is in it, also alone, when the token of the
// plan may not read all of it: then nobody knows whether there is nothing to do.
func (p *StackPlan) Summary(prune bool) string {
	counts := map[string]int{}
	taken, hidden := 0, false
	for _, rp := range p.Releases {
		hidden = hidden || slices.ContainsFunc(rp.Changes, func(c ResourceChange) bool { return c.NotChecked != "" })
		switch {
		case rp.TakesOver != "":
			taken++
		case rp.Action == actionUnchanged, rp.Action == actionDisabled, rp.Action == actionRemove && !prune:
		default:
			counts[rp.Action]++
		}
	}
	var parts []string
	add := func(n int, one, what string) {
		switch {
		case n == 1:
			parts = append(parts, "1 "+one+what)
		case n > 1:
			parts = append(parts, fmt.Sprintf("%d %ss%s", n, one, what))
		}
	}
	for _, action := range slices.Sorted(maps.Keys(counts)) {
		add(counts[action], "release", " to "+action)
	}
	add(taken, "release", " to take over")
	changed := 0
	for _, sp := range p.Secrets {
		if sp.Action != secretKeep {
			changed++
		}
	}
	add(changed, "secret", " to write")
	add(len(p.Generate), "value", " to generate")
	if hidden {
		parts = append(parts, LimitedView)
	}
	return strings.Join(parts, ", ")
}

// reportPlan reports a plan, once while it stays the same, and returns
// whether an apply would change something: a release to install, upgrade
// or, with prune, remove; a secret to write; a value to generate.
func (s *stackSync) reportPlan(resp *stackPlanResponse) bool {
	plan := resp.Plan
	counts := map[string]int{}
	var lines []string
	changes := false

	for _, rp := range plan.Releases {
		counts[rp.Action]++
		line := fmt.Sprintf("%s %s/%s", rp.Action, rp.Release.Namespace, rp.Release.Name)
		switch {
		case rp.TakesOver != "":
			// An apply would make the release the stack's.
			line += fmt.Sprintf(": module %s %s (takes it over from %s)", rp.Module.Name, rp.Module.Version, rp.TakesOver)
		case rp.Action == actionUnchanged || rp.Action == actionDisabled:
			continue
		case rp.Action == actionRemove && !s.run.Prune:
			lines = append(lines, line+": the stack no longer has it; it stays, as prune is off")
			continue
		case rp.Action == actionRemove:
			line += ": the stack no longer has it"
		default:
			line += fmt.Sprintf(": module %s %s", rp.Module.Name, rp.Module.Version)
		}
		const shown = 10
		hidden := 0
		for i, c := range rp.Changes {
			// Secrets that go are never left out.
			if i >= shown && c.Purge == "" {
				hidden++
				continue
			}
			line += fmt.Sprintf("; %s %s: %s", c.Kind, c.Name, c.Action)
			if mark := TakeOverMark(c); mark != "" {
				line += " " + mark
			}
			if mark := PurgeMark(c); mark != "" {
				line += " " + mark
			}
		}
		if hidden > 0 {
			line += fmt.Sprintf("; and %d more", hidden)
		}
		lines = append(lines, line)
		changes = true
	}
	for _, sp := range plan.Secrets {
		if sp.Action != secretKeep {
			lines = append(lines, fmt.Sprintf("secret %q: %s", sp.Path, sp.Action))
			changes = true
		}
	}
	if len(plan.Generate) > 0 {
		lines = append(lines, "generates "+strings.Join(plan.Generate, ", "))
		changes = true
	}
	for _, w := range resp.Warnings {
		lines = append(lines, "warning: "+clip(w, maxMessageBytes))
	}

	var summary []string
	for _, action := range slices.Sorted(maps.Keys(counts)) {
		summary = append(summary, fmt.Sprintf("%d %s", counts[action], action))
	}
	head := fmt.Sprintf("plan of the stack %s (region %s): %s", plan.Stack, plan.Region, strings.Join(summary, ", "))
	if len(summary) == 0 {
		head = fmt.Sprintf("plan of the stack %s (region %s): no releases", plan.Stack, plan.Region)
	}

	if all := head + "\n" + strings.Join(lines, "\n"); all != s.lastPlan {
		s.lastPlan = all
		s.report(PhasePlan, "%s", head)
		for _, line := range lines {
			s.report(PhasePlan, "%s", line)
		}
	}
	return changes
}

// outcomeLine is what an operation did to a release; nothing for a release
// it had nothing to do with.
func outcomeLine(o operationRelease) (string, bool) {
	what := fmt.Sprintf("%s %s/%s", o.Action, o.Namespace, o.Release)
	switch {
	case o.Failed:
		return what + ": failed", true
	case o.Skipped:
		return what + ": skipped", true
	case o.Action == actionUnchanged || o.Action == actionDisabled:
		return "", false
	}
	return fmt.Sprintf("%s: done (revision %d)", what, uint64(o.Revision)), true
}

// logLine is a record of the log of an operation as one line: its level,
// its message and its attributes by name. The servers keep every record;
// those below INFO are not passed on.
func logLine(record map[string]any) (string, bool) {
	level, _ := record["level"].(string)
	if strings.HasPrefix(strings.ToUpper(level), "DEBUG") {
		return "", false
	}
	msg, _ := record["msg"].(string)

	var b strings.Builder
	b.WriteString(strings.TrimSpace(level + " " + msg))
	for _, key := range slices.Sorted(maps.Keys(record)) {
		if key == "level" || key == "msg" || key == "time" {
			continue
		}
		fmt.Fprintf(&b, " %s=%v", key, record[key])
	}
	return clip(b.String(), maxMessageBytes), true
}

// sleep waits for d or until ctx is done.
func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// nextStepsOutput is the output a stack shows its user after an apply, as
// rigger does after an install.
const nextStepsOutput = "next_steps"

// reportOutputs logs the outputs of an applied stack, the sensitive ones
// left out, and the text of next_steps; it returns them for the status.
func (s *stackSync) reportOutputs(outputs []Output) map[string]json.RawMessage {
	var out map[string]json.RawMessage

	for _, o := range outputs {
		if o.Sensitive || o.Value == nil {
			continue
		}

		if out == nil {
			out = map[string]json.RawMessage{}
		}

		// An output that is not sensitive can still carry a secret the
		// stack was sent in a variable that was not.
		o.Value = json.RawMessage(values.Redact(string(o.Value), s.run.Sensitive))
		out[o.Name] = o.Value

		if o.Name == nextStepsOutput {
			var text string
			if json.Unmarshal(o.Value, &text) == nil {
				s.report(PhaseApply, "next steps:\n%s", strings.TrimRight(text, "\n"))

				continue
			}
		}

		s.report(PhaseApply, "output %s = %s", o.Name, clip(string(o.Value), maxMessageBytes))
	}

	return out
}

// syncRegistries has the servers sync the registries of a binding in their
// order before the plan; a sync that fails stops the run.
func (r *Runner) syncRegistries(ctx context.Context, b *config.GitOpsBinding) error {
	for _, name := range b.SyncRegistries {
		if err := SyncRegistry(ctx, r.Client, name, b.Region); err != nil {
			return err
		}

		r.report(Event{Phase: PhasePlan, Details: "the registry " + name + " is synced"})
	}

	return nil
}

// SyncRegistry has the servers sync one registry, in the region when it
// is not "".
func SyncRegistry(ctx context.Context, client APIClient, name, region string) error {
	path := "/v1/rigger/registry/" + url.PathEscape(name) + "/sync"
	if region != "" {
		path += "?" + url.Values{"region": {region}}.Encode()
	}

	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()

	status, body, err := client.API(ctx, http.MethodPut, path, nil)
	if err != nil {
		return fmt.Errorf("syncing the registry %s: %w", name, err)
	}

	if status/100 != 2 {
		return fmt.Errorf("syncing the registry %s: %w", name, &apiError{Status: status, Body: body})
	}

	return nil
}

// valuesFile is a values file of a binding in the region of a run: its
// path in the stack directory, and whether it may be missing.
type valuesFile struct {
	Name     string
	Optional bool
}

// valuesFileNames are the values files of a binding in region, in their
// order (config.ValuesFile).
func valuesFileNames(b *config.GitOpsBinding, region string) ([]valuesFile, error) {
	res := make([]valuesFile, 0, len(b.ValuesFiles))

	for _, entry := range b.ValuesFiles {
		name, optional, err := config.ValuesFile(entry, region)
		if err != nil {
			return nil, err
		}

		res = append(res, valuesFile{Name: name, Optional: optional})
	}

	return res, nil
}

// valuesOf merges the values files of a binding in region, read from the
// fetched files in their order, and the inline values, which win per
// variable. A missing optional file is skipped.
func valuesOf(b *config.GitOpsBinding, region string, files map[string][]byte, inline map[string]any) (map[string]any, error) {
	if len(b.ValuesFiles) == 0 {
		return inline, nil
	}

	names, err := valuesFileNames(b, region)
	if err != nil {
		return nil, err
	}

	merged := map[string]any{}

	for _, f := range names {
		data, ok := files[f.Name]
		switch {
		case !ok && f.Optional:
			continue
		case !ok:
			return nil, fmt.Errorf("the values file %s is not in the stack directory", f.Name)
		}

		vals, err := values.ParseVars(data, f.Name)
		if err != nil {
			return nil, err
		}

		maps.Copy(merged, vals)
	}

	maps.Copy(merged, inline)

	return merged, nil
}

// checkRegion refuses a binding that names a region the servers the client
// reaches are not of. Every region is its own cluster, and the servers
// serve their own region only: they would refuse every request of the run.
// A binding that names no region is the servers' and is not checked.
func (r *Runner) checkRegion(ctx context.Context, b *config.GitOpsBinding) error {
	if b.Region == "" {
		return nil
	}

	servers, err := ServersRegion(ctx, r.Client)
	if err != nil {
		return fmt.Errorf("gitops binding %s: region %s: the region of the servers was not read (%w)", b.Name, b.Region, err)
	}

	if servers != b.Region {
		return fmt.Errorf("gitops binding %s: region %s is not the region of the servers (%s): every region is its own cluster; "+
			"run the binding against an address of region %s", b.Name, b.Region, servers, b.Region)
	}

	return nil
}

// runRegion is the region of a run: the one RegionPlaceholder stands for in
// the subpath (opts, which a flag may have changed) and the values files,
// and the one the stacks of a workbook binding are built for. It is the
// binding's region (checkRegion checked it), else the region of the
// servers, which is read only when the subpath or an entry names the region,
// or for a workbook binding: every region is its own cluster, so a binding
// that names none serves the region of its servers. The region must be a
// region name, so that it names a directory and a file of its own. It is
// known before the fetch: the subpath names what is fetched.
func (r *Runner) runRegion(ctx context.Context, b *config.GitOpsBinding, opts *FetchOptions) (string, error) {
	var what string

	switch {
	case strings.Contains(opts.Subpath, config.RegionPlaceholder):
		what = "the subpath names " + config.RegionPlaceholder
	case b.ValuesFilesNameRegion():
		what = "a values file names " + config.RegionPlaceholder
	case b.IsTree():
		what = "the workbook is built for the region of the run"
	default:
		return b.Region, nil
	}

	region := b.Region
	if region == "" {
		var err error
		if region, err = ServersRegion(ctx, r.Client); err != nil {
			return "", regionNotRead(b, what, err)
		}
	}

	if err := config.CheckRegionName(region); err != nil {
		return "", fmt.Errorf("gitops binding %s: %s: %w", b.Name, what, err)
	}

	return region, nil
}

// withRegion is b with the region of the run: a copy when b names none, so
// that the tree applier builds the stacks of a workbook binding for the
// region the run read.
func withRegion(b *config.GitOpsBinding, region string) *config.GitOpsBinding {
	if b.Region == region {
		return b
	}

	c := *b
	c.Region = region

	return &c
}

// ServersRegion is the region of the servers the client asks
// (GET /v1/regions, which needs no token right): the servers list their own
// region only.
func ServersRegion(ctx context.Context, client APIClient) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()

	status, body, err := client.API(ctx, http.MethodGet, "/v1/regions", nil)
	if err != nil {
		return "", err
	}
	if status != http.StatusOK {
		return "", &apiError{Status: status, Body: body}
	}
	var regions []string
	if err := json.Unmarshal([]byte(body), &regions); err != nil || len(regions) != 1 || regions[0] == "" {
		return "", fmt.Errorf("GET /v1/regions names no single region: %s", body)
	}
	return regions[0], nil
}

// regionNotRead is the error of a run that needs its region (what) when
// the region of the servers was not read (err). The binding's region spares
// the read.
func regionNotRead(b *config.GitOpsBinding, what string, err error) error {
	return fmt.Errorf("gitops binding %s: %s, and the region of the servers was not read (%w): "+
		"set region on the binding", b.Name, what, err)
}

// regionPath is opts with the region put in its subpath
// (config.BindingPath), so that a binding fetches stacks/regions/<region>;
// opts itself is left as it was. A subpath that names no region is
// opts.
func regionPath(b *config.GitOpsBinding, opts *FetchOptions, region string) (*FetchOptions, error) {
	if !strings.Contains(opts.Subpath, config.RegionPlaceholder) {
		return opts, nil
	}

	subpath, err := config.BindingPath(opts.Subpath, region)
	if err != nil {
		return nil, fmt.Errorf("gitops binding %s: %w", b.Name, err)
	}

	resolved := *opts
	resolved.Subpath = subpath

	return &resolved, nil
}
