// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package tree

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"maps"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/gitops"
	"github.com/bacanoo-io/norca-deployer/internal/values"
	"golang.org/x/crypto/scrypt"
)

// SavedPlanSchema names the shape of a saved plan.
const SavedPlanSchema = "norca.io/workbook/savedplan/v1"

// DefaultMaxPlanAge is how old a saved plan may be when it is applied.
const DefaultMaxPlanAge = 24 * time.Hour

// SavedPlan is a plan saved to be applied later as approved (design
// §7.13): what the tree was, which versions answered, and per stack the
// changes the servers planned. It holds no secret value, only digests and
// names; an apply builds and plans everything again and compares.
type SavedPlan struct {
	Schema    string    `json:"schema"`
	Tree      string    `json:"workbook"`
	Region    string    `json:"region"`
	TreeHash  string    `json:"workbook_hash"`
	Deployer  string    `json:"deployer"`
	Norca     []string  `json:"norca,omitempty"`
	Created   time.Time `json:"created"`
	Prune     bool      `json:"prune"`
	PruneJobs bool      `json:"prune_jobs"`
	PruneData bool      `json:"prune_data"`
	// Full: the plan was made with --full, every stack planned without the
	// servers' check; an apply of it plans the same way.
	Full        bool   `json:"full"`
	Fingerprint string `json:"fingerprint"`

	Stacks []SavedStack `json:"stacks"`
}

// SavedStack is the plan of one stack.
type SavedStack struct {
	Stack     string `json:"stack"`
	Namespace string `json:"namespace"`
	Digest    string `json:"digest"`
	// NotSent: the servers' check found the stack unchanged, so it was not
	// planned: the plan approves that it changes nothing.
	NotSent  bool                `json:"not_sent,omitempty"`
	Releases []SavedRelease      `json:"releases"`
	Secrets  []gitops.SecretPlan `json:"secrets,omitempty"`
	Generate []string            `json:"generate,omitempty"`
}

// SavedRelease is the plan of a release.
type SavedRelease struct {
	Release gitops.ReleaseRef `json:"release"`
	Action  string            `json:"action"`
	Module  gitops.ModuleRef  `json:"module"`
	Changes []SavedChange     `json:"changes,omitempty"`
}

// SavedChange is a planned change of a resource; Diff the lines of a job's
// diff, with the resolved secret values of the stack redacted.
type SavedChange struct {
	Kind   string   `json:"kind"`
	Name   string   `json:"name"`
	Action string   `json:"action"`
	Diff   []string `json:"diff,omitempty"`
	// Purge are the secrets that go with a namespace, as counts.
	Purge string `json:"purge,omitempty"`
}

// stackDigest is the digest of the files and the values of a built stack:
// a value is as much a part of what was planned as a file (replicas = 3
// planned is no replicas = 30 applied).
func stackDigest(s *Stack) string {
	h := sha256.New()

	for _, name := range slices.Sorted(maps.Keys(s.Files)) {
		fmt.Fprintf(h, "%s\x00%d\x00", name, len(s.Files[name]))
		h.Write(s.Files[name])
	}

	writeValues(h, s)

	return hex.EncodeToString(h.Sum(nil))
}

// valuesSalt names the use of the digest of the secret values of a stack.
const valuesSalt = "norca-deployer saved plan values\x00"

// writeValues writes the values of a stack into a digest: the plain ones as
// they are, those that hold a resolved secret together through scrypt, so
// that a saved plan, which is passed around, gives no fast way to try
// guesses at a secret, as a plain hash of it would.
func writeValues(h hash.Hash, s *Stack) {
	plain, secret := map[string]any{}, map[string]any{}

	for name, v := range s.Values {
		if holdsSecret(v, s.Sensitive) {
			secret[name] = v
		} else {
			plain[name] = v
		}
	}

	data := canonical(plain)
	fmt.Fprintf(h, "values\x00%d\x00", len(data))
	h.Write(data)

	if len(secret) == 0 {
		return
	}

	salt := valuesSalt + s.Region + "\x00" + s.Namespace + "\x00" + s.Name

	key, err := scrypt.Key(canonical(secret), []byte(salt), 1<<15, 8, 1, 32)
	if err != nil {
		// Only bad parameters fail, and these are fixed.
		panic(err)
	}

	fmt.Fprintf(h, "secret values\x00%x\x00", key)
}

