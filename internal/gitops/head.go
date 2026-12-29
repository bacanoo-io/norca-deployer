// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/go-git/go-git/v6"
	gitconfig "github.com/go-git/go-git/v6/config"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/storage/memory"
)

// headTimeout bounds one look at the head of a repository.
const headTimeout = 30 * time.Second

// fullCommit is a whole commit ID.
var fullCommit = regexp.MustCompile(`^[0-9a-f]{40}$`)

// ErrNoHead is a branch, tag or revision the repository does not have.
var ErrNoHead = errors.New("not in the repository")

// HeadCommit returns the commit a run of the options would fetch, without
// fetching it: the commit they pin, else the tip of their tag or branch,
// else the tip of main (defaultBranch), as `git ls-remote`
// lists them (gitops-rigger-design.md 5.3, the poll). An annotated tag is
// peeled to its commit.
func HeadCommit(ctx context.Context, opts *FetchOptions) (string, error) {
	if c := wantedCommit(opts); c != "" {
		return c, nil
	}

	clientOpts, err := gitClientOptions(opts)
	if err != nil {
		return "", err
	}

	ctx, cancel := context.WithTimeout(ctx, headTimeout)
	defer cancel()

	remote := git.NewRemote(memory.NewStorage(), &gitconfig.RemoteConfig{Name: "origin", URLs: []string{opts.URL}})

	refs, err := remote.ListContext(ctx, &git.ListOptions{ClientOptions: clientOpts, PeelingOption: git.AppendPeeled})
	if err != nil {
		return "", fmt.Errorf("listing the references of %s: %w", SanitizeURL(opts.URL), err)
	}

	return pickHead(refs, opts)
}

// refNames are the reference names a ref of a binding may stand for on the
// remote, in the order they are tried: a full reference name, a branch, a
// tag. Only after them, and only when it is a whole one, is a ref a commit
// ID: git takes a bare name as an abbreviated hash first, so a tag such as
// "2024" or a branch such as "cafe" would fetch whatever commit starts so.
// The poll and the clone resolve a ref by this one rule.
func refNames(ref string) []string {
	return []string{"refs/" + strings.TrimPrefix(ref, "refs/"), "refs/heads/" + ref, "refs/tags/" + ref}
}

// pickHead finds the commit of the options in the references of a remote.
func pickHead(refs []*plumbing.Reference, opts *FetchOptions) (string, error) {
	byName := map[string]*plumbing.Reference{}
	for _, r := range refs {
		byName[r.Name().String()] = r
	}

	// resolve follows a symbolic reference (HEAD) to its target.
	resolve := func(name string) (string, bool) {
		for range 5 {
			r := byName[name]
			if r == nil {
				return "", false
			}

			if r.Type() == plumbing.HashReference {
				return r.Hash().String(), true
			}

			name = r.Target().String()
		}

		return "", false
	}

	// tag is the commit of a tag: the peeled entry of an annotated one.
	tag := func(name string) (string, bool) {
		if h, ok := resolve("refs/tags/" + name + "^{}"); ok {
			return h, true
		}

		return resolve("refs/tags/" + name)
	}

	// The order of namedRef, which the fetch takes: another one would look at a
	// commit that does not run.
	switch {
	case opts.Ref != "":
		for _, name := range refNames(opts.Ref) {
			// An annotated tag is peeled to its commit.
			if h, ok := resolve(name + "^{}"); ok {
				return h, nil
			}
			if h, ok := resolve(name); ok {
				return h, nil
			}
		}

		if fullCommit.MatchString(opts.Ref) {
			return opts.Ref, nil
		}

		return "", fmt.Errorf("revision %s: %w", opts.Ref, ErrNoHead)
	case opts.Tag != "":
		if h, ok := tag(opts.Tag); ok {
			return h, nil
		}

		return "", fmt.Errorf("tag %s: %w", opts.Tag, ErrNoHead)
	case opts.Branch != "":
		if h, ok := resolve("refs/heads/" + opts.Branch); ok {
			return h, nil
		}

		return "", noBranch(opts.Branch)
	}

	// Nothing named: main, never the remote's HEAD (as the clone).
	if h, ok := resolve("refs/heads/" + defaultBranch); ok {
		return h, nil
	}

	return "", noBranch("")
}
