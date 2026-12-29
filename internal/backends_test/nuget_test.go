package backends_test

import (
	"bytes"
	"context"
	"crypto/sha512"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	mirava "github.com/MiravaOrg/mirava-core"
)

const (
	nugetIndex = "/team/service.json"
	nugetBase  = "/custom/content/"
	nugetList  = nugetBase + "test.lib/index.json"
	nugetFile  = nugetBase + "test.lib/1.10.0/test.lib.1.10.0.nupkg"
)

func nugetFeed(t *testing.T, handler http.HandlerFunc) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == nugetIndex {
			fmt.Fprintf(w, `{"version":"3.0.0","resources":[{"@type":"PackageBaseAddress/3.0.0","@id":"http://%s%s"}]}`, r.Host, nugetBase)
			return
		}
		handler(w, r)
	}))
	t.Cleanup(server.Close)
	return server.URL + nugetIndex
}

func TestNuGetProbes(t *testing.T) {
	ctx := context.Background()
	body := append([]byte("PK\x03\x04"), bytes.Repeat([]byte("z"), 64<<10)...)
	sum := sha512.Sum512(body)
	feed := nugetFeed(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case nugetList:
			fmt.Fprint(w, `{"versions":["1.10.0","2.0.0-rc.1","1.9.0"]}`)
		case nugetFile, nugetBase + "test.lib/2.0.0-rc.1/test.lib.2.0.0-rc.1.nupkg":
			w.Header().Set("X-Ms-Meta-Sha512", base64.StdEncoding.EncodeToString(sum[:]))
			http.ServeContent(w, r, "test.nupkg", time.Time{}, bytes.NewReader(body))
		default:
			http.NotFound(w, r)
		}
	})
	m := mirava.New()
	p, err := m.Prober(mirava.TypeNuget)
	if err != nil || p != m.NuGet || !mirava.TypeNuget.Implemented() {
		t.Fatalf("NuGet registration: %v", err)
	}
	st, err := p.Status(ctx, feed)
	if err != nil || !st.OK || st.StatusCode != 200 || st.WorkingPath != feed || st.Type != mirava.TypeNuget {
		t.Fatalf("status: %+v %v", st, err)
	}
	q := mirava.PackageQuery{Name: "Test.Lib"}
	pkg, err := p.Package(ctx, feed, q)
	if err != nil || !pkg.OK || !pkg.Found || pkg.Version != "1.10.0" || len(pkg.CheckedPaths) != 3 {
		t.Fatalf("package: %+v %v", pkg, err)
	}
	dl, err := p.Resolve(ctx, feed, q)
	if err != nil || !dl.OK || dl.Size != int64(len(body)) || !strings.HasSuffix(dl.URL, nugetFile) || dl.Digest != fmt.Sprintf("sha512:%x", sum) {
		t.Fatalf("resolve: %+v %v", dl, err)
	}
	v, err := p.Verify(ctx, feed, q)
	if err != nil || !v.Verified || v.Version != "1.10.0" || !v.OK {
		t.Fatalf("verify: %+v %v", v, err)
	}
	for _, opts := range []mirava.SpeedOptions{
		{Package: q.Name},
		{TestFile: strings.TrimPrefix(nugetFile, nugetBase)},
	} {
		speed, err := p.Speed(ctx, feed, opts)
		if err != nil || !speed.OK || speed.Bytes != int64(len(body)) || speed.TestURL != dl.URL {
			t.Fatalf("speed: %+v %v", speed, err)
		}
	}
	q.Version = "02.0.0.0-RC.1+local"
	dl, err = p.Resolve(ctx, feed, q)
	if err != nil || dl.Filename != "test.lib.2.0.0-rc.1.nupkg" {
		t.Fatalf("prerelease: %+v %v", dl, err)
	}
}

func TestNuGetMissing(t *testing.T) {
	ctx := context.Background()
	s := mirava.New().NuGet
	feed := nugetFeed(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == nugetList {
			fmt.Fprint(w, `{"versions":["1.0.0"]}`)
			return
		}
		http.NotFound(w, r)
	})
	for _, q := range []mirava.PackageQuery{
		{Name: "Missing"},
		{Name: "Test.Lib", Version: "2.0"},
		{Name: "Test.Lib"},
	} {
		p, err := s.Package(ctx, feed, q)
		if err != nil || p.Found || !p.OK {
			t.Fatalf("missing: %+v %v", p, err)
		}
		dl, err := s.Resolve(ctx, feed, q)
		if !errors.Is(err, mirava.ErrNotFound) || dl.OK {
			t.Fatalf("missing download: %+v %v", dl, err)
		}
	}
	p, err := s.Package(ctx, feed+".missing", mirava.PackageQuery{Name: "Test.Lib"})
	if !errors.Is(err, mirava.ErrInvalidMirror) || p.OK {
		t.Fatalf("index 404: %+v %v", p, err)
	}
}