// canonical is the JSON of values, with sorted keys; values that are no
// JSON (none are, as the decoders give them) in Go syntax, whose maps are
// sorted too.
func canonical(v map[string]any) []byte {
	data, err := json.Marshal(v)
	if err != nil {
		return fmt.Appendf(nil, "%#v", v)
	}

	return data
}

// holdsSecret tells whether a value, or a text in it, is a resolved secret.
func holdsSecret(v any, sensitive []string) bool {
	switch t := v.(type) {
	case string:
		return slices.Contains(sensitive, t)
	case map[string]any:
		for _, e := range t {
			if holdsSecret(e, sensitive) {
				return true
			}
		}
	case []any:
		for _, e := range t {
			if holdsSecret(e, sensitive) {
				return true
			}
		}
	}

	return false
}

// savedStack is the saved form of the plan of a stack.
func savedStack(s *Stack, p *gitops.StackPlan) SavedStack {
	out := SavedStack{
		Stack: s.Name, Namespace: s.Namespace, Digest: stackDigest(s),
		Releases: []SavedRelease{}, Secrets: p.Secrets, Generate: p.Generate,
	}

	for _, rp := range p.Releases {
		sr := SavedRelease{Release: rp.Release, Action: rp.Action, Module: rp.Module}

		for _, c := range rp.Changes {
			sc := SavedChange{Kind: c.Kind, Name: c.Name, Action: c.Action, Purge: c.Purge}
			for _, d := range c.Diff {
				sc.Diff = append(sc.Diff, values.Redact(d, s.Sensitive))
			}

			sr.Changes = append(sr.Changes, sc)
		}

		out.Releases = append(out.Releases, sr)
	}

	return out
}

// NewSavedPlan is the saved form of the plans of a run; full says the run
// planned every stack without the servers' check (--full).
func NewSavedPlan(t *Tree, region string, plans []*Planned, g Guards, full bool, versions *VersionReport, deployer string, now time.Time) *SavedPlan {
	sp := &SavedPlan{
		Schema: SavedPlanSchema, Tree: t.Manifest.Tree.Name, Region: region, Deployer: deployer, Created: now.UTC(),
		Prune: g.Prune, PruneJobs: g.PruneJobs, PruneData: g.PruneData, Full: full, Stacks: []SavedStack{},
	}

	if versions != nil {
		sp.Norca = slices.Sorted(maps.Keys(versions.Servers))
	}

	h := sha256.New()

	for _, p := range plans {
		ss := savedStack(p.Stack, p.Plan)
		ss.NotSent = p.NotSent
		sp.Stacks = append(sp.Stacks, ss)
		fmt.Fprintf(h, "%s\x00%s\x00", ss.Stack, ss.Digest)
	}

	sp.TreeHash = hex.EncodeToString(h.Sum(nil))
	sp.Fingerprint = fingerprint(sp.Stacks)

	return sp
}

// fingerprint is the digest of the changes of a plan.
func fingerprint(stacks []SavedStack) string {
	data, err := json.Marshal(stacks)
	if err != nil {
		return ""
	}

	sum := sha256.Sum256(data)

	return hex.EncodeToString(sum[:])
}

// WriteSavedPlan writes a saved plan to a file with mode 0600.
func WriteSavedPlan(path string, sp *SavedPlan) error {
	data, err := json.MarshalIndent(sp, "", "  ")
	if err != nil {
		return err
	}

	return os.WriteFile(path, append(data, '\n'), 0o600)
}

