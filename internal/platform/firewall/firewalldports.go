// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package firewall

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
)

// firewalld keeps the ports that are open for any source as ranges. A range
// inside an open one is not added, ranges with a port in common become one, and
// a removal cuts a part out of the open range (measured with 1.3.4 and 2.2.3).
// So its list does not say who opened what, and the deployer decides by the
// single ports: those of its record are its own, all others are not.

// portSet are ports by protocol: ranges in their order, with a gap between them.
type portSet map[string][][2]int

// newPortSet reads ports and ranges ("4646/tcp", "4646-4648/tcp"); what is none
// is left out.
func newPortSet(ports ...string) portSet {
	s := portSet{}
	for _, p := range ports {
		if proto, rng, ok := portRange(p); ok {
			s[proto] = append(s[proto], rng)
		}
	}
	for proto, list := range s {
		slices.SortFunc(list, func(a, b [2]int) int { return cmp.Compare(a[0], b[0]) })
		joined := list[:1]
		for _, rng := range list[1:] {
			if last := &joined[len(joined)-1]; rng[0] <= last[1]+1 {
				last[1] = max(last[1], rng[1])
			} else {
				joined = append(joined, rng)
			}
		}
		s[proto] = joined
	}
	return s
}

// portRange reads "4646/tcp" or "4646-4648/tcp".
func portRange(p string) (proto string, rng [2]int, ok bool) {
	ports, proto, _ := strings.Cut(p, "/")
	first, last, isRange := strings.Cut(ports, "-")
	if !isRange {
		last = first
	}
	var err1, err2 error
	rng[0], err1 = strconv.Atoi(first)
	rng[1], err2 = strconv.Atoi(last)
	return proto, rng, err1 == nil && err2 == nil
}

// list writes the ports as firewalld does.
func (s portSet) list() []string {
	var ports []string
	for _, proto := range slices.Sorted(maps.Keys(s)) {
		for _, rng := range s[proto] {
			if rng[0] == rng[1] {
				ports = append(ports, fmt.Sprintf("%d/%s", rng[0], proto))
			} else {
				ports = append(ports, fmt.Sprintf("%d-%d/%s", rng[0], rng[1], proto))
			}
		}
	}
	return ports
}

// without returns the ports of s that o does not have.
func (s portSet) without(o portSet) portSet {
	left := portSet{}
	for proto, list := range s {
		for _, rng := range list {
			for _, cut := range o[proto] {
				if cut[1] < rng[0] || rng[1] < cut[0] {
					continue
				}
				if rng[0] < cut[0] {
					left[proto] = append(left[proto], [2]int{rng[0], cut[0] - 1})
				}
				rng[0] = cut[1] + 1
			}
			if rng[0] <= rng[1] {
				left[proto] = append(left[proto], rng)
			}
		}
	}
	return left
}

// both returns the ports that s and o have.
func (s portSet) both(o portSet) portSet { return s.without(s.without(o)) }

// has says whether a port or all ports of a range are in s.
func (s portSet) has(p string) bool {
	want := newPortSet(p)
	return len(want) > 0 && len(want.without(s)) == 0
}

func (s portSet) equal(o portSet) bool { return maps.EqualFunc(s, o, slices.Equal[[][2]int]) }

// portChange is what happens to the ports that firewalld has open for any
// source, before those of the plan are added.
type portChange struct {
	remove []string // in the words for --remove-port
	left   portSet  // open after it
	others portSet  // open, and not opened by the deployer
}

// changePorts finds the open ports that the plan no longer asks for. open is the
// list of firewalld, recorded are the ports of the record of the deployer.
// managed says of an entry of the list that it is by its name one of the
// deployer, as the record can be missing. Never removed are the ports of ssh and
// those that the deployer did not open.
func changePorts(open []string, want, ssh, recorded portSet, managed func(entry string) bool) portChange {
	c := portChange{}
	var left, others []string
	for _, e := range open {
		entry := newPortSet(e)
		own := entry.both(recorded)
		if len(own) == 0 && managed(e) && !want.has(e) {
			own = entry
		}
		others = append(others, entry.without(own).list()...)

		stale := own.without(want).without(ssh)
		if len(stale) > 0 && own.equal(entry) && len(entry.both(ssh)) == 0 {
			// It is all the deployer's, so it goes as a whole, and what the plan
			// still wants of it is added again. That works also with a firewalld
			// that cannot cut a range.
			stale = entry
		}
		c.remove = append(c.remove, stale.list()...)
		left = append(left, entry.without(stale).list()...)
	}
	c.left, c.others = newPortSet(left...), newPortSet(others...)
	return c
}
