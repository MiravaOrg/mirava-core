package backends_test

import (
	"context"
	"crypto/sha256"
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
	mavenRoot = "/repo/org/apache/commons/commons-lang3/"
	mavenMeta = mavenRoot + "maven-metadata.xml"
	mavenJar  = mavenRoot + "3.14.0/commons-lang3-3.14.0.jar"
	mavenXML  = "<metadata><groupId>org.apache.commons</groupId><artifactId>commons-lang3</artifactId>" +
		"<versioning><release>3.14.0</release><versions><version>3.14.0</version></versions></versioning></metadata>"
)

func TestMavenProber(t *testing.T) {
	if !mirava.TypeMaven.Implemented() {
		t.Fatal("Maven is not advertised")
	}
	p, err := mirava.New().Prober(mirava.TypeMaven)
	if err != nil || p == nil {
		t.Fatalf("Prober: %v", err)
	}
	body := "PK\x03\x04" + strings.Repeat("x", 65536)
	sum := fmt.Sprintf("%x", sha256.Sum256([]byte(body)))
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case mavenMeta:
			fmt.Fprint(w, mavenXML)
		case mavenJar:
			if r.Header.Get("Range") == "bytes=0-3" {
				w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-3/%d", len(body)))
				w.WriteHeader(http.StatusPartialContent)
				fmt.Fprint(w, body[:4])
				return
			}
			fmt.Fprint(w, body)
		case mavenJar + ".sha256":
			fmt.Fprintln(w, sum)
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()
	ctx := context.Background()
	base := ts.URL + "/repo/"
	q := mirava.PackageQuery{Name: "org.apache.commons:commons-lang3"}
	st, err := p.Status(ctx, base)
	if err != nil || !st.OK || st.WorkingPath != ts.URL+mavenMeta {
		t.Fatalf("status: %+v %v", st, err)
	}
	pkg, err := p.Package(ctx, base, q)
	if err != nil || !pkg.Found || pkg.Version != "3.14.0" || len(pkg.CheckedPaths) != 2 {
		t.Fatalf("package: %+v %v", pkg, err)
	}
	dl, err := p.Resolve(ctx, base, q)
	if err != nil || dl.URL != ts.URL+mavenJar || dl.SHA256 != sum || dl.Size != int64(len(body)) {
		t.Fatalf("resolve: %+v %v", dl, err)
	}
	v, err := p.Verify(ctx, base, q)
	if err != nil || !v.Verified || v.Version != "3.14.0" {
		t.Fatalf("verify: %+v %v", v, err)
	}
	speed, err := p.Speed(ctx, base, mirava.SpeedOptions{})
	if err != nil || !speed.OK || speed.Bytes != int64(len(body)) {
		t.Fatalf("speed: %+v %v", speed, err)
	}
}

func TestMavenExactVersion(t *testing.T) {
	ctx := context.Background()
	s := mirava.New().Maven
	q := mirava.PackageQuery{Name: "org.apache.commons:commons-lang3", Version: "3.14.0"}
	for _, tc := range []struct {
		code  int
		body  string
		found bool
		fails bool
	}{
		{200, "PK\x03\x04data", true, false},
		{200, "<html>login</html>", false, true},
		{404, "", false, false},
		{403, "", false, true},
		{503, "", false, true},
	} {
		t.Run(fmt.Sprintf("%d-%t", tc.code, tc.found), func(t *testing.T) {
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != mavenJar {
					t.Errorf("unexpected request: %s", r.URL.Path)
				}
				w.WriteHeader(tc.code)
				fmt.Fprint(w, tc.body)
			}))
			defer ts.Close()
			r, err := s.Package(ctx, ts.URL+"/repo", q)
			if r.Found != tc.found || (err != nil) != tc.fails || r.OK == tc.fails {
				t.Fatalf("package: %+v %v", r, err)
			}
			if tc.code == 404 {
				if _, err := s.Resolve(ctx, ts.URL+"/repo", q); !errors.Is(err, mirava.ErrNotFound) {
					t.Fatalf("missing JAR: %v", err)
				}
			}
		})
	}
}

func TestMavenIncompleteMirror(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == mavenMeta {
			fmt.Fprint(w, mavenXML)
			return
		}
		http.NotFound(w, r)
	}))
	defer ts.Close()
	s := mirava.New().Maven
	base := ts.URL + "/repo"
	q := mirava.PackageQuery{Name: "org.apache.commons:commons-lang3"}
	r, err := s.Package(context.Background(), base, q)
	if err != nil || r.Found || len(r.CheckedPaths) != 2 {
		t.Fatalf("missing JAR: %+v %v", r, err)
	}
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	if _, err := s.Package(ctx, base, q); !errors.Is(err, mirava.ErrTimeout) {
		t.Fatalf("timeout: %v", err)
	}
	for _, name := range []string{"bad", "a:../path", "a:b?x", "a..b:c", "a:b:c"} {
		if _, err := s.Package(context.Background(), base, mirava.PackageQuery{Name: name}); err == nil {
			t.Errorf("accepted %q", name)
		}
	}
}

func TestMavenMismatch(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Checksum-Sha256", strings.Repeat("0", 64))
		fmt.Fprint(w, "PK\x03\x04changed")
	}))
	defer ts.Close()
	q := mirava.PackageQuery{Name: "com.google.code.gson:gson", Version: "2.10.1"}
	v, err := mirava.New().Maven.Verify(context.Background(), ts.URL, q)
	if err != nil || v.Verified || !v.Mismatch {
		t.Fatalf("mismatch: %+v %v", v, err)
	}
}
