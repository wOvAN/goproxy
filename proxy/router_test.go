// Copyright 2019 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package proxy

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRouterFetchDisabled(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "github.com", "x", "y", "@v", "list")
	if err := os.MkdirAll(filepath.Dir(file), 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte("v1.0.0\n"), 0o666); err != nil {
		t.Fatal(err)
	}
	// An expired list file: cache-only serving must bypass the TTL check.
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(file, old, old); err != nil {
		t.Fatal(err)
	}

	rt := NewRouter(NewServer(nil, nil), &RouterOptions{
		Proxy:        "http://127.0.0.1:1", // unreachable: any upstream hit fails
		DownloadRoot: root,
		CacheExpire:  time.Minute,
		DialTimeout:  300 * time.Millisecond, // fail fast, do not wait on the OS dial timeout
	})

	get := func(path string, cacheOnly bool) *http.Response {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "http://proxy/"+path, nil)
		if cacheOnly {
			req.Header.Set(HeaderDisableModuleFetch, "true")
		}
		rt.ServeHTTP(rec, req)
		return rec.Result()
	}

	// Cache-only hit: expired cache file is served, TTL bypassed, header echoed.
	resp := get("github.com/x/y/@v/list", true)
	if resp.StatusCode != http.StatusOK {
		t.Errorf("cache-only hit status = %d, want 200", resp.StatusCode)
	}
	if resp.Header.Get(HeaderDisableModuleFetch) != "true" {
		t.Error("cache-only response must echo Disable-Module-Fetch header")
	}
	_ = resp.Body.Close()

	// Cache-only miss: 410, never proxied (the unreachable proxy would
	// surface as 502 if it were contacted).
	resp = get("github.com/x/miss/@v/list", true)
	if resp.StatusCode != http.StatusGone {
		t.Errorf("cache-only miss status = %d, want 410", resp.StatusCode)
	}
	_ = resp.Body.Close()

	// Normal mode with expired list and dead proxy: stale-on-error serves
	// the cached copy (ErrorHandler falls back to the cache, so no 502).
	resp = get("github.com/x/y/@v/list", false)
	if resp.StatusCode != http.StatusOK {
		t.Errorf("expired cache with dead proxy: status = %d, want 200 (stale-on-error)", resp.StatusCode)
	}
	_ = resp.Body.Close()

	// A negative marker past its TTL plus a dead proxy: the ErrorHandler
	// fallback answers 404, the same answer the cache gives on a live probe.
	// (Expired on purpose: a fresh marker never reaches the upstream.)
	marker := filepath.Join(root, "github.com", "x", "dead", "@v", "list")
	if err := os.MkdirAll(filepath.Dir(marker), 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(marker, nil, 0o666); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(marker, old, old); err != nil {
		t.Fatal(err)
	}
	if resp = get("github.com/x/dead/@v/list", false); resp.StatusCode != http.StatusNotFound {
		t.Errorf("negative marker with dead proxy: status = %d, want 404", resp.StatusCode)
	}
	_ = resp.Body.Close()

	// Normal mode, nothing in cache, dead proxy: 502 from the error handler.
	resp = get("github.com/x/miss/@v/list", false)
	if resp.StatusCode != http.StatusBadGateway {
		t.Errorf("cache miss with dead proxy: status = %d, want 502", resp.StatusCode)
	}
	_ = resp.Body.Close()
}

func TestContentTypeFor(t *testing.T) {
	tests := []struct {
		path string
		want string
	}{
		{"/github.com/x/y/@latest", "application/json"},
		{"/github.com/x/y/@v/list", "text/plain; charset=UTF-8"},
		{"/github.com/x/y/@v/v1.0.0.info", "application/json"},
		{"/github.com/x/y/@v/v1.0.0.mod", "text/plain; charset=UTF-8"},
		{"/github.com/x/y/@v/v1.0.0.zip", "application/octet-stream"},
		{"/github.com/x/y", ""},
	}
	for _, tc := range tests {
		if got := contentTypeFor(tc.path); got != tc.want {
			t.Errorf("contentTypeFor(%q) = %q, want %q", tc.path, got, tc.want)
		}
	}
}

// TestServerSetsContentType: the Server (proxy mode) puts that mapping on its
// own responses, not just contentTypeFor in isolation.
func TestServerSetsContentType(t *testing.T) {
	rec := httptest.NewRecorder()
	NewServer(&stubOps{listBody: "v1.0.0\n"}, nil).ServeHTTP(
		rec, httptest.NewRequest(http.MethodGet, "/github.com/x/y/@v/list", nil))
	const want = "text/plain; charset=UTF-8"
	if got := rec.Header().Get("Content-Type"); got != want {
		t.Errorf("status = %d, Content-Type = %q, want %q", rec.Code, got, want)
	}
}

