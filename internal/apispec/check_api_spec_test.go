// Package apispec tests bin/check-api-spec, the script that compares the
// committed OpenAPI snapshot with the live one.
package apispec

import (
	"bytes"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const (
	snapshotSpec = "openapi: 3.0.3\ninfo:\n  title: Old\n"
	changedSpec  = "openapi: 3.0.3\ninfo:\n  title: New\n"
	errorPage    = "<!DOCTYPE html>\n<html><body>Down for maintenance</body></html>\n"

	// docsPage is an HTML page with a spec embedded in it.
	docsPage = "\n<!DOCTYPE html>\n<script>\nconst spec = {\n\"openapi\": \"3.0.3\"\n}\n</script>\n"

	bom = "\ufeff"

	// keptFile is where the cases that pass -o keep the fetched copy.
	keptFile = "kept.yaml"
)

// TestCheckAPISpec pins the exit-code contract callers rely on: 0 in sync,
// 1 drift, 2 the check could not run.
func TestCheckAPISpec(t *testing.T) {
	// Fatal rather than Skip: a skipped run would read as a tested script.
	for _, tool := range []string{"bash", "curl", "diff", "grep", "head", "tr"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Fatalf("bin/check-api-spec needs %s: %v", tool, err)
		}
	}

	srv := newSpecServer(t)

	tests := []struct {
		name string
		url  string
		args []string

		// diffStub, when set, is a script that shadows the real diff.
		diffStub         string
		unwritableStdout bool
		unwritableStderr bool

		wantCode   int
		wantStdout []string
		wantStderr string

		// wantKept is the content of keptFile; empty means no such file.
		wantKept string
	}{
		{
			name:       "in sync",
			url:        srv.URL + "/same",
			wantCode:   0,
			wantStdout: []string{"in sync"},
		},
		{
			name:       "drift",
			url:        srv.URL + "/changed",
			wantCode:   1,
			wantStdout: []string{"\n-  title: Old\n", "\n+  title: New\n"},
		},
		{
			name:       "missing file",
			url:        "file://" + filepath.Join(t.TempDir(), "missing.yaml"),
			wantCode:   2,
			wantStderr: "fetch failed",
		},
		{
			name:       "HTTP 404",
			url:        srv.URL + "/not-found",
			wantCode:   2,
			wantStderr: "fetch failed",
		},
		{
			name:       "redirect to a matching spec",
			url:        srv.URL + "/redirect",
			wantCode:   0,
			wantStdout: []string{"in sync"},
		},
		{
			name:       "empty response",
			url:        srv.URL + "/empty",
			wantCode:   2,
			wantStderr: "empty response",
		},
		{
			name:       "diff itself fails",
			url:        srv.URL + "/changed",
			diffStub:   "#!/bin/sh\nexit 2\n",
			wantCode:   2,
			wantStderr: "diff failed",
		},
		{
			name:       "output is the snapshot",
			url:        srv.URL + "/changed",
			args:       []string{"-o", "api/openapi.yaml"},
			wantCode:   2,
			wantStderr: "refusing to overwrite the snapshot",
		},
		{
			name:             "in sync with stdout unwritable",
			url:              srv.URL + "/same",
			unwritableStdout: true,
			wantCode:         2,
			wantStderr:       "cannot write to stdout",
		},
		{
			name:             "help with stdout unwritable",
			url:              srv.URL + "/same",
			args:             []string{"--help"},
			unwritableStdout: true,
			wantCode:         2,
			wantStderr:       "cannot write to stdout",
		},
		{
			name:       "output keeps the compared copy",
			url:        srv.URL + "/changed",
			args:       []string{"-o", keptFile},
			wantCode:   1,
			wantStdout: []string{"\n+  title: New\n"},
			wantKept:   changedSpec,
		},
		{
			name:       "error page served with HTTP 200",
			url:        srv.URL + "/error-page",
			args:       []string{"-o", keptFile},
			wantCode:   2,
			wantStderr: "not an OpenAPI document",
		},
		{
			name:       "HTML page with a spec embedded",
			url:        srv.URL + "/docs-page",
			wantCode:   2,
			wantStderr: "not an OpenAPI document",
		},
		{
			name:       "JSON error envelope served with HTTP 200",
			url:        srv.URL + "/json-error",
			wantCode:   2,
			wantStderr: "not an OpenAPI document",
		},
		{
			name:       "HTML after a long run of white space",
			url:        srv.URL + "/padded-page",
			wantCode:   2,
			wantStderr: "not an OpenAPI document",
		},
		{
			name:       "HTML after white space and a byte-order mark",
			url:        srv.URL + "/late-bom-page",
			wantCode:   2,
			wantStderr: "not an OpenAPI document",
		},
		{
			name:       "text that starts a line with openapi",
			url:        srv.URL + "/text",
			wantCode:   2,
			wantStderr: "not an OpenAPI document",
		},
		{
			name:       "openapi key without a value",
			url:        srv.URL + "/no-value",
			wantCode:   2,
			wantStderr: "not an OpenAPI document",
		},
		{
			name:       "nested openapi key",
			url:        srv.URL + "/nested",
			wantCode:   2,
			wantStderr: "not an OpenAPI document",
		},
		{
			name:       "space before the colon",
			url:        srv.URL + "/spaced-colon",
			wantCode:   1,
			wantStdout: []string{"\n+openapi : 3.0.3\n"},
		},
		{
			name:       "quoted version",
			url:        srv.URL + "/quoted-version",
			wantCode:   1,
			wantStdout: []string{"\n+openapi: \"3.0.3\"\n"},
		},
		{
			name:       "byte-order mark",
			url:        srv.URL + "/bom",
			wantCode:   1,
			wantStdout: []string{"\n+" + bom + "openapi: 3.0.3\n"},
		},
		{
			name:       "double-quoted key",
			url:        srv.URL + "/double-quoted",
			wantCode:   1,
			wantStdout: []string{"\n+\"openapi\": 3.0.3\n"},
		},
		{
			name:       "single-quoted key",
			url:        srv.URL + "/single-quoted",
			wantCode:   1,
			wantStdout: []string{"\n+'openapi': 3.0.3\n"},
		},
		{
			name:       "JSON on one line, keys sorted",
			url:        srv.URL + "/json-compact",
			wantCode:   1,
			wantStdout: []string{`+{"info":{"title":"New"},"openapi":"3.0.3"}`},
		},
		{
			name:       "indented JSON with a byte-order mark",
			url:        srv.URL + "/json-indented",
			wantCode:   1,
			wantStdout: []string{"\n+  \"openapi\": \"3.0.3\",\n"},
		},
		{
			name:             "failed fetch with stderr unwritable",
			url:              srv.URL + "/not-found",
			unwritableStderr: true,
			wantCode:         2,
		},
		{
			name:             "usage error with stderr unwritable",
			url:              srv.URL + "/same",
			args:             []string{"--no-such-option"},
			unwritableStderr: true,
			wantCode:         2,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := newTree(t)
			snapshot := filepath.Join(root, "api", "openapi.yaml")

			path := os.Getenv("PATH")
			if tt.diffStub != "" {
				path = stubDiff(t, tt.diffStub) + string(os.PathListSeparator) + path
			}

			var stdout, stderr bytes.Buffer

			cmd := exec.CommandContext(t.Context(), "bash", "bin/check-api-spec")
			cmd.Args = append(cmd.Args, tt.args...)
			cmd.Dir = root
			cmd.Stdout = &stdout
			cmd.Stderr = &stderr

			// A complete environment, so no proxy setting or ~/.curlrc from
			// the host can redirect the fetch.
			cmd.Env = []string{
				"PATH=" + path,
				"HOME=" + root,
				"TMPDIR=" + t.TempDir(),
				"MXROUTE_OPENAPI_URL=" + tt.url,
			}

			// A read-only descriptor fails every write, and unlike /dev/full
			// it exists outside Linux.
			readOnly, err := os.Open(snapshot)
			if err != nil {
				t.Fatal(err)
			}
			defer readOnly.Close()

			if tt.unwritableStdout {
				cmd.Stdout = readOnly
			}

			if tt.unwritableStderr {
				cmd.Stderr = readOnly
			}

			var exitErr *exec.ExitError
			if err := cmd.Run(); err != nil && !errors.As(err, &exitErr) {
				t.Fatalf("run script: %v", err)
			}

			if got := cmd.ProcessState.ExitCode(); got != tt.wantCode {
				t.Errorf("exit code = %d, want %d", got, tt.wantCode)
			}

			for _, want := range tt.wantStdout {
				if !strings.Contains(stdout.String(), want) {
					t.Errorf("stdout lacks %q", want)
				}
			}

			if tt.wantCode == 2 && stdout.Len() > 0 {
				t.Error("stdout is not empty for a check that could not run")
			}

			if !strings.Contains(stderr.String(), tt.wantStderr) {
				t.Errorf("stderr lacks %q", tt.wantStderr)
			}

			if got := readFile(t, snapshot); got != snapshotSpec {
				t.Errorf("snapshot was modified, now:\n%s", got)
			}

			checkKept(t, filepath.Join(root, keptFile), tt.wantKept)

			if t.Failed() {
				t.Logf("stdout:\n%s\nstderr:\n%s", &stdout, &stderr)
			}
		})
	}
}

