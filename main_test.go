package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/goproxyio/goproxy/v2/proxy"
	"golang.org/x/mod/module"
)

func TestMapNotFound(t *testing.T) {
	notFound := fmt.Errorf("go: list -m -json -versions X@latest:\ngo: X@latest: no matching versions for query \"latest\"\n")
	if !errors.Is(mapNotFound(notFound), fs.ErrNotExist) {
		t.Error("go command not-found diagnostic must map to fs.ErrNotExist")
	}
	unrecognized := fmt.Errorf("go: list -m -json -versions X/y@latest:\ngo: X/y@latest: unrecognized import path \"X/y\": reading https://X/y?go-get=1: 404 Not Found\n")
	if !errors.Is(mapNotFound(unrecognized), fs.ErrNotExist) {
		t.Error("unrecognized import path must map to fs.ErrNotExist")
	}
	other := fmt.Errorf("go: mod download -json X@v1.0.0:\nexit status 1\n")
	if errors.Is(mapNotFound(other), fs.ErrNotExist) {
		t.Error("transient go command failure must not map to fs.ErrNotExist")
	}
	gitAuth := fmt.Errorf("go: list -m -json -versions github.com/a/b/c@latest:\ngo: github.com/a/b/c: git ls-remote -q origin: exit status 128:\nfatal: could not read Username for 'https://github.com': terminal prompts disabled\n")
	if errors.Is(mapNotFound(gitAuth), fs.ErrNotExist) {
		t.Error("git credential failure is a proxy-host problem, must stay 500")
	}
}

// TestFetchDisabled serves a primed download cache with
// Disable-Module-Fetch: true, without ever running the go command.
func TestFetchDisabled(t *testing.T) {
	downloadRoot = t.TempDir()
	const mod = "example.com/mod"
	escMod, _ := module.EscapePath(mod)
	dir := filepath.Join(downloadRoot, escMod, "@v")
	if err := os.MkdirAll(dir, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "list"), []byte("v1.0.0\n"), 0o666); err != nil {
		t.Fatal(err)
	}
	info := `{"Version":"v1.0.0","Time":"2020-01-01T00:00:00Z"}`
	if err := os.WriteFile(filepath.Join(dir, "v1.0.0.info"), []byte(info), 0o666); err != nil {
		t.Fatal(err)
	}

	h := proxy.NewServer(new(ops), nil)
	get := func(path string, cacheOnly bool) *http.Response {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "http://proxy/"+path, nil)
		if cacheOnly {
			req.Header.Set(proxy.HeaderDisableModuleFetch, "true")
		}
		h.ServeHTTP(rec, req)
		return rec.Result()
	}

	// Cache-only hit: cached list and info are served with the header set.
	resp := get(mod+"/@v/list", true)
	if resp.StatusCode != http.StatusOK {
		t.Errorf("cached list status = %d, want 200", resp.StatusCode)
	}
	if resp.Header.Get(proxy.HeaderDisableModuleFetch) != "true" {
		t.Error("cache-only response must echo Disable-Module-Fetch header")
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if strings.TrimSpace(string(body)) != "v1.0.0" {
		t.Errorf("cached list body = %q, want v1.0.0", body)
	}

	resp = get(mod+"/@latest", true)
	if resp.StatusCode != http.StatusOK {
		t.Errorf("cached @latest status = %d, want 200", resp.StatusCode)
	}
	body, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if !strings.Contains(string(body), "v1.0.0") {
		t.Errorf("@latest body = %q, want latest from cached list", body)
	}

	resp = get(mod+"/@v/v1.0.0.info", true)
	if resp.StatusCode != http.StatusOK {
		t.Errorf("cached info status = %d, want 200", resp.StatusCode)
	}
	_ = resp.Body.Close()

	// Cache-only miss: 410 with the header, no go command run.
	resp = get("example.com/other/@v/list", true)
	if resp.StatusCode != http.StatusGone {
		t.Errorf("cache-only miss status = %d, want 410", resp.StatusCode)
	}
	if resp.Header.Get(proxy.HeaderDisableModuleFetch) != "true" {
		t.Error("cache-only miss must carry Disable-Module-Fetch header")
	}
	_ = resp.Body.Close()
}