// PruneFlags names the prune flags that the plan was made with.
func (sp *SavedPlan) PruneFlags() string {
	return Guards{Prune: sp.Prune, PruneJobs: sp.PruneJobs, PruneData: sp.PruneData}.PruneFlags()
}

// ReadSavedPlan reads a saved plan. It is data to compare with, never
// instructions: an edited file can only make the apply refuse.
func ReadSavedPlan(path string) (*SavedPlan, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}

	var sp SavedPlan
	if err := json.Unmarshal(data, &sp); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}

	if sp.Schema != SavedPlanSchema {
		return nil, fmt.Errorf("%s: no saved plan of this program (schema %q, want %q)", path, sp.Schema, SavedPlanSchema)
	}

	return &sp, nil
}

// minor is the major.minor of a version; the text itself when it is none.
func minor(v string) string {
	sv, err := parseVersion(v)
	if err != nil {
		return v
	}

	return fmt.Sprintf("%d.%d", sv[0], sv[1])
}

// minors is the set of major.minor of versions, as a sorted text.
func minors(vs []string) string {
	set := map[string]bool{}
	for _, v := range vs {
		set[minor(v)] = true
	}

	return strings.Join(slices.Sorted(maps.Keys(set)), ",")
}

// CheckApply checks that a fresh plan may apply a saved one (design §7.13):
// the same tree, region, versions (major.minor), changes and flags, and a
// plan not older than maxAge. The differences come back wrapped in ErrBlocked
// as a stale plan.
func CheckApply(saved, fresh *SavedPlan, maxAge time.Duration, now time.Time) error {
	var diffs []string

	if maxAge > 0 && now.Sub(saved.Created) > maxAge {
		diffs = append(diffs, fmt.Sprintf("the plan was made %s ago, more than --max-plan-age %s", now.Sub(saved.Created).Round(time.Minute), maxAge))
	}

	if saved.Tree != fresh.Tree || saved.Region != fresh.Region {
		diffs = append(diffs, fmt.Sprintf("the plan is of the workbook %s in %s, this run of %s in %s", saved.Tree, saved.Region, fresh.Tree, fresh.Region))
	}

	if minor(saved.Deployer) != minor(fresh.Deployer) {
		diffs = append(diffs, fmt.Sprintf("the plan was made by norca-deployer %s, this is %s", saved.Deployer, fresh.Deployer))
	}

	if len(saved.Norca) > 0 && len(fresh.Norca) > 0 && minors(saved.Norca) != minors(fresh.Norca) {
		diffs = append(diffs, fmt.Sprintf("the servers ran Norca %s, now %s", strings.Join(saved.Norca, ", "), strings.Join(fresh.Norca, ", ")))
	}

	// Wider flags would delete what nobody approved. Without a flag the run
	// would leave out an approved removal, and the changes do not show it.
	if made, given := saved.PruneFlags(), fresh.PruneFlags(); made != given {
		diffs = append(diffs, fmt.Sprintf("the plan was made with %s, this run with %s", made, given))
	}

	if saved.Full != fresh.Full {
		diffs = append(diffs, fmt.Sprintf("the plan was made %s, this run %s", withFull(saved.Full), withFull(fresh.Full)))
	}

	if saved.TreeHash != fresh.TreeHash {
		diffs = append(diffs, "the workbook changed since the plan")
	}

	diffs = append(diffs, stackDiffs(saved.Stacks, fresh.Stacks)...)

	if len(diffs) == 0 {
		return nil
	}

	return fmt.Errorf("%w: stale plan: %s", ErrBlocked, strings.Join(diffs, "; "))
}

// withFull says whether a plan was made with --full.
func withFull(full bool) string {
	if full {
		return "with --full"
	}

	return "without --full"
}

