// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"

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
	// cache is the directory of the shared cache, "" for a temporary one,
	// which no other pack uses.
	cache string
}

func (g *guardedFetcher) Versions(ctx context.Context, req source.Request) ([]source.Available, error) {
	if err := g.check(req); err != nil {
		return nil, err
	}

	defer mirrorLocks.lock(g.cache, mirrorKey(req))()

	return g.inner.Versions(ctx, req)
}

func (g *guardedFetcher) Fetch(ctx context.Context, req source.Request) (source.Fetched, error) {
	if err := g.check(req); err != nil {
		return source.Fetched{}, err
	}

	defer mirrorLocks.lock(g.cache, mirrorKey(req))()

	return g.inner.Fetch(ctx, req)
}

// check refuses a source the packing machine reads in place (a file://
// URL, a path, a directory) unless the sources allow it: the operator packs
// for every Binding author, and the repositories of its host (another
// binding's copy in the cache among them) are not theirs to read.
func (g *guardedFetcher) check(req source.Request) error {
	if g.allowLocal || (req.Kind != source.KindDirectory && !fetch.LocalRepository(req.Repository)) {
		return nil
	}

	return fmt.Errorf("%s: a local repository is not allowed here; the operator reads local repositories only with -allow-file-urls",
		source.Redact(req.Source))
}

// mirrorKey names the copy of a source in a cache: its kind and its
// repository as the fetcher of the cache names it.
func mirrorKey(req source.Request) string {
	if req.Repository == "" {
		return string(req.Kind)
	}

	return string(req.Kind) + " " + fetch.CanonicalRepository(req.Repository)
}

// mirrorLocks are the locks of the copies of the sources in the caches of
// the process: the packers of two bindings that run at once share the
// cache, and one fetch of a repository must not write its copy while
// another reads or writes it.
var mirrorLocks = &keyedLocks{held: map[string]*keyedLock{}}

// keyedLocks are mutexes by a key, made when one is first asked and dropped
// when no one holds or waits for it.
type keyedLocks struct {
	mu   sync.Mutex
	held map[string]*keyedLock
}

type keyedLock struct {
	mu sync.Mutex
	// users hold the lock or wait for it.
	users int
}

// lock locks the copy key of the cache dir and returns its unlock; a
// temporary cache ("") is one pack's own and needs no lock.
func (l *keyedLocks) lock(dir, key string) (unlock func()) {
	if dir == "" {
		return func() {}
	}

	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}

	k := filepath.Clean(dir) + "\x00" + key

	l.mu.Lock()

	e := l.held[k]
	if e == nil {
		e = &keyedLock{}
		l.held[k] = e
	}

	e.users++
	l.mu.Unlock()

	e.mu.Lock()

	return func() {
		e.mu.Unlock()

		l.mu.Lock()
		defer l.mu.Unlock()

		if e.users--; e.users == 0 {
			delete(l.held, k)
		}
	}
}
