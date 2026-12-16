// Command notices writes THIRD_PARTY_NOTICES: the license of every third-party
// Go module linked into the omega binary, with its full license text.
//
// Usage, from the repository root (after `go mod download`):
//
//	go run ./scripts/notices          rewrite THIRD_PARTY_NOTICES
//	go run ./scripts/notices --check  fail if THIRD_PARTY_NOTICES is out of date
//
// The output is deterministic (sorted, no date) so the check can run in CI.
// Test-only modules are not linked into the binary and are not listed.
package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

const output = "THIRD_PARTY_NOTICES"

// component is one third-party module and the license files found in it.
type component struct {
	path, version, license string
	texts                  []licenseText
}

type licenseText struct{ name, body string }

var licenseFile = regexp.MustCompile(`(?i)^(licen[cs]e|copying|notice|copyright)([.-].*)?$`)

func main() {
	check := flag.Bool("check", false, "fail if "+output+" is out of date instead of writing it")
	flag.Parse()
	if err := run(*check); err != nil {
		fmt.Fprintln(os.Stderr, "notices:", err)
		os.Exit(1)
	}
}

func run(check bool) error {
	components, err := goComponents()
	if err != nil {
		return err
	}
	rendered := render(components)
	if !check {
		return os.WriteFile(output, rendered, 0o600)
	}
	current, err := os.ReadFile(output)
	if err != nil {
		return err
	}
	if !bytes.Equal(current, rendered) {
		return errors.New(output + " is out of date: run `go run ./scripts/notices`")
	}
	return nil
}

// goComponents lists the modules compiled into ./cmd/omega, then the standard
// library, which is compiled into the binary too.
func goComponents() ([]component, error) {
	format := `{{with .Module}}{{if not .Main}}{{.Path}}	{{.Version}}	{{if .Replace}}{{.Replace.Dir}}{{else}}{{.Dir}}{{end}}{{end}}{{end}}`
	list := exec.Command("go", "list", "-mod=readonly", "-deps", "-f", format, "./cmd/omega")
	out, err := list.Output()
	if err != nil {
		return nil, fmt.Errorf("go list: %w", err)
	}

	seen := map[string]component{}
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Split(line, "\t")
		if len(fields) != 3 || fields[0] == "" {
			continue
		}
		if _, ok := seen[fields[0]]; ok {
			continue
		}
		texts := licenseTexts(fields[2])
		seen[fields[0]] = component{path: fields[0], version: fields[1], license: guessLicense(texts), texts: texts}
	}

	components := make([]component, 0, len(seen)+1)
	for _, c := range seen {
		components = append(components, c)
	}
	sort.Slice(components, func(i, j int) bool { return components[i].path < components[j].path })

	std, err := standardLibrary()
	if err != nil {
		return nil, err
	}
	return append(components, std), nil
}

// standardLibrary describes the Go distribution, at the version go.mod builds
// with (CI and the Dockerfile follow it), so the output does not depend on the
// toolchain of the machine that runs this.
func standardLibrary() (component, error) {
	goroot, err := exec.Command("go", "env", "GOROOT").Output()
	if err != nil {
		return component{}, fmt.Errorf("go env GOROOT: %w", err)
	}
	mod, err := os.ReadFile("go.mod")
	if err != nil {
		return component{}, err
	}
	version := ""
	if match := regexp.MustCompile(`(?m)^go (\S+)`).FindSubmatch(mod); match != nil {
		version = "go" + string(match[1])
	}
	var texts []licenseText
	for _, t := range licenseTexts(strings.TrimSpace(string(goroot))) {
		if strings.EqualFold(t.name, "LICENSE") {
			texts = append(texts, t)
		}
	}
	return component{path: "go (standard library)", version: version, license: guessLicense(texts), texts: texts}, nil
}

// licenseTexts reads the license-like files at the top of a module directory.
func licenseTexts(dir string) []licenseText {
	if dir == "" {
		return nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var texts []licenseText
	for _, entry := range entries {
		if entry.IsDir() || !licenseFile.MatchString(entry.Name()) {
			continue
		}
		body, err := os.ReadFile(filepath.Join(dir, entry.Name())) // #nosec G304 -- names listed from the module cache directory just read
		if err != nil {
			continue
		}
		text := strings.TrimSpace(strings.ReplaceAll(string(body), "\r\n", "\n"))
		texts = append(texts, licenseText{name: entry.Name(), body: text})
	}
	return texts
}

// licensePatterns maps license text markers to an SPDX id, checked in order.
// The id only keeps the summary readable: the full text is what counts.
var licensePatterns = []struct {
	pattern *regexp.Regexp
	id      string
}{
	{regexp.MustCompile(`(?i)Mozilla Public License,? (Version|v\.?) ?2\.0`), "MPL-2.0"},
	{regexp.MustCompile(`(?i)Apache License\s+Version 2\.0`), "Apache-2.0"},
	{regexp.MustCompile(`(?is)Redistribution and use in source and binary forms.*Neither the name`), "BSD-3-Clause"},
	{regexp.MustCompile(`(?i)Redistribution and use in source and binary forms`), "BSD-2-Clause"},
	{regexp.MustCompile(`(?i)Permission is hereby granted, free of charge`), "MIT"},
	{regexp.MustCompile(`(?i)Permission to use, copy, modify, and(/or)? distribute this software`), "ISC"},
	{regexp.MustCompile(`(?i)GNU LESSER GENERAL PUBLIC LICENSE`), "LGPL"},
	{regexp.MustCompile(`(?i)GNU GENERAL PUBLIC LICENSE`), "GPL"},
}

func guessLicense(texts []licenseText) string {
	var all strings.Builder
	for _, t := range texts {
		all.WriteString(t.body)
		all.WriteByte('\n')
	}
	for _, candidate := range licensePatterns {
		if candidate.pattern.MatchString(all.String()) {
			return candidate.id
		}
	}
	if len(texts) > 0 {
		return "see text"
	}
	return "UNKNOWN"
}

func render(components []component) []byte {
	var b bytes.Buffer
	b.WriteString("THIRD-PARTY SOFTWARE NOTICES — Omega\n\n")
	b.WriteString("Omega is distributed under the MIT License (see LICENSE). The omega binary\n")
	b.WriteString("includes the third-party components listed below, each under its own license,\n")
	b.WriteString("reproduced in full. Components under MPL-2.0 are used unmodified; their source\n")
	b.WriteString("code is available at the address given for each of them.\n\n")
	b.WriteString("Generated by `go run ./scripts/notices`; do not edit by hand.\n\n")
	fmt.Fprintf(&b, "## Go modules linked into the omega binary\n\n%d components.\n\n", len(components))
	for _, c := range components {
		fmt.Fprintf(&b, "- %s %s — %s\n", c.path, c.version, c.license)
	}
	for _, c := range components {
		fmt.Fprintf(&b, "\n%s\n%s %s\nLicense: %s\nSource: %s\n", strings.Repeat("=", 78), c.path, c.version, c.license, source(c.path))
		for _, t := range c.texts {
			fmt.Fprintf(&b, "\n--- %s ---\n\n%s\n", t.name, t.body)
		}
	}
	return b.Bytes()
}

func source(path string) string {
	if strings.HasPrefix(path, "go ") {
		return "https://go.dev"
	}
	return "https://" + path
}
