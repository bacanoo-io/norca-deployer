// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"bytes"
	"errors"
	"fmt"
	"io"
)

// MaxAnswer is the limit for a run that only reads: such a run can be the one of a daemon,
// and reads many nodes at the same time, so a node must not fill the memory. The largest
// honest answers are far below it. A page of 1000 clients with seven drivers each has 9 MiB,
// and the nftables table of a node among 10000 clients has 2 MiB.
const MaxAnswer = 64 << 20

// ErrTooLarge is the answer of a node that has more bytes than the limit of its
// connection. Nothing of it is kept.
var ErrTooLarge = errors.New("the answer is too large")

func tooLarge(limit int64) error {
	size := fmt.Sprintf("%d bytes", limit)
	if limit%(1<<20) == 0 {
		size = fmt.Sprintf("%d MiB", limit>>20)
	}
	return fmt.Errorf("%w (more than %s)", ErrTooLarge, size)
}

// answer keeps an output of a command. With a limit above 0 it calls full, once, at the
// first byte that is too much, and keeps nothing from then on.
type answer struct {
	buf   bytes.Buffer
	limit int64
	full  func()
	over  bool
}

func (a *answer) Write(p []byte) (int, error) {
	if a.over {
		return 0, ErrTooLarge
	}
	if a.limit > 0 && int64(a.buf.Len()+len(p)) > a.limit {
		a.over, a.buf = true, bytes.Buffer{}
		a.full()
		return 0, ErrTooLarge
	}
	return a.buf.Write(p)
}

// readAnswer reads a file of a node with a limit, 0 for none.
func readAnswer(r io.Reader, limit int64) ([]byte, error) {
	if limit == 0 {
		return io.ReadAll(r)
	}
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err == nil && int64(len(data)) > limit {
		return nil, tooLarge(limit)
	}
	return data, err
}
