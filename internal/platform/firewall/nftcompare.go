// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package firewall

import (
	"cmp"
	"fmt"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
)

// nftLoaded says whether the loaded table is the one of a ruleset. A node lists
// a table in its own words (the priority as a number, an address without /32),
// which differ between versions of nft. So the two are compared by the values
// that nftRules reads from them. unread is a line that it could not read: then
// nobody knows whether the two are the same.
func nftLoaded(conn connector.Connector, ruleset string, known *NFTLines) (same bool, unread string, err error) {
	const none = "norca none"
	cmd := "nft list table " + NFTTable
	out, err := connector.Query(conn, cmd+" 2>/dev/null || echo '"+none+"'")
	if err != nil {
		return false, "", fmt.Errorf("%s: %w (output: %s)", cmd, err, strings.TrimSpace(out))
	}
	if strings.Contains(out, none) {
		return false, "", nil
	}
	want, unread := nftRules(ruleset, known)
	if unread != "" {
		return false, unread, nil
	}
	loaded, unread := nftRules(out, known)
	return unread == "" && slices.Equal(loaded, want), unread, nil
}

var (
	nftChainRe = regexp.MustCompile(`^chain (\w+) \{$`)
	nftHookRe  = regexp.MustCompile(`^type (\w+) hook (\w+) priority (\w+);(?: policy (\w+);)?$`)
	// nftWordRe splits a rule: a quoted text, a sign of a set, or a word.
	nftWordRe = regexp.MustCompile(`"[^"]*"|[{},]|[^\s{},"]+`)
)

// NFTLines keeps what the rules of the tables say. Each client has a rule for each other
// one, so the nodes of a cluster have nearly the same lines, and each is read once. nil
// keeps nothing.
type NFTLines struct {
	rules sync.Map // from the line to the text of nftRule
}

// read is nftRule.
func (l *NFTLines) read(line string) (string, bool) {
	if l == nil {
		return nftRule(line)
	}
	if v, there := l.rules.Load(line); there {
		if text, ok := v.(string); ok {
			return text, true
		}
	}
	text, ok := nftRule(line)
	if ok {
		// Without the clone each line holds the whole table of its node.
		l.rules.Store(strings.Clone(line), text)
	}
	return text, ok
}

// nftRules reads the table of the deployer from its file or from the list of a
// node: one text for each chain, hook and rule, in their order. Only the forms
// that renderNFTables writes, and what nft makes of them, are known. unread is
// the first line with another form.
func nftRules(table string, known *NFTLines) (rules []string, unread string) {
	const outside, inTable, inChain = 0, 1, 2
	level := outside
	for line := range strings.SplitSeq(table, "\n") {
		line = strings.TrimSpace(line)
		var text string
		var ok bool
		switch {
		case line == "" || strings.HasPrefix(line, "#"):
			continue
		case line == "}" && level > outside:
			level--
			continue
		case level == outside:
			if line == "table "+NFTTable+" {" {
				level = inTable
			} else if line != "table "+NFTTable && line != "delete table "+NFTTable {
				return nil, line
			}
			continue
		case level == inTable:
			m := nftChainRe.FindStringSubmatch(line)
			if ok = m != nil; ok {
				level, text = inChain, "chain "+m[1]
			}
		case strings.HasPrefix(line, "type "):
			m := nftHookRe.FindStringSubmatch(line)
			if ok = m != nil; ok {
				priority := m[3]
				if priority == "filter" {
					priority = "0"
				}
				text = "hook " + m[1] + " " + m[2] + " " + priority + " " + cmp.Or(m[4], "accept")
			}
		default:
			text, ok = known.read(line)
		}
		if !ok {
			return nil, line
		}
		rules = append(rules, text)
	}
	return rules, ""
}

// nftMatches are the matches of the rules that the deployer writes, each with
// what reads one of its values. A packet must fit all matches of a rule, so
// their order does not count.
var nftMatches = map[string]func(string) (string, bool){
	"iifname":               nftInterface,
	"oifname":               nftInterface,
	"ct state":              nftWordOf("new", "established", "related", "invalid", "untracked"),
	"ct original proto-dst": nftPorts,
	"meta l4proto":          nftProtocol,
	"ip saddr":              nftAddress,
	"ip6 saddr":             nftAddress,
	"tcp dport":             nftPorts,
	"tcp sport":             nftPorts,
	"udp dport":             nftPorts,
	"udp sport":             nftPorts,
}

