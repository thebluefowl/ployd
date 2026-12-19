// SPDX-License-Identifier: AGPL-3.0-only

// Command changelog prints release notes for the commits between two refs,
// grouped by subject prefix: "WP-23: ..." under Work packages, conventional
// types (feat, fix, ...) under their own headings, everything else under Other.
//
//	go run ./hack/changelog [-from <ref>] [-to <ref>]
//
// -from defaults to the tag before -to (HEAD by default), or the first commit.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"
)

var (
	wpRe   = regexp.MustCompile(`^WP-\d+[a-z]?\b`)
	typeRe = regexp.MustCompile(`^([a-z]+)(\([^)]*\))?!?:`)
	// Headings in output order.
	groups = []string{"Work packages", "Features", "Fixes", "Other"}
	types  = map[string]string{"feat": "Features", "fix": "Fixes"}
)

func group(subject string) string {
	if wpRe.MatchString(subject) {
		return "Work packages"
	}
	if m := typeRe.FindStringSubmatch(subject); m != nil {
		if g, ok := types[m[1]]; ok {
			return g
		}
	}
	return "Other"
}

func render(subjects []string) string {
	by := map[string][]string{}
	for _, s := range subjects {
		if s = strings.TrimSpace(s); s != "" {
			g := group(s)
			by[g] = append(by[g], s)
		}
	}
	var b strings.Builder
	for _, g := range groups {
		if len(by[g]) == 0 {
			continue
		}
		fmt.Fprintf(&b, "## %s\n\n", g)
		for _, s := range by[g] {
			fmt.Fprintf(&b, "- %s\n", s)
		}
		b.WriteString("\n")
	}
	return b.String()
}

func git(args ...string) (string, error) {
	out, err := exec.CommandContext(context.Background(), "git", args...).Output() //nolint:gosec // fixed binary, refs from the release workflow
	return strings.TrimSpace(string(out)), err
}

func main() {
	from := flag.String("from", "", "start ref, exclusive (default: the tag before -to)")
	to := flag.String("to", "HEAD", "end ref, inclusive")
	flag.Parse()
	if *from == "" {
		// No earlier tag: the whole history.
		*from, _ = git("describe", "--tags", "--abbrev=0", *to+"^")
	}
	rng := *to
	if *from != "" {
		rng = *from + ".." + *to
	}
	out, err := git("log", "--no-merges", "--format=%s", rng)
	if err != nil {
		fmt.Fprintln(os.Stderr, "git log:", err)
		os.Exit(1)
	}
	fmt.Print(render(strings.Split(out, "\n")))
}