func TestNuGetChecksums(t *testing.T) {
	for _, mode := range []string{"none", "mismatch", "malformed", "conflict", "oversized"} {
		t.Run(mode, func(t *testing.T) {
			feed := nugetFeed(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == nugetList {
					fmt.Fprint(w, `{"versions":["1.10.0"]}`)
					return
				}
				switch mode {
				case "mismatch", "oversized":
					w.Header().Set("X-Checksum-Sha256", strings.Repeat("0", 64))
				case "malformed":
					w.Header().Set("X-Ms-Meta-Sha512", "bad")
				case "conflict":
					w.Header().Set("X-Ms-Meta-Sha512", base64.StdEncoding.EncodeToString(make([]byte, 64)))
					w.Header().Set("X-Checksum-Sha512", strings.Repeat("1", 128))
				}
				if mode == "oversized" {
					w.Header().Set("Content-Range", "bytes 0-3/10000000")
					w.WriteHeader(http.StatusPartialContent)
				}
				fmt.Fprint(w, "PK\x03\x04")
			})
			v, err := mirava.New().NuGet.Verify(context.Background(), feed, mirava.PackageQuery{Name: "Test.Lib"})
			if mode == "malformed" || mode == "conflict" {
				if !errors.Is(err, mirava.ErrInvalidMirror) || v.OK {
					t.Fatalf("bad header: %+v %v", v, err)
				}
				return
			}
			if err != nil || v.OK || v.Verified || v.Mismatch != (mode == "mismatch") || v.Message == "" {
				t.Fatalf("verify: %+v %v", v, err)
			}
		})
	}
}

func TestNuGetRejectsBadContent(t *testing.T) {
	s := mirava.New().NuGet
	for _, mode := range []string{"html", "null", "oversized", "unsafe", "archive", "range"} {
		t.Run(mode, func(t *testing.T) {
			feed := nugetFeed(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == nugetList {
					switch mode {
					case "html":
						fmt.Fprint(w, "<html>landing</html>")
					case "null":
						fmt.Fprint(w, `{"versions":null}`)
					case "oversized":
						fmt.Fprint(w, strings.Repeat(" ", (2<<20)+1))
					case "unsafe":
						fmt.Fprint(w, `{"versions":["../1.2"]}`)
					default:
						fmt.Fprint(w, `{"versions":["1.10.0"]}`)
					}
					return
				}
				if mode == "range" {
					w.Header().Set("Content-Range", "bytes 3-6/10")
					w.WriteHeader(http.StatusPartialContent)
					fmt.Fprint(w, "PK\x03\x04")
					return
				}
				fmt.Fprint(w, "<html>not a package</html>")
			})
			p, err := s.Package(context.Background(), feed, mirava.PackageQuery{Name: "Test.Lib"})
			if !errors.Is(err, mirava.ErrInvalidMirror) || p.Found || p.OK {
				t.Fatalf("bad content: %+v %v", p, err)
			}
		})
	}
}

func TestNuGetOriginAndValidation(t *testing.T) {
	ctx := context.Background()
	s := mirava.New().NuGet
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("unexpected cross-origin request")
	}))
	defer other.Close()
	index := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/redirect":
			http.Redirect(w, r, other.URL, http.StatusFound)
		case "/v2":
			fmt.Fprintf(w, `{"version":"2.0.0","resources":[{"@type":"PackageBaseAddress/3.0.0","@id":"http://%s/"}]}`, r.Host)
		default:
			fmt.Fprintf(w, `{"version":"3.0.0","resources":[{"@type":"PackageBaseAddress/3.0.0","@id":"%s"}]}`, other.URL)
		}
	}))
	defer index.Close()
	for _, target := range []string{index.URL, index.URL + "/redirect", index.URL + "/v2", index.URL + "?key=secret", "file:///feed"} {
		if st, err := s.Status(ctx, target); err == nil || st.OK || strings.Contains(st.Mirror, "secret") {
			t.Fatalf("invalid feed: %+v %v", st, err)
		}
	}
	for _, q := range []mirava.PackageQuery{{Name: "../lib"}, {Name: "lib", Version: "1.*"}, {Name: "x?y"}} {
		var validation *mirava.ValidationError
		if _, err := s.Package(ctx, index.URL, q); !errors.As(err, &validation) {
			t.Fatalf("invalid query: %v", err)
		}
	}
	var validation *mirava.ValidationError
	if _, err := s.Speed(ctx, index.URL, mirava.SpeedOptions{TestFile: "../file"}); !errors.As(err, &validation) {
		t.Fatalf("unsafe test path: %v", err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := s.Status(canceled, index.URL); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation: %v", err)
	}
}