// stackDiffs are the differences of the plans of the stacks.
func stackDiffs(saved, fresh []SavedStack) []string {
	var diffs []string

	byName := map[string]SavedStack{}
	for _, s := range fresh {
		byName[s.Stack] = s
	}

	for _, s := range saved {
		f, ok := byName[s.Stack]
		if !ok {
			diffs = append(diffs, "the stack "+s.Stack+" is no longer planned")

			continue
		}

		delete(byName, s.Stack)
		diffs = append(diffs, StackDiff(s, f)...)
	}

	for _, name := range slices.Sorted(maps.Keys(byName)) {
		diffs = append(diffs, "the stack "+name+" was not in the plan")
	}

	return diffs
}

// StackDiff is what differs between two plans of one stack.
func StackDiff(saved, fresh SavedStack) []string {
	var diffs []string

	if saved.Digest != fresh.Digest {
		diffs = append(diffs, "the files or values of the stack "+saved.Stack+" changed")
	}

	// A plan that does no more than the saved one is the saved one, less
	// what an apply of it did already: an interrupted apply is finished
	// with the same plan. Each of its lines is one of the saved plan, or
	// a release or a secret the saved plan changed that is unchanged now.
	allowed := map[string]bool{}
	for _, line := range releaseLines(saved) {
		allowed[line] = true
	}

	for _, r := range saved.Releases {
		allowed[releaseLine(r, actionUnchanged)] = true
	}

	for _, sec := range saved.Secrets {
		allowed[fmt.Sprintf("secret %s %s", sec.Path, secretKeep)] = true
	}

	// A stack the saved plan did not send was approved as one that changes
	// nothing: a plan of it now (the check answered otherwise) may show
	// what it would keep.
	if saved.NotSent {
		for _, line := range keptLines(fresh) {
			allowed[line] = true
		}
	}

	for _, line := range releaseLines(fresh) {
		if !allowed[line] {
			diffs = append(diffs, fmt.Sprintf("stack %s: %s was not in the plan", saved.Stack, line))
		}
	}

	return diffs
}

// releaseLines are the planned changes of a stack, one line each, sorted.
func releaseLines(s SavedStack) []string {
	var lines []string

	for _, r := range s.Releases {
		rel := r.Release.Namespace + "/" + r.Release.Name
		lines = append(lines, releaseLine(r, r.Action))

		for _, c := range r.Changes {
			line := fmt.Sprintf("%s of %s %s in %s", c.Action, c.Kind, c.Name, rel)
			if len(c.Diff) > 0 {
				line += " [" + strings.Join(c.Diff, "; ") + "]"
			}

			if c.Purge != "" {
				line += " with its secrets (" + c.Purge + ")"
			}

			lines = append(lines, line)
		}
	}

	for _, sec := range s.Secrets {
		lines = append(lines, fmt.Sprintf("secret %s %s", sec.Path, sec.Action))
	}

	for _, g := range s.Generate {
		lines = append(lines, "generated value "+g)
	}

	slices.Sort(lines)

	return lines
}

// keptLines are the lines of a plan of a stack that change nothing: its
// releases unchanged or disabled, and the secrets it keeps.
func keptLines(s SavedStack) []string {
	var lines []string

	for _, r := range s.Releases {
		if r.Action == actionUnchanged || r.Action == actionDisabled {
			lines = append(lines, releaseLine(r, r.Action))
		}
	}

	for _, sec := range s.Secrets {
		if sec.Action == secretKeep {
			lines = append(lines, fmt.Sprintf("secret %s %s", sec.Path, secretKeep))
		}
	}

	return lines
}

// releaseLine is the line of the release of r with the action.
func releaseLine(r SavedRelease, action string) string {
	module := r.Module.Name
	if r.Module.Version != "" {
		module += " " + r.Module.Version
	}

	return fmt.Sprintf("release %s/%s %s (module %s)", r.Release.Namespace, r.Release.Name, action, module)
}

// ErrStale is a stack whose plan at apply time is not the approved one.
var ErrStale = errors.New("stale plan")
