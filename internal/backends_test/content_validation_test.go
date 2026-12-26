package backends_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/MiravaOrg/mirava-core/internal/core"
	"github.com/MiravaOrg/mirava-core/internal/gomod"
	"github.com/MiravaOrg/mirava-core/internal/pacman"
	"github.com/MiravaOrg/mirava-core/internal/pypi"
)

// catchAllHTML is the MirrorProxy landing page served for every path on
// hosts such as mirror.miravaorg.ir: HTTP 200, text/html, no package data.
const catchAllHTML = `<!DOCTYPE html>
<html>
<head>
<title>MirrorProxy</title>
</head>
<body>
<div id="root"></div>
</body>
</html>`

func catchAllServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(catchAllHTML))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func probeCfg() core.Config {
	return core.Config{HTTPClient: &http.Client{Timeout: 3 * time.Second}}
}

func TestPacmanStatusRejectsCatchAllHTML(t *testing.T) {
	srv := catchAllServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	res, err := pacman.New(probeCfg()).Status(ctx, srv.URL)
	if err == nil && res.OK {
		t.Fatalf("pacman Status accepted catch-all HTML: %+v", res)
	}
}

func TestPacmanStatusAcceptsRepoListing(t *testing.T) {
	listing := `<html><head><title>Index of /core/os/x86_64</title></head><body>` +
		`<a href="core.db">core.db</a>` +
		`<a href="curl-8.11.1-1-x86_64.pkg.tar.zst">curl-8.11.1-1-x86_64.pkg.tar.zst</a>` +
		`</body></html>`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(listing))
	}))
	t.Cleanup(srv.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	res, err := pacman.New(probeCfg()).Status(ctx, srv.URL)
	if err != nil || !res.OK {
		t.Fatalf("pacman Status rejected a real repo listing: %+v err=%v", res, err)
	}
}

func TestPypiPackageRejectsCatchAllHTML(t *testing.T) {
	srv := catchAllServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	res, err := pypi.New(probeCfg()).Package(ctx, srv.URL, core.PackageQuery{Name: "mirava-does-not-exist-xyz"})
	if err != nil {
		t.Fatalf("pypi Package catch-all returned error %v; missing package must be Found=false", err)
	}
	if res.Found {
		t.Fatalf("pypi Package accepted catch-all HTML as found: %+v", res)
	}
	if res.Version == "unknown" {
		t.Fatalf("pypi Package reported version unknown for catch-all HTML: %+v", res)
	}
}

func TestPypiPackageAcceptsSimpleIndex(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/simple/requests") {
			body := `<a href="../../packages/requests-2.31.0-py3-none-any.whl#sha256=deadbeef">requests-2.31.0</a>`
			_, _ = w.Write([]byte(body))
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	res, err := pypi.New(probeCfg()).Package(ctx, srv.URL, core.PackageQuery{Name: "requests"})
	if err != nil || !res.Found || res.Version != "2.31.0" {
		t.Fatalf("pypi Package rejected a real simple index: %+v err=%v", res, err)
	}
}

func TestGomodPackageRejectsCatchAllHTML(t *testing.T) {
	srv := catchAllServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	res, err := gomod.New(probeCfg()).Package(ctx, srv.URL, core.PackageQuery{Name: "example.com/mirava/does-not-exist"})
	if err != nil {
		t.Fatalf("gomod Package catch-all returned error %v; missing module must be Found=false", err)
	}
	if res.Found {
		t.Fatalf("gomod Package accepted catch-all HTML as found: %+v", res)
	}
	if strings.Contains(res.Version, "<title>") {
		t.Fatalf("gomod Package treated HTML title as a version: %+v", res)
	}
}

func TestGomodPackageAcceptsVersionList(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "@v/list"):
			_, _ = w.Write([]byte("v0.16.0\nv0.17.0\n"))
		case strings.HasSuffix(r.URL.Path, "@v/v0.17.0.info"):
			_ = json.NewEncoder(w).Encode(map[string]string{"Version": "v0.17.0", "Time": "2024-01-01T00:00:00Z"})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	res, err := gomod.New(probeCfg()).Package(ctx, srv.URL, core.PackageQuery{Name: "golang.org/x/mod"})
	if err != nil || !res.Found || res.Version != "v0.17.0" {
		t.Fatalf("gomod Package rejected a real @v/list: %+v err=%v", res, err)
	}
}