func TestListNegativeCache(t *testing.T) {
	downloadRoot = t.TempDir()
	oldExpire := cacheExpire
	cacheExpire = time.Hour
	defer func() { cacheExpire = oldExpire }()
	const mpath = "example.com/a/b"
	file := listPath(mpath)
	if err := os.MkdirAll(filepath.Dir(file), 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, nil, 0o666); err != nil {
		t.Fatal(err)
	}
	if _, err := new(ops).List(context.Background(), mpath); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("fresh empty list file must serve as cached not-found, got %v", err)
	}
	if _, err := new(ops).Latest(context.Background(), mpath); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("fresh empty list file must answer @latest from cache, got %v", err)
	}
}

func TestMarkListNotFoundPreservesExisting(t *testing.T) {
	oldRoot := downloadRoot
	downloadRoot = t.TempDir()
	t.Cleanup(func() { downloadRoot = oldRoot })
	const mpath = "example.com/a/b"
	file := listPath(mpath)
	if err := os.MkdirAll(filepath.Dir(file), 0o777); err != nil {
		t.Fatal(err)
	}
	const valid = "v1.0.0\n"
	if err := os.WriteFile(file, []byte(valid), 0o666); err != nil {
		t.Fatal(err)
	}
	markListNotFound(mpath)
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != valid {
		t.Errorf("not-found marker overwrote a valid list: %q, want %q", data, valid)
	}
}

func TestMarkListNotFoundRefreshesExpiredMarker(t *testing.T) {
	oldRoot := downloadRoot
	downloadRoot = t.TempDir()
	t.Cleanup(func() { downloadRoot = oldRoot })
	const mpath = "example.com/a/b"
	file := listPath(mpath)
	if err := os.MkdirAll(filepath.Dir(file), 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, nil, 0o666); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(file, old, old); err != nil {
		t.Fatal(err)
	}

	markListNotFound(mpath)
	info, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	if !info.ModTime().After(old) {
		t.Errorf("expired marker was not refreshed: modtime = %v, old = %v", info.ModTime(), old)
	}
	if info.Size() != 0 {
		t.Errorf("marker size = %d, want 0", info.Size())
	}
}

func TestListEmptyAndNotFound(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("sh not available")
	}
	root := t.TempDir()
	infoPath := filepath.Join(root, "latest.info")
	if err := os.WriteFile(infoPath, []byte(`{"Version":"v0.0.0-20260101000000-abcdefabcdef"}`), 0o666); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(root, "fake-go")
	const scriptBody = `#!/bin/sh
case "$1" in
list)
  case "$5" in
    example.com/notags@latest)
      printf '%s\n' 'no matching versions for query "latest"' >&2
      exit 1
      ;;
    example.com/empty@latest)
      printf '%s\n' '{"Path":"example.com/empty"}'
      ;;
  esac
  ;;
mod)
  printf '%s\n' "{\"Path\":\"example.com/empty\",\"Version\":\"v0.0.0-20260101000000-abcdefabcdef\",\"Info\":\"$INFO_FILE\"}"
  ;;
esac
`
	if err := os.WriteFile(script, []byte(scriptBody), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("INFO_FILE", infoPath)
	oldRoot, oldGoBin, oldExpire := downloadRoot, goBin, cacheExpire
	downloadRoot = filepath.Join(root, "cache")
	goBin = script
	cacheExpire = time.Hour
	t.Cleanup(func() {
		downloadRoot = oldRoot
		goBin = oldGoBin
		cacheExpire = oldExpire
	})

	h := proxy.NewServer(new(ops), nil)
	get := func(path string, cacheOnly ...bool) (int, string) {
		req := httptest.NewRequest(http.MethodGet, "/"+path, nil)
		if len(cacheOnly) > 0 && cacheOnly[0] {
			req.Header.Set(proxy.HeaderDisableModuleFetch, "true")
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		resp := rec.Result()
		body, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode, string(body)
	}

	for i := 0; i < 2; i++ {
		status, body := get("example.com/empty/@v/list")
		if status != http.StatusOK || body != "\n" {
			t.Errorf("empty list request %d: status = %d, body = %q, want 200 and one newline", i+1, status, body)
		}
	}
	if status, body := get("example.com/empty/@latest"); status != http.StatusOK || !strings.Contains(body, "v0.0.0-") {
		t.Errorf("latest for untagged module: status = %d, body = %q, want 200 and pseudo-version", status, body)
	}
	for i := 0; i < 2; i++ {
		if status, _ := get("example.com/notags/@v/list"); status != http.StatusNotFound {
			t.Errorf("not-found list request %d: status = %d, want 404", i+1, status)
		}
	}
	if status, body := get("example.com/empty/@v/list", true); status != http.StatusOK || body != "\n" {
		t.Errorf("cache-only empty list: status = %d, body = %q, want 200 and one newline", status, body)
	}
	if status, _ := get("example.com/notags/@v/list", true); status != http.StatusNotFound {
		t.Errorf("cache-only negative marker: status = %d, want 404", status)
	}
}

// TestGoJSONTimeout: a hung go command is killed at fetchTimeout, so its
// goCmdSem slot is released and the proxy cannot stall on dead hosts.
func TestGoJSONTimeout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("sh not available")
	}
	old := fetchTimeout
	fetchTimeout = 100 * time.Millisecond
	defer func() { fetchTimeout = old }()
	start := time.Now()
	err := goJSON(nil, "sh", "-c", "sleep 30")
	if err == nil {
		t.Fatal("hung command must fail at fetchTimeout")
	}
	// Kill at 100ms; cmd.Run returns after WaitDelay (5s) closes the pipes
	// the sleep child inherited, never the full 30s of the hung command.
	if d := time.Since(start); d > 15*time.Second {
		t.Errorf("kill took %v, want fetchTimeout + WaitDelay", d)
	}
}

