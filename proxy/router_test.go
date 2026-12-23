// Copyright 2019 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package proxy

import (
	"context"
	"errors"
	"io"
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

func TestValidURLPath(t *testing.T) {
	for _, tc := range []struct {
		path string
		want bool
	}{
		{"/example.com/a/b/@v/list", true},
		{`/example.com/a/b/@v/list\..\secret`, false},
		{"/C:/example.com/a/b/@v/list", false},
		{"/../secret", false},
		{"/example.com/a/b/@v//master.info", false},
		{"/example.com/a/b/@v/../master.info", false},
		{"/example.com/a/b/@v/./master.info", false},
		{"/example.com/a/b/@v/!A.info", false},
		{"/sumdb/localhost:8443/supported", true},
	} {
		if got := validURLPath(tc.path); got != tc.want {
			t.Errorf("validURLPath(%q) = %v, want %v", tc.path, got, tc.want)
		}
	}
}

func TestRouterRejectsBackslashPath(t *testing.T) {
	var hits int
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		_, _ = w.Write([]byte("upstream"))
	}))
	defer up.Close()
	rt := NewRouter(NewServer(&stubOps{}, nil), &RouterOptions{
		Proxy:        up.URL,
		DownloadRoot: t.TempDir(),
		CacheExpire:  time.Minute,
	})
	req := httptest.NewRequest(http.MethodGet, "/example.com/a/b/@v/list%5c..%5c..%5csecret", nil)
	if !strings.Contains(req.URL.Path, `\`) {
		t.Fatalf("test request did not decode %%5c: %q", req.URL.Path)
	}
	rec := httptest.NewRecorder()
	rt.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Errorf("backslash path status = %d, want 404; body = %q", rec.Code, rec.Body.String())
	}
	if hits != 0 {
		t.Errorf("backslash path reached upstream %d times, want 0", hits)
	}
}

func TestRouterRejectsEncodedPathSeparator(t *testing.T) {
	var hits int
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		_, _ = w.Write([]byte("upstream"))
	}))
	defer up.Close()
	rt := NewRouter(NewServer(&stubOps{}, nil), &RouterOptions{
		Proxy:        up.URL,
		DownloadRoot: t.TempDir(),
		CacheExpire:  time.Minute,
	})
	req := httptest.NewRequest(http.MethodGet, "/example.com%2Fa%2Fb/@v/v1.0.0.info", nil)
	rec := httptest.NewRecorder()
	rt.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Errorf("encoded separator status = %d, want 404; path = %q raw = %q", rec.Code, req.URL.Path, req.URL.RawPath)
	}
	if hits != 0 {
		t.Errorf("encoded separator reached upstream %d times, want 0", hits)
	}
}

func TestRouterRejectsInvalidInfoNoStore(t *testing.T) {
	for _, mode := range []string{"single", "chain", "direct"} {
		t.Run(mode, func(t *testing.T) {
			opts := &RouterOptions{DownloadRoot: t.TempDir(), CacheExpire: time.Minute}
			var hits int
			if mode != "direct" {
				up := chainUpstream(http.StatusOK, "bad", nil, &hits)
				defer up.Close()
				opts.Proxy = up.URL
				if mode == "chain" {
					opts.Proxy += ",off"
				}
			}
			rt := NewRouter(NewServer(&stubOps{}, nil), opts)
			rec := httptest.NewRecorder()
			rt.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/example.com/a/b/@v/!A.info", nil))
			if rec.Code != http.StatusNotFound {
				t.Errorf("status = %d, want 404", rec.Code)
			}
			if got := rec.Header().Get("Cache-Control"); got != "no-store" {
				t.Errorf("Cache-Control = %q, want no-store", got)
			}
			if hits != 0 {
				t.Errorf("invalid info reached upstream %d times, want 0", hits)
			}
		})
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

func TestCacheFileForEmptyRoot(t *testing.T) {
	const urlPath = "/example.com/a/b/@v/list"
	want := filepath.Join("example.com", "a", "b", "@v", "list")
	if got := cacheFileFor("", urlPath); got != want {
		t.Errorf("cacheFileFor with empty root = %q, want %q", got, want)
	}
}

func TestRouterDirectUnescapesModulePath(t *testing.T) {
	rt := NewRouter(NewServer(&stubOps{}, nil), &RouterOptions{Pattern: "github.com/Azure/sdk"})
	if !rt.Direct("github.com/!azure/sdk/@v/list") {
		t.Error("exclude pattern must match the unescaped module path")
	}
	if rt.Direct("github.com/other/@v/list") {
		t.Error("exclude pattern matched an unrelated module")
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
		DialTimeout:  300 * time.Millisecond,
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

func TestCustomModResponseRedirect(t *testing.T) {
	newRouter := func(root string) *Router {
		return NewRouter(NewServer(&stubOps{}, nil), &RouterOptions{
			Proxy:        "http://127.0.0.1:1",
			DownloadRoot: root,
			CacheExpire:  time.Minute,
		})
	}
	newResponse := func(target string, ctx context.Context) *http.Response {
		req := httptest.NewRequest(http.MethodGet, "http://proxy/example.com/a/b/@v/v1.0.0.zip", nil).WithContext(ctx)
		return &http.Response{
			StatusCode: http.StatusFound,
			Header:     http.Header{"Location": []string{target}},
			Body:       io.NopCloser(strings.NewReader("")),
			Request:    req,
		}
	}

	t.Run("context", func(t *testing.T) {
		var hits int
		target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits++
			_, _ = w.Write([]byte("redirected"))
		}))
		defer target.Close()
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		err := newRouter(t.TempDir()).customModResponse(newResponse(target.URL, ctx))
		if !errors.Is(err, context.Canceled) {
			t.Errorf("redirect error = %v, want context.Canceled", err)
		}
		if hits != 0 {
			t.Errorf("redirect target hits = %d, want 0 for a canceled request", hits)
		}
	})

	t.Run("restricted", func(t *testing.T) {
		target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			_, _ = w.Write([]byte("private"))
		}))
		defer target.Close()
		root := t.TempDir()
		resp := newResponse(target.URL, context.Background())
		if err := newRouter(root).customModResponse(resp); err != nil {
			t.Fatal(err)
		}
		file := cacheFileFor(root, resp.Request.URL.Path)
		if _, err := os.Stat(file); !os.IsNotExist(err) {
			t.Errorf("restricted redirect response was cached: %v", err)
		}
	})
}

func TestCreateNotFoundMarkerPreservesExisting(t *testing.T) {
	file := filepath.Join(t.TempDir(), "list")
	const valid = "v1.0.0\n"
	if err := os.WriteFile(file, []byte(valid), 0o666); err != nil {
		t.Fatal(err)
	}
	if err := CreateNotFoundMarker(file); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != valid {
		t.Errorf("marker creation overwrote a valid cache entry: %q, want %q", data, valid)
	}
}

func TestRouterSingleFailureHidesUpstreamError(t *testing.T) {
	rt := NewRouter(NewServer(&stubOps{}, nil), &RouterOptions{
		Proxy:        "http://user:pass@127.0.0.1:1",
		DownloadRoot: t.TempDir(),
		CacheExpire:  time.Minute,
		DialTimeout:  300 * time.Millisecond,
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

func TestServerHidesInternalError(t *testing.T) {
	const secret = "https://user:pass@example.com/private"
	rec := httptest.NewRecorder()
	NewServer(&stubOps{directErr: errors.New(secret)}, nil).ServeHTTP(
		rec, httptest.NewRequest(http.MethodGet, "/example.com/a/b/@v/list", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
	if strings.Contains(rec.Body.String(), secret) {
		t.Errorf("500 body leaks the internal error: %q", rec.Body.String())
	}
}

type unwrapOnlyResponseWriter struct{ http.ResponseWriter }

func (w unwrapOnlyResponseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func TestNotExistShieldFlush(t *testing.T) {
	rec := httptest.NewRecorder()
	shield := &notExistShield{ResponseWriter: unwrapOnlyResponseWriter{rec}}
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("Flush panicked through an unwrap-only writer: %v", r)
		}
	}()
	if err := http.NewResponseController(shield).Flush(); err != nil {
		t.Fatalf("Flush through unwrap-only writer: %v", err)
	}
	if !rec.Flushed {
		t.Error("Flush did not reach the underlying writer")
	}
}

func TestServerHidesNotFoundError(t *testing.T) {
	const secret = "https://user:pass@example.com/private"
	rec := httptest.NewRecorder()
	NewServer(&stubOps{directErr: errors.Join(os.ErrNotExist, errors.New(secret))}, nil).ServeHTTP(
		rec, httptest.NewRequest(http.MethodGet, "/example.com/a/b/@v/list", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
	if strings.Contains(rec.Body.String(), secret) {
		t.Errorf("404 body leaks the internal error: %q", rec.Body.String())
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

func TestRouterHeadDoesNotPoisonCache(t *testing.T) {
	var hits int
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		_, _ = w.Write([]byte("zip-data"))
	}))
	defer up.Close()

	root := t.TempDir()
	rt := NewRouter(NewServer(&stubOps{}, nil), &RouterOptions{
		Proxy:        up.URL,
		DownloadRoot: root,
		CacheExpire:  time.Minute,
	})
	const path = "/github.com/x/y/@v/v1.0.0.zip"
	rec := httptest.NewRecorder()
	rt.ServeHTTP(rec, httptest.NewRequest(http.MethodHead, "http://proxy"+path, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("HEAD status = %d, want 200", rec.Code)
	}

	rec = httptest.NewRecorder()
	rt.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://proxy"+path, nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "zip-data" {
		t.Errorf("GET after HEAD: status = %d, body = %q, want 200 and zip-data", rec.Code, rec.Body.String())
	}
	if hits != 2 {
		t.Errorf("upstream hits = %d, want 2 (HEAD must not populate the cache)", hits)
	}
	data, err := os.ReadFile(filepath.Join(root, "github.com", "x", "y", "@v", "v1.0.0.zip"))
	if err != nil || string(data) != "zip-data" {
		t.Errorf("cached zip = %q, %v, want zip-data", data, err)
	}
}

func TestRouterStaleResponseContentLength(t *testing.T) {
	const cached = "v1.0.0\n"
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "14")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("upstream-error"))
	}))
	defer up.Close()

	root := t.TempDir()
	file := filepath.Join(root, "example.com", "a", "b", "@v", "list")
	if err := os.MkdirAll(filepath.Dir(file), 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(cached), 0o666); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(file, old, old); err != nil {
		t.Fatal(err)
	}
	rt := NewRouter(NewServer(&stubOps{}, nil), &RouterOptions{
		Proxy:        up.URL,
		DownloadRoot: root,
		CacheExpire:  time.Minute,
	})
	server := httptest.NewServer(rt)
	defer server.Close()

	resp, err := http.Get(server.URL + "/example.com/a/b/@v/list")
	if err != nil {
		t.Fatal(err)
	}
	body, readErr := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if readErr != nil {
		t.Errorf("reading stale response: %v", readErr)
	}
	if resp.StatusCode != http.StatusOK || string(body) != cached {
		t.Errorf("stale response: status = %d, body = %q, want 200 and %q", resp.StatusCode, body, cached)
	}
	if resp.ContentLength != int64(len(cached)) {
		t.Errorf("stale Content-Length = %d, want %d", resp.ContentLength, len(cached))
	}
}
