// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

// Command notices writes THIRD_PARTY_NOTICES.md: the Go modules linked into
// norca-deployer on every release platform, the license each is under, and
// the full text of their license and NOTICE files, read from the module
// cache. With -check it compares the generated file with the one given and
// fails when they differ.
//
//	go run ./tools/notices > THIRD_PARTY_NOTICES.md
//	go run ./tools/notices -check THIRD_PARTY_NOTICES.md
//
// With -pkg the notices cover another program, with -platforms (a comma
// separated list of goos/goarch) other release platforms:
//
//	go run ./tools/notices -pkg ./cmd/norca-gitops -platforms linux/amd64,linux/arm64 > THIRD_PARTY_NOTICES-norca-gitops.md
//
// A module replaced by a directory (the Norca API and controller modules, next
// to this repository) has no license file of its own: its license and NOTICE
// are those of the root of the repository that holds the directory, and its
// version is left out, because it is that of the checkout.
package main

import (
	"bufio"
	"bytes"
	"context"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// allPlatforms are the release platforms of norca-deployer
// (.github/workflows/release.yml).
const allPlatforms = "linux/amd64,linux/arm64,darwin/amd64,darwin/arm64,windows/amd64,windows/arm64"

// parsePlatforms splits a list of goos/goarch.
func parsePlatforms(list string) ([][2]string, error) {
	var out [][2]string
	for item := range strings.SplitSeq(list, ",") {
		goos, goarch, ok := strings.Cut(strings.TrimSpace(item), "/")
		if !ok || goos == "" || goarch == "" {
			return nil, fmt.Errorf("platform %q is no goos/goarch", item)
		}
		out = append(out, [2]string{goos, goarch})
	}
	return out, nil
}

// mainModule is the module of this repository: not a third party.
const mainModule = "github.com/bacanoo-io/norca-deployer"

var (
	licenseFileRe = regexp.MustCompile(`(?i)^(un)?(licen[cs]e|copying)([._-].*)?$`)
	noticeFileRe  = regexp.MustCompile(`(?i)^notice([._-].*)?$`)
)

type module struct {
	Path, Version, Dir string
	// Replaced is set for a module replaced by a local directory.
	Replaced          bool
	Licenses, Notices []textFile
}

type textFile struct {
	Name, Text string
}

func main() {
	check := flag.String("check", "", "compare with this file instead of writing to stdout")
	pkg := flag.String("pkg", "./cmd/norca-deployer", "the main package whose dependencies are listed")
	platformList := flag.String("platforms", allPlatforms, "the release platforms, comma separated goos/goarch")
	flag.Parse()

	platforms, err := parsePlatforms(*platformList)
	if err != nil {
		fmt.Fprintln(os.Stderr, "notices:", err)
		os.Exit(1)
	}
	mods, err := modules(*pkg, platforms)
	if err != nil {
		fmt.Fprintln(os.Stderr, "notices:", err)
		os.Exit(1)
	}

	var out bytes.Buffer
	render(&out, mods, filepath.Base(*pkg), *platformList)

	if *check == "" {
		_, _ = os.Stdout.Write(out.Bytes())
		return
	}

	have, err := os.ReadFile(*check)
	if err != nil {
		fmt.Fprintln(os.Stderr, "notices:", err)
		os.Exit(1)
	}
	if !bytes.Equal(bytes.ReplaceAll(have, []byte("\r\n"), []byte("\n")), out.Bytes()) {
		fmt.Fprintf(os.Stderr, "notices: %s is not current: regenerate it with go run ./tools/notices (same -pkg and -platforms, without -check) > %s\n", *check, *check)
		os.Exit(1)
	}
}

// modules lists the third-party modules of the binary on every release
// platform, with their license and NOTICE files.
func modules(pkg string, platforms [][2]string) ([]*module, error) {
	byPath := map[string]*module{}
	for _, p := range platforms {
		cmd := exec.CommandContext(context.Background(), "go", "list", "-deps", "-f", "{{if not .Standard}}{{with .Module}}{{.Path}}\t{{.Version}}\t{{.Dir}}\t{{with .Replace}}{{.Path}}{{end}}{{end}}{{end}}", pkg)
		cmd.Env = append(os.Environ(), "GOOS="+p[0], "GOARCH="+p[1], "CGO_ENABLED=0")
		cmd.Stderr = os.Stderr
		data, err := cmd.Output()
		if err != nil {
			return nil, fmt.Errorf("go list for %s/%s: %w", p[0], p[1], err)
		}
		sc := bufio.NewScanner(bytes.NewReader(data))
		for sc.Scan() {
			parts := strings.Split(sc.Text(), "\t")
			if len(parts) != 4 || parts[0] == mainModule {
				continue
			}
			if _, ok := byPath[parts[0]]; !ok {
				m := &module{Path: parts[0], Version: parts[1], Dir: parts[2]}
				if isLocalPath(parts[3]) {
					m.Version = ""
					m.Replaced = true
				}
				byPath[parts[0]] = m
			}
		}
	}

	mods := make([]*module, 0, len(byPath))
	for _, m := range byPath {
		dir := m.Dir
		if m.Replaced {
			root, err := repoRoot(m.Dir)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", m.Path, err)
			}
			dir = root
		}
		m.Licenses = readFiles(dir, licenseFileRe)
		m.Notices = readFiles(dir, noticeFileRe)
		if len(m.Licenses) == 0 {
			return nil, fmt.Errorf("%s %s has no license file in %s", m.Path, m.Version, m.Dir)
		}
		mods = append(mods, m)
	}
	slices.SortFunc(mods, func(a, b *module) int { return strings.Compare(a.Path, b.Path) })

	return mods, nil
}