// TestRouterTraversal pins down current behavior: the cache lookup joins
// the raw request path onto downloadRoot. url.URL.String/RequestURI of a
// cleaned path normally has no ".." segments, record the exact upstream
// path shape so a regression (or a fix) is visible.
func TestRouterCachePathJoin(t *testing.T) {
	root := t.TempDir()
	secret := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(secret, []byte("s"), 0o666); err != nil {
		t.Fatal(err)
	}
	rt := NewRouter(NewServer(nil, nil), &RouterOptions{
		DownloadRoot: root,
	})
	rec := httptest.NewRecorder()
	req := &http.Request{
		Method: http.MethodGet,
		URL:    &url.URL{Path: "/../" + filepath.Base(secret)},
		Header: http.Header{},
	}
	rt.serveFromCache(&metricsResponseWriter{ResponseWriter: rec}, req, true)
	// Must not read files outside downloadRoot.
	if rec.Code == http.StatusOK && strings.Contains(rec.Body.String(), "s") {
		t.Errorf("path traversal: served %q from outside cache root", rec.Body.String())
	}
}

// TestCacheFileForCanonical pins the canonical, escaped version layout of
// cache paths: mixed-case and unescaped variants of one version map to one
// file, list/@latest pass through untouched.
func TestCacheFileForCanonical(t *testing.T) {
	for _, tc := range []struct{ url, want string }{
		{"/github.com/Azure/sdk/@v/v1.2.3.info", "/go/github.com/Azure/sdk/@v/v1.2.3.info"},
		{"/github.com/!p!roton!mail/go-crypto/@v/V1.2.3.mod", "/go/github.com/!p!roton!mail/go-crypto/@v/v1.2.3.mod"},
		{"/github.com/a/b/@v/v2.6.3+incompatible.zip", "/go/github.com/a/b/@v/v2.6.3+incompatible.zip"},
		{"/github.com/a/b/@v/list", "/go/github.com/a/b/@v/list"},
		{"/github.com/a/b/@latest", "/go/github.com/a/b/@latest"},
	} {
		if got := cacheFileFor("/go", tc.url); got != tc.want {
			t.Errorf("cacheFileFor(%q) = %q, want %q", tc.url, got, tc.want)
		}
	}
}

func TestRouterListNegativeCache(t *testing.T) {
	var hits int
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		http.NotFound(w, r)
	}))
	defer up.Close()
	root := t.TempDir()
	file := filepath.Join(root, "example.com", "a", "b", "@v", "list")
	if err := os.MkdirAll(filepath.Dir(file), 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, nil, 0o666); err != nil {
		t.Fatal(err)
	}
	rt := NewRouter(NewServer(&stubOps{}, nil), &RouterOptions{
		Proxy:        up.URL + ",direct",
		DownloadRoot: root,
		CacheExpire:  time.Minute,
	})
	rec := httptest.NewRecorder()
	rt.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/example.com/a/b/@v/list", nil))
	if rec.Code != http.StatusNotFound {
		t.Errorf("status = %d, want 404", rec.Code)
	}
	if hits != 0 {
		t.Errorf("negative cache marker must not hit upstream, %d hits", hits)
	}
}

// TestRouterChainNegativeMarks: a chain answering not-exist for @latest
// writes a negative marker, so the next probe is answered 404 from cache
// without touching the upstream.
func TestRouterChainNegativeMarks(t *testing.T) {
	var hits int
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		http.NotFound(w, r)
	}))
	defer up.Close()
	root := t.TempDir()
	rt := NewRouter(NewServer(&stubOps{}, nil), &RouterOptions{
		Proxy:        up.URL + ",direct",
		DownloadRoot: root,
		CacheExpire:  time.Minute,
	})
	get := func() int {
		rec := httptest.NewRecorder()
		rt.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/example.com/a/b/@latest", nil))
		return rec.Code
	}
	if code := get(); code != http.StatusNotFound {
		t.Fatalf("first status = %d, want 404", code)
	}
	if hits != 1 {
		t.Errorf("first probe hits = %d, want 1", hits)
	}
	if code := get(); code != http.StatusNotFound {
		t.Fatalf("second status = %d, want 404", code)
	}
	if hits != 1 {
		t.Errorf("marked probe must not hit upstream, hits = %d", hits)
	}
	if fi, err := os.Stat(filepath.Join(root, "example.com", "a", "b", "@latest")); err != nil || fi.Size() != 0 {
		t.Errorf("marker file = %v, %v, want empty", fi, err)
	}
}

// TestChainFailureHidesUpstreamError: an exhausted chain with transport
// failures answers 502 with a fixed message, never the transport error text
// (which embeds the step URL, including user:password credentials).
func TestChainFailureHidesUpstreamError(t *testing.T) {
	rt := NewRouter(NewServer(&stubOps{}, nil), &RouterOptions{
		Proxy:        "http://user:pass@127.0.0.1:1,off",
		DownloadRoot: t.TempDir(),
		CacheExpire:  time.Minute,
	})
	rec := httptest.NewRecorder()
	rt.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/example.com/a/b/@v/list", nil))
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", rec.Code)
	}
	if body := rec.Body.String(); strings.Contains(body, "user:pass") || strings.Contains(body, "127.0.0.1:1") {
		t.Errorf("502 body leaks the upstream URL/credentials: %q", body)
	}
}

func TestMetricsImplicitStatus(t *testing.T) {
	mw := NewMetricsResponseWriter(httptest.NewRecorder())
	if _, err := mw.Write([]byte("x")); err != nil {
		t.Fatal(err)
	}
	if got := mw.status(); got != "200" {
		t.Errorf("status after a Write without WriteHeader = %q, want 200", got)
	}
}
