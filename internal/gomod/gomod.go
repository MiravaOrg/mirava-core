// Package gomod implements the Go module proxy (GOPROXY protocol) backend.
package gomod

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/MiravaOrg/mirava-core/internal/core"
	"github.com/MiravaOrg/mirava-core/internal/httpx"
)

// Detail is gomod's PackageResult.Detail payload.
type Detail struct {
	Versions []string `json:"versions,omitempty"`
	Info     *ModInfo `json:"info,omitempty"`
}

func (Detail) detailType() core.MirrorType { return core.TypeGo }

// ModInfo mirrors the GOPROXY .info document.
type ModInfo struct {
	Version string    `json:"Version"`
	Time    time.Time `json:"Time"`
}

// DefaultSpeedDuration bounds a speed-test download.
const DefaultSpeedDuration = 10 * time.Second

// Service implements core.Prober for GOPROXY-style mirrors.
type Service struct {
	cfg core.Config
}

// New builds a gomod Service.
func New(cfg core.Config) *Service { return &Service{cfg: cfg} }

func (s *Service) envelope(mirror string) core.Envelope {
	return core.Envelope{Type: core.TypeGo, Mirror: mirror, CheckedAt: time.Now().UTC()}
}

func (s *Service) client() *http.Client { return s.cfg.Client() }

// Status probes @v/list of a well-known module.
func (s *Service) Status(ctx context.Context, mirror string) (core.StatusResult, error) {
	res := core.StatusResult{Envelope: s.envelope(mirror), TestedPaths: []string{}}
	candidates := []string{"github.com/gorilla/mux/@v/list", "golang.org/x/mod/@v/list"}
	for _, rel := range candidates {
		u, err := httpx.JoinURL(mirror, rel)
		if err != nil {
			continue
		}
		res.TestedPaths = append(res.TestedPaths, u)
		req, rerr := httpx.NewRequest(ctx, http.MethodGet, u)
		if rerr != nil {
			continue
		}
		start := time.Now()
		resp, derr := s.client().Do(req)
		if derr != nil {
			if ctx.Err() != nil {
				return res, core.AsError(ctx.Err())
			}
			continue
		}
		if resp.StatusCode != http.StatusOK {
			_, _ = httpx.ReadAll(resp)
			continue
		}
		// Content validation: an @v/list response is plain text (one
		// version per line), never HTML. SPA catch-all fronts answer every
		// path with HTML 200 — reject those.
		body, berr := httpx.ReadAll(resp)
		if berr != nil || looksLikeHTML(body) {
			continue
		}
		res.OK = true
		res.WorkingPath = u
		res.StatusCode = resp.StatusCode
		res.Envelope.Latency = core.Duration(time.Since(start))
		res.Message = "Mirror is healthy and responding"
		return res, nil
	}
	res.Message = "Mirror not responding or not a valid Go module proxy"
	return res, &core.RequestError{URL: mirror, Err: core.ErrInvalidMirror}
}

