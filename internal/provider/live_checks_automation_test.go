package provider

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// The live checks and the live acceptance suite are started by a person. This
// file keeps them out of what starts by itself: the GitHub workflows, the
// pre-commit hooks, and the make and release steps the workflows run. It reads
// text, so .claude/TESTS.md lists what it cannot see.

var (
	// Whatever runs in CI may set TF_ACC: without credentials it reaches no
	// account. So a workflow must not name the script, or any MXROUTE_ variable,
	// which covers the credentials, the test domain and the checks' own switch.
	workflowLiveRE = regexp.MustCompile(`live-checks|MXROUTE_`)

	// A hook runs on a machine that may have the credentials loaded.
	hookLiveRE = regexp.MustCompile(`live-checks|MXROUTE_|TF_ACC|testacc`)
)

// liveLines returns the lines that match, apart from whole-line comments.
func liveLines(text string, re *regexp.Regexp) []string {
	var found []string

	for line := range strings.Lines(text) {
		line = strings.TrimSpace(line)

		if !strings.HasPrefix(line, "#") && re.MatchString(line) {
			found = append(found, line)
		}
	}

	return found
}

func TestNothingAutomaticRunsLive(t *testing.T) {
	t.Parallel()

	files := map[string]*regexp.Regexp{}

	for pattern, re := range map[string]*regexp.Regexp{
		"../../.github/workflows/*":      workflowLiveRE,
		"../../.github/actions/*/*":      workflowLiveRE,
		"../../GNUmakefile":              workflowLiveRE,
		"../../.goreleaser.y*ml":         workflowLiveRE,
		"../../.pre-commit-config*.yaml": hookLiveRE,
	} {
		matches, err := filepath.Glob(pattern)
		if err != nil {
			t.Fatal(err)
		}

		for _, file := range matches {
			files[file] = re
		}
	}

	// Without these the test would read nothing and pass.
	for _, file := range []string{
		"../../.github/workflows/test.yml", "../../.pre-commit-config.yaml", "../../.pre-commit-config-fix.yaml",
		"../../GNUmakefile", "../../.goreleaser.yml",
	} {
		if files[file] == nil {
			t.Errorf("%s was not found", file)
		}
	}

	for file, re := range files {
		content, err := os.ReadFile(file) // #nosec G304 -- a file of this repository
		if err != nil {
			t.Fatal(err)
		}

		for _, line := range liveLines(string(content), re) {
			t.Errorf("%s could run the live checks or the live suite: %s", file, line)
		}
	}
}

func TestLiveLines(t *testing.T) {
	t.Parallel()

	cases := []struct {
		text           string
		workflow, hook bool
	}{
		{"- run: bin/live-checks all --confirm x", true, true},
		{"entry: ./bin/live-checks", true, true},
		{"- run: bin/live-checks --confirm x --cli tofu:1.12 acceptance", true, true},
		{"MXROUTE_API_KEY: ${{ secrets.KEY }}", true, true},
		{"  MXROUTE_LIVE_CHECK: limit", true, true},
		{`TF_ACC: "1"`, false, true},
		{"entry: make testacc", false, true},
		{"# bin/live-checks needs MXROUTE_API_KEY and TF_ACC", false, false},
		{"run: go test -cover ./...", false, false},
	}

	for _, tc := range cases {
		for re, want := range map[*regexp.Regexp]bool{workflowLiveRE: tc.workflow, hookLiveRE: tc.hook} {
			got := liveLines("name: x\n"+tc.text+"\n", re)
			if want != slices.Contains(got, strings.TrimSpace(tc.text)) || len(got) > 1 {
				t.Errorf("%q against %s found %q, want it found: %v", tc.text, re, got, want)
			}
		}
	}
}