// checkKept verifies the copy -o left at path; an empty want means no file
// may be there.
func checkKept(t *testing.T, path, want string) {
	t.Helper()

	if want == "" {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("stat %s: %v, want no such file", keptFile, err)
		}

		return
	}

	if got := readFile(t, path); got != want {
		t.Errorf("kept copy = %q, want %q", got, want)
	}
}

// newSpecServer serves each response the script has to tell apart.
func newSpecServer(t *testing.T) *httptest.Server {
	t.Helper()

	mux := http.NewServeMux()

	for path, body := range map[string]string{
		"/same":           snapshotSpec,
		"/changed":        changedSpec,
		"/error-page":     errorPage,
		"/docs-page":      docsPage,
		"/json-error":     `{"success":false,"error":{"code":"SERVER_ERROR","message":"openapi: down"}}`,
		"/padded-page":    strings.Repeat(" ", 600) + "<html>\nopenapi: 3.0.3\n</html>\n",
		"/late-bom-page":  "\n" + bom + "<html>\nopenapi: 3.0.3\n</html>\n",
		"/text":           "Service down.\nopenapi: is unavailable\n",
		"/no-value":       "openapi:\n",
		"/nested":         "info:\n  openapi: 3.0.3\n",
		"/spaced-colon":   strings.Replace(snapshotSpec, "openapi:", "openapi :", 1),
		"/quoted-version": strings.Replace(snapshotSpec, "3.0.3", `"3.0.3"`, 1),
		"/bom":            bom + snapshotSpec,
		"/double-quoted":  strings.Replace(snapshotSpec, "openapi", `"openapi"`, 1),
		"/single-quoted":  strings.Replace(snapshotSpec, "openapi", "'openapi'", 1),
		"/json-compact":   `{"info":{"title":"New"},"openapi":"3.0.3"}`,
		"/json-indented":  bom + "{\n  \"openapi\": \"3.0.3\",\n  \"info\": {}\n}\n",
	} {
		mux.HandleFunc(path, func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(body))
		})
	}

	mux.HandleFunc("/empty", func(http.ResponseWriter, *http.Request) {})
	mux.HandleFunc("/not-found", http.NotFound)
	mux.Handle("/redirect", http.RedirectHandler("/same", http.StatusFound))

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	return srv
}

// newTree returns a repository root holding a copy of the real script and
// its own snapshot; the script finds the snapshot relative to itself.
func newTree(t *testing.T) string {
	t.Helper()

	root := t.TempDir()

	for _, dir := range []string{"api", "bin"} {
		if err := os.Mkdir(filepath.Join(root, dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}

	script := readFile(t, filepath.Join("..", "..", "bin", "check-api-spec"))

	writeFile(t, filepath.Join(root, "bin", "check-api-spec"), script)
	writeFile(t, filepath.Join(root, "api", "openapi.yaml"), snapshotSpec)

	return root
}

// stubDiff returns a directory whose only entry is an executable diff.
func stubDiff(t *testing.T, script string) string {
	t.Helper()

	dir := t.TempDir()
	stub := filepath.Join(dir, "diff")

	writeFile(t, stub, script)

	if err := os.Chmod(stub, 0o700); err != nil {
		t.Fatal(err)
	}

	return dir
}

func readFile(t *testing.T, path string) string {
	t.Helper()

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	return string(data)
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()

	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}
