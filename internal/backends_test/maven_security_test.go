package backends_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	mirava "github.com/MiravaOrg/mirava-core"
)

func TestMavenSecurityInvalidRoots(t *testing.T) {
	s := mirava.New().Maven
	for _, root := range []string{
		"file:///fixture", "https:///invalid", "https://user:fixture-secret@mirror.invalid/",
		"https://mirror.invalid/path?key=fixture-secret", "https://mirror.invalid/#fixture-secret",
	} {
		r, err := s.Status(context.Background(), root)
		if !errors.Is(err, mirava.ErrInvalidMirror) || r.OK || r.Mirror != "" {
			t.Fatal("invalid mirror accepted or echoed")
		}
		b, marshalErr := json.Marshal(r)
		if marshalErr != nil || strings.Contains(string(b)+err.Error(), "fixture-secret") {
			t.Fatal("failed to redact invalid mirror")
		}
	}
}

func TestMavenSecurityLocalInputs(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("invalid input reached HTTP")
	}))
	defer ts.Close()
	s := mirava.New().Maven
	ctx := context.Background()
	for _, version := range []string{"a/b", "1?query", strings.Repeat("a", 129), "1-SNAPSHOT"} {
		q := mirava.PackageQuery{Name: "a:b", Version: version}
		if _, err := s.Package(ctx, ts.URL, q); err == nil {
			t.Error("invalid or unsupported version accepted")
		}
	}
	for _, path := range []string{"/absolute", "../outside", "dir//file", strings.Repeat("a", 2049)} {
		if _, err := s.Speed(ctx, ts.URL, mirava.SpeedOptions{TestFile: path}); err == nil {
			t.Error("invalid file path accepted")
		}
	}
}

func TestMavenSecurityRedirect(t *testing.T) {
	var hits atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		fmt.Fprint(w, mavenXML)
	}))
	defer other.Close()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/local/") {
			http.Redirect(w, r, "/ok", http.StatusFound)
			return
		}
		if r.URL.Path == "/ok" {
			fmt.Fprint(w, mavenXML)
			return
		}
		http.Redirect(w, r, other.URL, http.StatusFound)
	}))
	defer ts.Close()
	client := &http.Client{}
	s := mirava.New(mirava.WithHTTPClient(client)).Maven
	ctx := context.Background()
	if r, err := s.Status(ctx, ts.URL); err == nil || r.OK || hits.Load() != 0 {
		t.Fatal("followed a different origin")
	}
	if r, err := s.Status(ctx, ts.URL+"/local"); err != nil || !r.OK {
		t.Fatalf("same-origin redirect failed: %v", err)
	}
	if client.CheckRedirect != nil || client.Timeout != 0 {
		t.Fatal("caller-owned client mutated")
	}
}

func TestMavenSecurityMetadata(t *testing.T) {
	for name, body := range map[string]string{
		"oversize":   mavenXML + strings.Repeat(" ", 2<<20),
		"wrong-id":   strings.ReplaceAll(mavenXML, "commons-lang3", "other"),
		"unlisted":   strings.Replace(mavenXML, "<release>3.14.0", "<release>4", 1),
		"incomplete": "<metadata>",
		"bad-value":  strings.ReplaceAll(mavenXML, "3.14.0", "a/b"),
	} {
		t.Run(name, func(t *testing.T) {
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprint(w, body)
			}))
			defer ts.Close()
			r, err := mirava.New().Maven.Status(context.Background(), ts.URL)
			if !errors.Is(err, mirava.ErrInvalidMirror) || r.OK {
				t.Fatalf("unexpected status: %+v %v", r, err)
			}
		})
	}
}

func TestMavenSecurityDigest(t *testing.T) {
	for _, mode := range []string{"strong-sidecar", "invalid", "ambiguous", "missing", "oversize"} {
		t.Run(mode, func(t *testing.T) {
			sum := strings.Repeat("a", 64)
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, ".jar") {
					switch mode {
					case "invalid":
						w.Header().Set("X-Checksum-Sha256", "invalid")
					case "ambiguous":
						w.Header().Add("X-Checksum-Sha256", sum)
						w.Header().Add("X-Checksum-Sha256", strings.Repeat("b", 64))
					case "strong-sidecar":
						w.Header().Set("X-Checksum-Sha1", strings.Repeat("a", 40))
					}
					fmt.Fprint(w, "PK\x03\x04fixture")
					return
				}
				if strings.HasSuffix(r.URL.Path, ".sha256") {
					if mode == "strong-sidecar" {
						fmt.Fprint(w, sum)
						return
					}
					if mode == "oversize" {
						fmt.Fprint(w, sum+strings.Repeat(" ", 4097))
						return
					}
				}
				http.NotFound(w, r)
			}))
			defer ts.Close()
			q := mirava.PackageQuery{Name: "a:b", Version: "1"}
			s := mirava.New().Maven
			ctx := context.Background()
			if mode == "missing" {
				v, err := s.Verify(ctx, ts.URL, q)
				if err != nil || v.Verified || v.Mismatch || v.OK {
					t.Fatal("missing digest must be skipped")
				}
				return
			}
			r, err := s.Resolve(ctx, ts.URL, q)
			if mode == "strong-sidecar" {
				if err != nil || r.SHA256 != sum || r.Digest != "sha256:"+sum {
					t.Fatalf("expected stronger checksum: %+v %v", r, err)
				}
			} else if err == nil || r.OK {
				t.Fatal("invalid checksum accepted")
			}
		})
	}
}