// nftRule reads a rule: its matches, then the verdict and the comment.
func nftRule(line string) (string, bool) {
	words := nftWordRe.FindAllString(line, -1)
	squeeze := func(s string) string { return strings.Join(strings.Fields(s), "") }
	if squeeze(strings.Join(words, "")) != squeeze(line) {
		return "", false // a quote without its end
	}
	comment := ""
	if n := len(words); n > 2 && words[n-2] == "comment" {
		words, comment = words[:n-2], words[n-1]
	}
	n := len(words)
	if n == 0 {
		return "", false
	}
	verdict, ok := nftWordOf("accept", "drop")(words[n-1])
	if !ok {
		return "", false
	}
	words = words[:n-1]
	var matches []string
	for len(words) > 0 {
		var value string
		if value, words, ok = nftMatch(words); !ok {
			return "", false
		}
		matches = append(matches, value)
	}
	slices.Sort(matches)
	return strings.Join(append(matches, verdict, comment), " "), true
}

// nftMatch reads the first match of a rule and returns the words after it. More
// values than one are a set in { }, or for states a list; any of them fits.
func nftMatch(words []string) (match string, rest []string, ok bool) {
	var read func(string) (string, bool)
	name := ""
	for n := min(3, len(words)); n > 0 && read == nil; n-- {
		name = strings.Join(words[:n], " ")
		if read = nftMatches[name]; read != nil {
			words = words[n:]
		}
	}
	if read == nil {
		return "", nil, false
	}
	set := len(words) > 0 && words[0] == "{"
	if set {
		words = words[1:]
	}
	var values []string
	for {
		if len(words) == 0 {
			return "", nil, false
		}
		value, ok := read(words[0])
		if !ok {
			return "", nil, false
		}
		values, words = append(values, value), words[1:]
		if len(words) == 0 || words[0] != "," {
			break
		}
		words = words[1:]
	}
	if set {
		if len(words) == 0 || words[0] != "}" {
			return "", nil, false
		}
		words = words[1:]
	}
	slices.Sort(values)
	return name + " " + strings.Join(slices.Compact(values), ","), words, true
}

func nftWordOf(known ...string) func(string) (string, bool) {
	return func(w string) (string, bool) { return w, slices.Contains(known, w) }
}

// nftInterface reads the name of an interface, with or without quotes.
func nftInterface(w string) (string, bool) {
	if unquoted, err := strconv.Unquote(w); err == nil {
		w = unquoted
	}
	return w, nftIfaceRe.MatchString(w)
}

// nftProtocol reads a protocol by its number or by a name of the rules.
func nftProtocol(w string) (string, bool) {
	if number, ok := map[string]string{"icmp": "1", "tcp": "6", "udp": "17", "ipv6-icmp": "58", "icmpv6": "58"}[w]; ok {
		return number, true
	}
	n, err := strconv.ParseUint(w, 10, 8)
	return strconv.FormatUint(n, 10), err == nil
}

// nftPorts reads a port or a range of ports. A name of a service is not read, as
// its port is in a file of the node.
func nftPorts(w string) (string, bool) {
	first, last, isRange := strings.Cut(w, "-")
	if !isRange {
		last = first
	}
	low, err1 := strconv.ParseUint(first, 10, 16)
	high, err2 := strconv.ParseUint(last, 10, 16)
	return fmt.Sprintf("%d-%d", low, high), err1 == nil && err2 == nil
}

// nftAddress reads an address or a network, without the bits of the host.
func nftAddress(w string) (string, bool) {
	if a, err := netip.ParseAddr(w); err == nil {
		return netip.PrefixFrom(a, a.BitLen()).String(), true
	}
	p, err := netip.ParsePrefix(w)
	return p.Masked().String(), err == nil
}
