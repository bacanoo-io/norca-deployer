// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/bacanoo-io/norca/rigger/fetch"
	"github.com/bacanoo-io/norca/rigger/source"
)

// guardedFetcher is the fetcher of a pack: it refuses a source on the file
// system of the machine that packs unless the sources allow it, and lets
// one fetch at a time of the process read or write a repository's copy in
// a shared cache.
type guardedFetcher struct {
	inner      source.Fetcher
	allowLocal bool
	// localFlag is the flag that allows local sources (Sources.LocalFlag).
	localFlag string
	// cache is the directory of the shared cache, "" for a temporary one,
	// which no other pack uses.
	cache string
	// route is that of the binding's git host; nil for none.
	route *sourceRoute
	// asked: a source was asked, so what follows can come from its answer.
	asked atomic.Bool
}

func (g *guardedFetcher) Versions(ctx context.Context, req source.Request) ([]source.Available, error) {
	if err := g.check(req); err != nil {
		return nil, err
	}

	unlock, err := g.lock(ctx, req, false)
	if err != nil {
		return nil, err
	}
	defer unlock()

	g.asked.Store(true)
	return g.inner.Versions(ctx, req)
}

func (g *guardedFetcher) Fetch(ctx context.Context, req source.Request) (source.Fetched, error) {
	if err := g.check(req); err != nil {
		return source.Fetched{}, err
	}

	unlock, err := g.lock(ctx, req, true)
	if err != nil {
		return source.Fetched{}, err
	}
	defer unlock()

	g.asked.Store(true)
	return g.inner.Fetch(ctx, req)
}

// check refuses a source over ssh on the binding's git host when its git
// path has a hop (sourceRoute.refuseSSH): fetched directly, or from what
// the cache kept of it, it would leave the hop. It refuses a source the
// packing machine reads in place (a file:// URL, a path, a directory)
// unless the sources allow it: the operator and the daemons pack for
// whoever can push, and the repositories of their host (another binding's
// copy in the cache among them) are not theirs to read.
func (g *guardedFetcher) check(req source.Request) error {
	if err := g.route.refuseSSH(req.Repository); err != nil {
		return fmt.Errorf("%s: %w", source.Redact(req.Source), err)
	}

	if g.allowLocal || (req.Kind != source.KindDirectory && !fetch.LocalRepository(req.Repository)) {
		return nil
	}

	if g.localFlag != "" {
		return fmt.Errorf("%s: a local repository is not allowed here; it is read only with %s", source.Redact(req.Source), g.localFlag)
	}

	return fmt.Errorf("%s: a local repository is not allowed here; the operator reads local repositories only with -allow-file-urls",
		source.Redact(req.Source))
}

// lock takes the locks of the copies in the cache that a request reads or
// writes, waiting no longer than ctx: the copy of its repository, keyed by
// the repository alone (fetch.CanonicalRepository), so that a module of
// the global registry and a git source of the same repository take the
// same lock; for the global registry, the copy of its index too. A fetch
// of the global registry takes the whole cache: it writes the copy of the
// repository the index names, which the request (from a lock file that
// whoever pushes writes) may name otherwise, or not at all.
func (g *guardedFetcher) lock(ctx context.Context, req source.Request, fetching bool) (unlock func(), err error) {
	if g.cache == "" || req.Kind == source.KindDirectory {
		return func() {}, nil
	}

	var keys []string

	whole := false

	if req.Kind == source.KindGlobal {
		keys = append(keys, fetch.CanonicalRepository(g.globalRegistry()))
		// globalFetch fetches v.Repository of the index, not
		// req.Repository: a lock of the latter could leave the copy it
		// writes unlocked.
		whole = fetching
	}

	if req.Repository != "" {
		keys = append(keys, fetch.CanonicalRepository(req.Repository))
	}

	unlock, err = mirrorLocks.lock(ctx, g.cache, keys, whole)
	if err != nil {
		return nil, fmt.Errorf("%s: waiting for another fetch of the same repository: %w", source.Redact(req.Source), err)
	}

	return unlock, nil
}

// globalRegistry is the address of the global registry the fetcher reads.
func (g *guardedFetcher) globalRegistry() string {
	if r, ok := g.inner.(interface{ GlobalRegistry() string }); ok {
		return r.GlobalRegistry()
	}

	return fetch.DefaultGlobalRegistry
}

// mirrorLocks are the locks of the copies of the sources in the caches of
// the process: the packers of two bindings that run at once share the
// cache, and one fetch of a repository must not write its copy while
// another reads or writes it.
var mirrorLocks = &cacheLocks{caches: map[string]*cacheLock{}}

// cacheLocks are the locks of the caches of the process, by directory.
type cacheLocks struct {
	mu     sync.Mutex
	caches map[string]*cacheLock
}

// cacheLock is the lock of one cache while someone holds a part of it or
// waits for one: a lock per key, or the whole cache.
type cacheLock struct {
	held  map[string]bool
	whole bool
	// users hold a lock of the cache or wait for one.
	users int
	// changed is closed, and replaced, when a lock is given back.
	changed chan struct{}
}

// free reports whether the keys, or the whole cache, can be taken.
func (c *cacheLock) free(keys []string, whole bool) bool {
	if c.whole {
		return false
	}

	if whole {
		return len(c.held) == 0
	}

	return !slices.ContainsFunc(keys, func(k string) bool { return c.held[k] })
}

// lock takes the keys of the cache dir, or the whole cache, and returns
// what gives them back. A waiter gives up when its ctx ends.
func (l *cacheLocks) lock(ctx context.Context, dir string, keys []string, whole bool) (unlock func(), err error) {
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}

	dir = filepath.Clean(dir)
	keys = slices.Compact(slices.Sorted(slices.Values(keys)))

	l.mu.Lock()

	c := l.caches[dir]
	if c == nil {
		c = &cacheLock{held: map[string]bool{}, changed: make(chan struct{})}
		l.caches[dir] = c
	}

	c.users++

	for !c.free(keys, whole) {
		changed := c.changed
		l.mu.Unlock()

		select {
		case <-changed:
		case <-ctx.Done():
			l.mu.Lock()
			l.leave(dir, c)
			l.mu.Unlock()

			return nil, ctx.Err()
		}

		l.mu.Lock()
	}

	c.whole = whole
	for _, k := range keys {
		c.held[k] = true
	}

	l.mu.Unlock()

	return func() {
		l.mu.Lock()
		defer l.mu.Unlock()

		if whole {
			c.whole = false
		}

		for _, k := range keys {
			delete(c.held, k)
		}

		close(c.changed)
		c.changed = make(chan struct{})

		l.leave(dir, c)
	}, nil
}

// leave drops a user of the cache c of dir, and c when it has none; l.mu
// is held.
func (l *cacheLocks) leave(dir string, c *cacheLock) {
	if c.users--; c.users == 0 {
		delete(l.caches, dir)
	}
}