// looksLikeHTML reports whether b starts like an HTML document.
func looksLikeHTML(b []byte) bool {
	b = bytes.TrimSpace(b)
	if len(b) == 0 {
		return false
	}
	head := string(bytes.ToLower(b[:min(len(b), 256)]))
	return strings.HasPrefix(head, "<!doctype html") || strings.HasPrefix(head, "<html") ||
		strings.Contains(head, "<head") || strings.Contains(head, "<body")
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// Speed measures throughput by downloading a module .zip (e.g.
// golang.org/x/mod's latest zip, a few hundred KB).
func (s *Service) Speed(ctx context.Context, mirror string, o core.SpeedOptions) (core.SpeedResult, error) {
	res := core.SpeedResult{Envelope: s.envelope(mirror)}

	rel := o.TestFile
	if rel == "" {
		// Discover latest version of a small module and download its zip.
		const probe = "golang.org/x/mod"
		listURL, jerr := httpx.JoinURL(mirror, probe, "@v", "list")
		if jerr != nil {
			return res, &core.ValidationError{Field: "mirror", Message: jerr.Error()}
		}
		req, rerr := httpx.NewRequest(ctx, http.MethodGet, listURL)
		if rerr != nil {
			return res, &core.RequestError{URL: listURL, Err: rerr}
		}
		resp, derr := s.client().Do(req)
		if derr != nil {
			return res, &core.RequestError{URL: listURL, Err: derr}
		}
		body, berr := httpx.ReadAll(resp)
		_ = resp.Body.Close()
		if berr != nil {
			return res, &core.RequestError{URL: listURL, Err: berr}
		}
		if resp.StatusCode != http.StatusOK {
			return res, &core.StatusError{URL: listURL, StatusCode: resp.StatusCode}
		}
		versions := moduleVersions(string(body))
		if len(versions) == 0 {
			return res, &core.RequestError{URL: listURL, Err: core.ErrNotFound}
		}
		sort.Strings(versions)
		latest := versions[len(versions)-1]
		rel = probe + "/@v/" + latest + ".zip"
	}

	u, err := httpx.JoinURL(mirror, rel)
	if err != nil {
		return res, &core.ValidationError{Field: "mirror", Message: err.Error()}
	}
	res.TestURL = u

	duration := o.Duration
	if duration <= 0 {
		duration = DefaultSpeedDuration
	}
	mbps, bytes, elapsed, _, mErr := httpx.MeasureSpeed(ctx, s.client(), u, httpx.MeasureOptions{
		Duration:   duration,
		MinBytes:   o.MinBytes,
		OnProgress: nil,
	})
	res.Bytes = bytes
	res.DownloadedMB = float64(bytes) / 1024 / 1024
	res.DurationSec = elapsed.Seconds()
	res.Envelope.Latency = core.Duration(elapsed)
	if mErr != nil {
		res.Envelope.OK = false
		return res, &core.SpeedError{URL: u, Bytes: bytes, Elapsed: elapsed, Err: mErr}
	}
	res.SpeedMBps = mbps
	res.Rating = core.SpeedRating(mbps)
	res.Envelope.OK = true
	return res, nil
}

// Package lists versions and resolves the latest via @v/list + @v/latest.info.
func (s *Service) Package(ctx context.Context, mirror string, q core.PackageQuery) (core.PackageResult, error) {
	res := core.PackageResult{Envelope: s.envelope(mirror), Name: q.Name}
	module := strings.TrimSpace(q.Name)
	if module == "" {
		return res, &core.ValidationError{Field: "name", Message: "module path is required"}
	}

	listURL, err := httpx.JoinURL(mirror, module, "@v", "list")
	if err != nil {
		return res, &core.ValidationError{Field: "mirror", Message: err.Error()}
	}
	req, rerr := httpx.NewRequest(ctx, http.MethodGet, listURL)
	if rerr != nil {
		return res, &core.RequestError{URL: listURL, Err: rerr}
	}
	resp, derr := s.client().Do(req)
	if derr != nil {
		if ctx.Err() != nil {
			return res, core.AsError(ctx.Err())
		}
		return res, &core.RequestError{URL: listURL, Err: derr}
	}
	body, berr := httpx.ReadAll(resp)
	_ = resp.Body.Close()
	if berr != nil {
		return res, &core.RequestError{URL: listURL, Err: berr}
	}
	if resp.StatusCode == http.StatusNotFound {
		return res, nil // Found == false.
	}
	if resp.StatusCode != http.StatusOK {
		return res, &core.StatusError{URL: listURL, StatusCode: resp.StatusCode}
	}
	// @v/list is plain text, one version per line. SPA catch-all fronts
	// answer 200 with HTML; treating those lines as versions reported
	// missing modules as found.
	if looksLikeHTML(body) {
		return res, nil // Found == false.
	}

	versions := moduleVersions(string(body))
	if len(versions) == 0 {
		return res, nil
	}
	sort.Strings(versions)

	latest := versions[len(versions)-1]
	if q.Version != "" {
		found := false
		for _, v := range versions {
			if v == q.Version {
				found = true
				break
			}
		}
		if !found {
			return res, nil
		}
		latest = q.Version
	}

	// Fetch .info for the chosen version (best-effort).
	var info *ModInfo
	infoURL, jerr := httpx.JoinURL(mirror, module, "@v", latest+".info")
	if jerr == nil {
		if iResp, derr2 := s.client().Get(infoURL); derr2 == nil {
			if iBody, berr2 := httpx.ReadAll(iResp); berr2 == nil && iResp.StatusCode == http.StatusOK {
				var mi ModInfo
				if json.Unmarshal(iBody, &mi) == nil {
					info = &mi
				}
			} else {
				_ = iResp.Body.Close()
			}
		}
	}

	res.Found = true
	res.Version = latest
	res.FoundPath = listURL
	res.Detail = Detail{Versions: versions, Info: info}
	return res, nil
}

// Resolve returns the direct .zip (or .mod with Options) URL.
func (s *Service) Resolve(ctx context.Context, mirror string, q core.PackageQuery) (core.DownloadResult, error) {
	res := core.DownloadResult{Envelope: s.envelope(mirror), Kind: "archive"}
	module := strings.TrimSpace(q.Name)
	if module == "" {
		return res, &core.ValidationError{Field: "name", Message: "module path is required"}
	}

	version := q.Version
	if version == "" {
		pr, err := s.Package(ctx, mirror, q)
		if err != nil {
			return res, err
		}
		if !pr.Found {
			return res, fmt.Errorf("%w: module %q", core.ErrNotFound, module)
		}
		version = pr.Version
	}

	kind := "archive"
	ext := ".zip"
	if opts, ok := q.Options.(*ResolveOptions); ok && opts != nil && opts.File == "mod" {
		kind = "mod"
		ext = ".mod"
	}

	u, err := httpx.JoinURL(mirror, module, "@v", version+ext)
	if err != nil {
		return res, &core.ValidationError{Field: "mirror", Message: err.Error()}
	}
	res.URL = u
	res.Kind = kind
	res.Filename = version + ext
	res.Envelope.OK = true
	return res, nil
}

// ResolveOptions selects which GOPROXY artifact Resolve returns.
type ResolveOptions struct {
	// File is "zip" (default) or "mod".
	File string
}

func nonEmptyLines(s string) []string {
	var out []string
	for _, l := range strings.Split(strings.TrimSpace(s), "\n") {
		if l = strings.TrimSpace(l); l != "" {
			out = append(out, l)
		}
	}
	return out
}

// moduleVersions keeps GOPROXY @v/list lines that look like module versions
// and drops HTML or other non-version text.
func moduleVersions(s string) []string {
	var out []string
	for _, l := range nonEmptyLines(s) {
		if looksLikeModuleVersion(l) {
			out = append(out, l)
		}
	}
	return out
}

func looksLikeModuleVersion(s string) bool {
	if s == "" || strings.ContainsAny(s, "<> \t") {
		return false
	}
	// Accept v1.2.3, 1.2.3, and pseudo-versions; reject markup leftovers.
	i := 0
	if s[0] == 'v' || s[0] == 'V' {
		i = 1
	}
	return i < len(s) && s[i] >= '0' && s[i] <= '9'
}

// DefaultSumDB is the checksum database Verify asks for the published hash.
const DefaultSumDB = "https://sum.golang.org"

// Verify downloads the module zip from the proxy, computes its go.sum "h1:"
// hash, and compares it with the hash the Go checksum database records for
// that module version. The zip is fetched from the mirror under test; the
// expected hash comes from the sumdb, never from the mirror.
func (s *Service) Verify(ctx context.Context, mirror string, q core.PackageQuery) (core.VerifyResult, error) {
	res := core.VerifyResult{Envelope: s.envelope(mirror), Name: q.Name, Version: q.Version, Algorithm: core.AlgoH1}
	zipQ := core.PackageQuery{Name: q.Name, Version: q.Version}
	dl, err := s.Resolve(ctx, mirror, zipQ)
	if err != nil {
		return res, err
	}
	res.URL = dl.URL
	res.Version = strings.TrimSuffix(dl.Filename, ".zip")

	started := time.Now()
	body, tooLarge, err := core.Fetch(ctx, s.client(), dl, core.DefaultVerifyMaxBytes)
	res.Envelope.Latency = core.Duration(time.Since(started))
	if err != nil {
		return res, err
	}
	if tooLarge {
		res.Message = "module zip is larger than the verification limit; skipped"
		return res, nil
	}
	res.Bytes = int64(len(body))
	actual, err := hash1(body)
	if err != nil {
		return res, &core.ParseError{URL: dl.URL, Kind: "zip", Err: err}
	}
	res.Actual = actual

	expected, err := s.sumdbHash(ctx, q.Name, res.Version)
	if err != nil {
		res.Message = "could not read the expected hash from the checksum database: " + err.Error()
		return res, nil
	}
	res.Expected = expected
	if actual == expected {
		res.Verified = true
		res.Envelope.OK = true
		return res, nil
	}
	res.Mismatch = true
	res.Message = "h1 mismatch: the mirror serves a module zip that differs from the checksum database"
	return res, nil
}

// sumdbHash looks module@version up in the checksum database and returns the
// recorded zip hash (the line without a /go.mod suffix).
func (s *Service) sumdbHash(ctx context.Context, module, version string) (string, error) {
	u := DefaultSumDB + "/lookup/" + escapeModule(module) + "@" + version
	req, err := httpx.NewRequest(ctx, http.MethodGet, u)
	if err != nil {
		return "", err
	}
	resp, err := s.client().Do(req)
	if err != nil {
		return "", err
	}
	body, err := httpx.ReadAll(resp)
	_ = resp.Body.Close()
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("HTTP %d from %s", resp.StatusCode, u)
	}
	prefix := module + " " + version + " "
	for _, line := range strings.Split(string(body), "\n") {
		if strings.HasPrefix(line, prefix) {
			return strings.TrimSpace(strings.TrimPrefix(line, prefix)), nil
		}
	}
	return "", fmt.Errorf("no record for %s@%s", module, version)
}

// escapeModule applies the module proxy case encoding: an upper-case letter
// becomes "!" plus the lower-case letter.
func escapeModule(path string) string {
	var b strings.Builder
	for _, r := range path {
		if r >= 'A' && r <= 'Z' {
			b.WriteByte('!')
			b.WriteRune(r + ('a' - 'A'))
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}
