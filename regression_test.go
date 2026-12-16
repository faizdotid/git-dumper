package main

import (
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
)

func TestGitCheckoutConfinesWorktree(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary not available")
	}
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	outside := filepath.Join(root, "outside")
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, output)
		}
	}
	run("init", "-q", repo)
	run("-C", repo, "config", "user.email", "test@example.invalid")
	run("-C", repo, "config", "user.name", "test")
	if err := os.WriteFile(filepath.Join(repo, "controlled.txt"), []byte("controlled\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("-C", repo, "add", "controlled.txt")
	run("-C", repo, "commit", "-qm", "initial")
	if err := os.Remove(filepath.Join(repo, "controlled.txt")); err != nil {
		t.Fatal(err)
	}
	run("-C", repo, "config", "core.worktree", outside)

	if err := gitCheckout(repo, ""); err != nil {
		t.Fatal(err)
	}
	content, err := os.ReadFile(filepath.Join(repo, "controlled.txt"))
	if err != nil || string(content) != "controlled\n" {
		t.Fatalf("worktree content=%q err=%v", content, err)
	}
	if _, err := os.Stat(filepath.Join(outside, "controlled.txt")); !os.IsNotExist(err) {
		t.Fatalf("checkout escaped the destination: %v", err)
	}
}

func TestSanitizeFailureStopsCheckout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("read-only permission semantics differ on Windows")
	}
	dir := t.TempDir()
	gitDir := filepath.Join(dir, ".git")
	if err := os.MkdirAll(gitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(gitDir, "config")
	if err := os.WriteFile(path, []byte("[core]\neditor = /tmp/not-sanitized\n"), 0o444); err != nil {
		t.Fatal(err)
	}
	if err := sanitizeAndCheckout(&Config{Directory: dir}); err == nil || !strings.Contains(err.Error(), "failed to sanitize") {
		t.Fatalf("sanitizeAndCheckout error = %v", err)
	}
}

func TestObjectSHAsParsesReflogAndPeeledRefs(t *testing.T) {
	oldSHA := "1111111111111111111111111111111111111111"
	newSHA := "2222222222222222222222222222222222222222"
	peeledSHA := "3333333333333333333333333333333333333333"
	path := filepath.Join(t.TempDir(), "refs")
	content := oldSHA + " " + newSHA + "\n^" + peeledSHA + "\n" + zeroSHA1 + " " + newSHA + "\n"
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	got := objectSHAs([]string{path})
	for _, sha := range []string{oldSHA, newSHA, peeledSHA} {
		if !got[sha] {
			t.Errorf("missing SHA %s from %v", sha, got)
		}
	}
	if got[zeroSHA1] {
		t.Error("null SHA must be skipped")
	}
}

func TestIncompleteDumpReturnsFailure(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/.git/HEAD" {
			w.Header().Set("Content-Type", "application/octet-stream")
			io.WriteString(w, "ref: refs/heads/main\n")
			return
		}
		w.Header().Set("Content-Type", "text/plain")
		w.WriteHeader(http.StatusNotFound)
		io.WriteString(w, "missing")
	}))
	defer srv.Close()
	cfg := &Config{URL: srv.URL, Directory: filepath.Join(t.TempDir(), "dump"), Jobs: 1, Retry: 1, Timeout: 2, Method: http.MethodGet, Headers: map[string]string{}}
	if rc := fetchGit(cfg); rc != 1 {
		t.Fatalf("fetchGit returned %d, want 1", rc)
	}
}

func TestInitialHEADEnforcesMaxSize(t *testing.T) {
	var continued atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/.git/HEAD" {
			w.Header().Set("Content-Type", "application/octet-stream")
			io.WriteString(w, "ref: "+strings.Repeat("a", 128))
			return
		}
		continued.Store(true)
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()
	cfg := &Config{URL: srv.URL, Directory: filepath.Join(t.TempDir(), "dump"), Jobs: 1, Retry: 1, Timeout: 2, Method: http.MethodGet, Headers: map[string]string{}, MaxSize: 8}
	if rc := fetchGit(cfg); rc != 1 || continued.Load() {
		t.Fatalf("rc=%d continued=%v", rc, continued.Load())
	}
}

