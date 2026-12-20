// Package maven probes release JARs in Maven 2 repositories.
package maven

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/MiravaOrg/mirava-core/internal/core"
	"github.com/MiravaOrg/mirava-core/internal/httpx"
)

const sample = "org.apache.commons:commons-lang3"

// Service probes a Maven repository using the caller's HTTP settings.
type Service struct {
	client *http.Client
}

var _ core.Prober = (*Service)(nil)

// New creates a Maven service.
func New(cfg core.Config) *Service {
	src := cfg.Client()
	timeout := src.Timeout
	if timeout <= 0 || timeout > httpx.DefaultTimeout {
		timeout = httpx.DefaultTimeout
	}
	// Do not mutate the shared client or forward a session cookie jar.
	client := &http.Client{Transport: src.Transport, Timeout: timeout}
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) == 0 || len(via) >= 5 {
			return http.ErrUseLastResponse
		}
		root := via[0].URL
		if req.URL.Scheme != root.Scheme || !strings.EqualFold(req.URL.Host, root.Host) ||
			req.URL.User != nil || req.URL.RawQuery != "" || req.URL.Fragment != "" {
			return http.ErrUseLastResponse
		}
		if src.CheckRedirect != nil {
			return src.CheckRedirect(req, via)
		}
		return nil
	}
	return &Service{client: client}
}

var segment = regexp.MustCompile("^[A-Za-z0-9_][A-Za-z0-9_.+-]*$")

type coordinate struct {
	group, artifact, version string
}

func parse(q core.PackageQuery) (coordinate, error) {
	g, a, _ := strings.Cut(q.Name, ":")
	c := coordinate{g, a, q.Version}
	if len(q.Name) > 512 || len(q.Version) > 128 || !segment.MatchString(a) || strings.HasSuffix(g, ".") || strings.Contains(g, "..") || !segment.MatchString(g) {
		return c, &core.ValidationError{Field: "name", Message: "expected groupId:artifactId"}
	}
	if q.Options != nil {
		return c, fmt.Errorf("Maven options: %w", core.ErrNotImplemented)
	}
	if c.version != "" && !segment.MatchString(c.version) {
		return c, &core.ValidationError{Field: "version", Message: "expected an exact release version"}
	}
	if strings.HasSuffix(strings.ToUpper(c.version), "-SNAPSHOT") {
		return c, fmt.Errorf("Maven snapshots: %w", core.ErrNotImplemented)
	}
	return c, nil
}

func (c coordinate) file() string {
	return c.artifact + "-" + c.version + ".jar"
}

func (c coordinate) path() string {
	return strings.ReplaceAll(c.group, ".", "/") + "/" + c.artifact
}

func validBase(base string) bool {
	u, err := url.Parse(strings.TrimSpace(base))
	return err == nil && len(base) <= 4096 && (u.Scheme == "https" || u.Scheme == "http") &&
		u.Hostname() != "" && u.User == nil && u.RawQuery == "" && !u.ForceQuery && u.Fragment == ""
}

func join(base string, parts ...string) (string, error) {
	if !validBase(base) {
		return "", core.ErrInvalidMirror
	}
	target, err := httpx.JoinURL(base, parts...)
	if err != nil {
		return "", fmt.Errorf("%w: %v", core.ErrInvalidMirror, err)
	}
	return target, nil
}

func finish(e *core.Envelope, base string, start time.Time, ok bool) {
	if !validBase(base) {
		base = ""
	}
	*e = core.Envelope{
		Type: core.TypeMaven, Mirror: base, CheckedAt: start,
		Latency: core.Duration(time.Since(start)), OK: ok,
	}
}

func (s *Service) get(ctx context.Context, target string, partial bool) (*http.Response, error) {
	req, err := httpx.NewRequest(ctx, http.MethodGet, target)
	if err != nil {
		return nil, &core.RequestError{URL: target, Err: err}
	}
	if partial {
		req.Header.Set("Range", "bytes=0-3")
		req.Header.Set("Accept-Encoding", "identity")
	}
	resp, err := httpx.Do(ctx, s.client, req)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			err = fmt.Errorf("%w: %w", core.ErrTimeout, err)
		} else if !errors.Is(err, context.Canceled) {
			err = fmt.Errorf("%w: %w", core.ErrUnreachable, err)
		}
		return nil, &core.RequestError{URL: target, Err: core.AsError(err)}
	}
	return resp, nil
}

// A mirror may ignore Range or send an arbitrarily large error page.
func closeBody(resp *http.Response) {
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()
}

func readSmall(ctx context.Context, resp *http.Response, limit int64) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		return nil, core.AsError(err)
	}
	if int64(len(b)) > limit {
		return nil, fmt.Errorf("%w: oversized response", core.ErrInvalidMirror)
	}
	return b, nil
}

type metadata struct {
	XMLName  xml.Name `xml:"metadata"`
	Group    string   `xml:"groupId"`
	Artifact string   `xml:"artifactId"`
	Release  string   `xml:"versioning>release"`
	Versions []string `xml:"versioning>versions>version"`
}

func (s *Service) release(ctx context.Context, target string, c coordinate) (string, int, error) {
	resp, err := s.get(ctx, target, false)
	if err != nil {
		return "", 0, err
	}
	defer closeBody(resp)
	code := resp.StatusCode
	if code != http.StatusOK {
		return "", code, &core.StatusError{URL: target, StatusCode: code}
	}
	b, err := readSmall(ctx, resp, 2<<20)
	if err != nil {
		return "", code, err
	}
	var m metadata
	if err := xml.Unmarshal(b, &m); err != nil {
		return "", code, &core.ParseError{URL: target, Kind: "Maven XML", Err: fmt.Errorf("%w: %v", core.ErrInvalidMirror, err)}
	}
	v := strings.TrimSpace(m.Release)
	if strings.TrimSpace(m.Group) != c.group || strings.TrimSpace(m.Artifact) != c.artifact ||
		len(v) > 128 || !segment.MatchString(v) || strings.HasSuffix(strings.ToUpper(v), "-SNAPSHOT") {
		return "", code, fmt.Errorf("%w: mismatched coordinates or missing release", core.ErrInvalidMirror)
	}
	for _, listed := range m.Versions {
		if strings.TrimSpace(listed) == v {
			return v, code, nil
		}
	}
	return "", code, fmt.Errorf("%w: release not listed", core.ErrInvalidMirror)
}

// Status checks the metadata of a known Maven Central artifact.
func (s *Service) Status(ctx context.Context, base string) (r core.StatusResult, err error) {
	start := time.Now()
	defer func() { finish(&r.Envelope, base, start, err == nil) }()
	c, _ := parse(core.PackageQuery{Name: sample})
	target, err := join(base, c.path(), "maven-metadata.xml")
	if err != nil {
		return r, err
	}
	r.TestedPaths = []string{target}
	_, r.StatusCode, err = s.release(ctx, target, c)
	if err != nil {
		return r, err
	}
	r.WorkingPath = target
	return r, nil
}