// isLocalPath reports whether the target of a replace directive is a
// directory (./x, ../x or absolute) and not a module path.
func isLocalPath(p string) bool {
	return p != "" && (strings.HasPrefix(p, ".") || filepath.IsAbs(p) || strings.HasPrefix(p, "/"))
}

// repoRoot returns the root of the git repository that holds dir: the
// nearest parent with a .git entry.
func repoRoot(dir string) (string, error) {
	for d := dir; ; {
		if _, err := os.Stat(filepath.Join(d, ".git")); err == nil {
			return d, nil
		}
		parent := filepath.Dir(d)
		if parent == d {
			return "", fmt.Errorf("no repository root above %s", dir)
		}
		d = parent
	}
}

// readFiles reads the files at the top of dir whose names match re.
func readFiles(dir string, re *regexp.Regexp) []textFile {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []textFile
	for _, e := range entries {
		if e.IsDir() || !re.MatchString(e.Name()) {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			continue
		}
		text := strings.TrimSpace(strings.ReplaceAll(string(data), "\r\n", "\n"))
		out = append(out, textFile{Name: e.Name(), Text: text})
	}
	return out
}

// spdx recognizes the license of a text by phrases every copy of it has.
func spdx(text string) string {
	t := strings.Join(strings.Fields(strings.ToLower(text)), " ")
	switch {
	case strings.Contains(t, "apache license") && strings.Contains(t, "version 2.0"):
		return "Apache-2.0"
	case strings.Contains(t, "mozilla public license") && strings.Contains(t, "2.0"):
		return "MPL-2.0"
	case strings.Contains(t, "permission is hereby granted, free of charge"):
		return "MIT"
	case strings.Contains(t, "permission to use, copy, modify, and/or distribute this software for any purpose"):
		return "ISC"
	case strings.Contains(t, "redistribution and use in source and binary forms") && strings.Contains(t, "neither the name"):
		return "BSD-3-Clause"
	case strings.Contains(t, "redistribution and use in source and binary forms"):
		return "BSD-2-Clause"
	}
	return "see the text"
}

func licenseOf(m *module) string {
	var ids []string
	for _, l := range m.Licenses {
		if id := spdx(l.Text); !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	return strings.Join(ids, " AND ")
}

func anchor(path, version string) string {
	return "go-" + strings.Trim(regexp.MustCompile(`[^a-z0-9]+`).ReplaceAllString(strings.ToLower(path+"-"+version), "-"), "-")
}

// render writes the notices of the program name, built for the platforms
// (the -platforms list). The default program and platforms keep the original
// texts.
func render(w *bytes.Buffer, mods []*module, name, platforms string) {
	command := "go run ./tools/notices > THIRD_PARTY_NOTICES.md"
	if name != "norca-deployer" || platforms != allPlatforms {
		command = fmt.Sprintf("go run ./tools/notices -pkg ./cmd/%s -platforms %s > THIRD_PARTY_NOTICES-%s.md", name, platforms, name)
	}
	fmt.Fprintf(w, "<!-- Generated by tools/notices (%s). Do not edit. -->\n", command)
	fmt.Fprintln(w)
	fmt.Fprintln(w, "# Third-party notices")
	fmt.Fprintln(w)
	fmt.Fprintf(w, "%s is licensed under the Apache License 2.0; see `LICENSE` and `NOTICE`. Its binaries also contain the\n", name)
	fmt.Fprintln(w, "third-party Go modules listed below, each under its own license, and the Go standard library. The license")
	fmt.Fprintln(w, "files of each component are reproduced in full under \"License texts\"; where a component ships NOTICE files,")
	fmt.Fprintln(w, "their contents are reproduced with it, as section 4(d) of the Apache License 2.0 requires.")
	fmt.Fprintln(w)
	if platforms == allPlatforms {
		fmt.Fprintln(w, "The list covers the modules linked into the binaries on every release platform (linux, darwin and windows;")
		fmt.Fprintln(w, "amd64 and arm64).")
	} else {
		fmt.Fprintf(w, "The list covers the modules linked into the binaries on every release platform (%s).\n", strings.ReplaceAll(platforms, ",", ", "))
	}
	fmt.Fprintln(w)
	fmt.Fprintln(w, "## Summary")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "| Component | Version | License |")
	fmt.Fprintln(w, "| --- | --- | --- |")
	fmt.Fprintln(w, "| [Go standard library](#go-stdlib) |  | BSD-3-Clause |")
	for _, m := range mods {
		fmt.Fprintf(w, "| [%s](#%s) | %s | %s |\n", m.Path, anchor(m.Path, m.Version), m.Version, licenseOf(m))
	}
	fmt.Fprintln(w)
	fmt.Fprintln(w, "## License texts")
	fmt.Fprintln(w)
	fmt.Fprintln(w, `<a id="go-stdlib"></a>`)
	fmt.Fprintln(w)
	fmt.Fprintln(w, "### Go standard library")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "The Go standard library, linked into every Go binary, is under the BSD-3-Clause license of the Go")
	fmt.Fprintln(w, "project: https://go.dev/LICENSE.")
	fmt.Fprintln(w)
	for _, m := range mods {
		fmt.Fprintf(w, "<a id=%q></a>\n\n### %s\n\n", anchor(m.Path, m.Version), strings.TrimSpace(m.Path+" "+m.Version))
		for _, f := range append(slices.Clone(m.Licenses), m.Notices...) {
			fmt.Fprintf(w, "#### %s\n\n```text\n%s\n```\n\n", f.Name, f.Text)
		}
	}
}
