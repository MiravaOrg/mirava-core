// Package nuget probes NuGet V3 feeds with a same-origin flat container.
package nuget

import (
	"context"
	"encoding/json"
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

// Service discovers package content from a trusted service index URL.
type Service struct {
	client *http.Client
}

var _ core.Prober = (*Service)(nil)

// New preserves the caller's transport without sharing a cookie jar.
func New(cfg core.Config) *Service {
	src := cfg.Client()
	client := &http.Client{Transport: src.Transport, Timeout: src.Timeout}
	if client.Timeout <= 0 || client.Timeout > httpx.DefaultTimeout {
		client.Timeout = httpx.DefaultTimeout
	}
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) == 0 || len(via) >= 5 || !sameOrigin(via[0].URL, req.URL) {
			return http.ErrUseLastResponse
		}
		if src.CheckRedirect != nil {
			return src.CheckRedirect(req, via)
		}
		return nil
	}
	return &Service{client: client}
}

func valid(u *url.URL) bool {
	return u != nil && (u.Scheme == "https" || u.Scheme == "http") &&
		u.Hostname() != "" && u.User == nil && u.RawQuery == "" &&
		!u.ForceQuery && u.Fragment == "" && len(u.String()) <= 4096
}

func sameOrigin(root, target *url.URL) bool {
	return valid(target) && root.Scheme == target.Scheme && strings.EqualFold(root.Host, target.Host)
}

func finish(e *core.Envelope, mirror string, start time.Time, ok bool) {
	if u, err := url.Parse(mirror); err != nil || !valid(u) {
		mirror = ""
	}
	*e = core.Envelope{
		Type: core.TypeNuget, Mirror: mirror, CheckedAt: start,
		Latency: core.Duration(time.Since(start)), OK: ok,
	}
}

func probeError(err error) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("%w: %w", core.ErrTimeout, core.AsError(err))
	}
	return core.AsError(err)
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
		if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			err = fmt.Errorf("%w: %w", core.ErrUnreachable, err)
		}
		return nil, &core.RequestError{URL: target, Err: probeError(err)}
	}
	return resp, nil
}

func closeBody(resp *http.Response) {
	// Mirrors can ignore Range or serve an unbounded error page.
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()
}

func (s *Service) readJSON(ctx context.Context, target string, dst any) (int, error) {
	resp, err := s.get(ctx, target, false)
	if err != nil {
		return 0, err
	}
	defer closeBody(resp)
	code := resp.StatusCode
	if code != http.StatusOK {
		return code, &core.StatusError{URL: target, StatusCode: code}
	}
	const limit = 2 << 20
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return code, probeError(err)
	}
	if len(body) > limit {
		return code, fmt.Errorf("%w: oversized NuGet metadata", core.ErrInvalidMirror)
	}
	if err := json.Unmarshal(body, dst); err != nil {
		return code, &core.ParseError{URL: target, Kind: "NuGet JSON", Err: fmt.Errorf("%w: %v", core.ErrInvalidMirror, err)}
	}
	return code, nil
}

var schema = regexp.MustCompile(`^3\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-beta\.1)?$`)

// Never guess /v3-flatcontainer/ or follow a feed-provided URL to another host.
func (s *Service) discover(ctx context.Context, mirror string) (string, int, error) {
	root, err := url.Parse(mirror)
	if err != nil || !valid(root) {
		return "", 0, core.ErrInvalidMirror
	}
	var index struct {
		Version   string
		Resources []struct {
			ID   string `json:"@id"`
			Type string `json:"@type"`
		}
	}
	code, err := s.readJSON(ctx, mirror, &index)
	if code == http.StatusNotFound {
		return "", code, fmt.Errorf("%w: service index not found", core.ErrInvalidMirror)
	}
	if err != nil {
		return "", code, err
	}
	if !schema.MatchString(index.Version) {
		return "", code, fmt.Errorf("%w: expected NuGet V3 service index", core.ErrInvalidMirror)
	}
	for _, resource := range index.Resources {
		if resource.Type != "PackageBaseAddress/3.0.0" {
			continue
		}
		u, err := url.Parse(resource.ID)
		if err == nil && sameOrigin(root, u) {
			return u.String(), code, nil
		}
	}
	return "", code, fmt.Errorf("%w: no same-origin NuGet PackageBaseAddress/3.0.0", core.ErrInvalidMirror)
}

// Status validates the index without assuming a particular package is hosted.
func (s *Service) Status(ctx context.Context, mirror string) (r core.StatusResult, err error) {
	start := time.Now()
	defer func() { finish(&r.Envelope, mirror, start, err == nil) }()
	_, r.StatusCode, err = s.discover(ctx, mirror)
	if u, e := url.Parse(mirror); e == nil && valid(u) {
		r.TestedPaths = []string{mirror}
	}
	if err == nil {
		r.WorkingPath = mirror
	}
	return r, err
}