func TestServerServesFreshInfo(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("sh not available")
	}
	root := t.TempDir()
	infoPath := filepath.Join(root, "fresh.info")
	info := []byte(`{"Version":"v1.0.0"}`)
	if err := os.WriteFile(infoPath, info, 0o666); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(root, "fake-go")
	const scriptBody = `#!/bin/sh
printf '%s\n' "{\"Path\":\"example.com/freshinfo\",\"Version\":\"v1.0.0\",\"Info\":\"$INFO_FILE\"}"
`
	if err := os.WriteFile(script, []byte(scriptBody), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("INFO_FILE", infoPath)
	oldRoot, oldGoBin := downloadRoot, goBin
	downloadRoot = filepath.Join(root, "cache")
	goBin = script
	t.Cleanup(func() {
		downloadRoot = oldRoot
		goBin = oldGoBin
	})

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/example.com/freshinfo/@v/v1.0.0.info", nil)
	proxy.NewServer(new(ops), nil).ServeHTTP(rec, req)
	resp := rec.Result()
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("fresh info status = %d, want 200; body = %q", resp.StatusCode, body)
	}
	if string(body) != string(info) {
		t.Errorf("fresh info body = %q, want %q", body, info)
	}

	staleInfo := filepath.Join(downloadRoot, "example.com", "freshinfo", "@v", "master.info")
	if err := os.MkdirAll(filepath.Dir(staleInfo), 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(staleInfo, []byte(`{"Version":"stale"}`), 0o666); err != nil {
		t.Fatal(err)
	}

	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/example.com/freshinfo/@v/master.info", nil)
	proxy.NewServer(new(ops), nil).ServeHTTP(rec, req)
	resp = rec.Result()
	body, err = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK || string(body) != string(info) {
		t.Errorf("revision info: status = %d, body = %q, want 200 and %q", resp.StatusCode, body, info)
	}
}

type capableResponseWriter struct {
	header   http.Header
	flushed  bool
	hijacked bool
}

func (w *capableResponseWriter) Header() http.Header         { return w.header }
func (w *capableResponseWriter) WriteHeader(int)             {}
func (w *capableResponseWriter) Write(p []byte) (int, error) { return len(p), nil }
func (w *capableResponseWriter) Flush()                      { w.flushed = true }
func (w *capableResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	w.hijacked = true
	return nil, nil, nil
}

func TestRequestLoggerPreservesResponseController(t *testing.T) {
	underlying := &capableResponseWriter{header: make(http.Header)}
	handler := proxy.MetricsMiddleware("test", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := http.NewResponseController(w).Flush(); err != nil {
			t.Errorf("flush through logging wrappers: %v", err)
		}
		if _, _, err := http.NewResponseController(w).Hijack(); err != nil {
			t.Errorf("hijack through logging wrappers: %v", err)
		}
	}))
	(&requestLogger{h: handler}).ServeHTTP(underlying, httptest.NewRequest(http.MethodGet, "/", nil))
	if !underlying.flushed {
		t.Error("flush did not reach the underlying ResponseWriter")
	}
	if !underlying.hijacked {
		t.Error("hijack did not reach the underlying ResponseWriter")
	}
}