func TestReadResponseBodyLimitsAndEmptyInput(t *testing.T) {
	tests := []struct {
		name    string
		body    string
		maxSize int64
		wantErr bool
	}{
		{"at limit", "abc", 3, false},
		{"over limit", "abc", 2, true},
		{"unlimited", "abc", 0, false},
		{"maximum limit", "abc", math.MaxInt64, false},
		{"empty limited", "", 1, true},
		{"empty unlimited", "", 0, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body, err := readResponseBody(strings.NewReader(tt.body), tt.maxSize)
			if (err != nil) != tt.wantErr {
				t.Fatalf("body=%q err=%v", body, err)
			}
			if !tt.wantErr && string(body) != tt.body {
				t.Fatalf("body=%q, want %q", body, tt.body)
			}
		})
	}
}

func TestRecursiveIndexEnforcesMaxSize(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		io.WriteString(w, `<html><a href="HEAD">HEAD</a></html>`)
	}))
	defer srv.Close()
	f := newTestFetcher(t, srv, &Config{MaxSize: 4})
	if got := f.recursiveDownloadTask(".git/"); got != nil {
		t.Fatalf("tasks=%v", got)
	}
	if f.requiredFailures.Load() != 1 {
		t.Fatalf("required failures=%d", f.requiredFailures.Load())
	}
}

func TestChunkedEmptyBodyIsRejected(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
	}))
	defer srv.Close()
	f := newTestFetcher(t, srv, &Config{})
	f.requiredDownloadTask("empty")
	if _, err := os.Stat(filepath.Join(f.cfg.Directory, "empty")); !os.IsNotExist(err) {
		t.Fatalf("empty file was retained: %v", err)
	}
	if f.requiredFailures.Load() != 1 {
		t.Fatalf("required failures=%d", f.requiredFailures.Load())
	}
}

func TestFindRefsWriteFailureIsReported(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		io.WriteString(w, "ref: refs/heads/main\n")
	}))
	defer srv.Close()
	base := filepath.Join(t.TempDir(), "regular-file")
	if err := os.WriteFile(base, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	f := newTestFetcher(t, srv, &Config{Directory: base})
	if got := f.findRefsTask(".git/HEAD"); got != nil {
		t.Fatalf("tasks=%v", got)
	}
	if f.requiredFailures.Load() != 1 {
		t.Fatalf("required failures=%d", f.requiredFailures.Load())
	}
}

func TestRequiredAndOptionalDownloadFailures(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		w.WriteHeader(http.StatusNotFound)
		io.WriteString(w, "missing")
	}))
	defer srv.Close()
	f := newTestFetcher(t, srv, &Config{})
	f.downloadTask("optional")
	if f.requiredFailures.Load() != 0 {
		t.Fatal("optional 404 marked the dump incomplete")
	}
	f.requiredDownloadTask("required")
	if f.requiredFailures.Load() != 1 {
		t.Fatalf("required failures=%d", f.requiredFailures.Load())
	}
	if f.result() != 1 {
		t.Fatal("required failure did not produce exit code 1")
	}
}

func TestNormalizeProxyRejectsMalformedInput(t *testing.T) {
	valid := map[string]string{
		"localhost:1080":          "socks5://localhost:1080",
		"socks5:localhost:1080":   "socks5://localhost:1080",
		"socks4:127.0.0.1:1080":   "socks4://127.0.0.1:1080",
		"http://127.0.0.1:8080":   "http://127.0.0.1:8080",
		"[::1]:1080":              "socks5://[::1]:1080",
		"http://user:pass@h:8080": "http://user:pass@h:8080",
	}
	for input, want := range valid {
		got, err := normalizeProxy(input)
		if err != nil || got != want {
			t.Errorf("normalizeProxy(%q) = %q, %v; want %q", input, got, err, want)
		}
	}
	for _, input := range []string{
		"https://127.0.0.1:8080",
		"ftp://127.0.0.1:21",
		"localhost:0",
		"localhost:65536",
		"localhost:not-a-port",
		"http://localhost",
		"http://localhost:8080/path",
		"http://localhost:8080/?x=1",
	} {
		if got, err := normalizeProxy(input); err == nil {
			t.Errorf("normalizeProxy(%q) accepted %q", input, got)
		}
	}
}
