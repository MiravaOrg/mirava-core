package nuget

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/MiravaOrg/mirava-core/internal/core"
	"github.com/MiravaOrg/mirava-core/internal/httpx"
)

type artifact struct {
	version, filename, target string
	size                      int64
	header                    http.Header
	paths                     []string
}

// A version listing alone does not prove the mirror has synced the nupkg.
func (s *Service) probe(ctx context.Context, a *artifact) error {
	resp, err := s.get(ctx, a.target, true)
	if err != nil {
		return err
	}
	defer closeBody(resp)
	switch resp.StatusCode {
	case http.StatusOK:
		if resp.ContentLength > 0 {
			a.size = resp.ContentLength
		}
	case http.StatusPartialContent:
		total, ok := strings.CutPrefix(resp.Header.Get("Content-Range"), "bytes 0-3/")
		if !ok {
			return fmt.Errorf("%w: invalid NuGet range", core.ErrInvalidMirror)
		}
		if total != "*" {
			a.size, err = strconv.ParseInt(total, 10, 64)
			if err != nil || a.size < 4 {
				return fmt.Errorf("%w: invalid nupkg size", core.ErrInvalidMirror)
			}
		}
	default:
		return &core.StatusError{URL: a.target, StatusCode: resp.StatusCode}
	}
	var prefix [4]byte
	if _, err := io.ReadFull(resp.Body, prefix[:]); err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return probeError(err)
	}
	if string(prefix[:]) != "PK\x03\x04" {
		return fmt.Errorf("%w: expected nupkg ZIP header", core.ErrInvalidMirror)
	}
	a.header = resp.Header
	return nil
}

func (s *Service) lookup(ctx context.Context, mirror string, q core.PackageQuery) (a artifact, err error) {
	want, err := validate(q)
	if err != nil {
		return a, err
	}
	a.version = want
	base, _, err := s.discover(ctx, mirror)
	if err != nil {
		return a, err
	}
	id := strings.ToLower(q.Name)
	index, err := httpx.JoinURL(base, id, "index.json")
	if err != nil {
		return a, err
	}
	a.paths = []string{mirror, index}
	var list struct{ Versions []string }
	if _, err = s.readJSON(ctx, index, &list); err != nil {
		return a, err
	}
	v, err := selectVersion(list.Versions, want)
	if err != nil {
		return a, err
	}
	a.version, a.filename = v, id+"."+v+".nupkg"
	a.target, err = httpx.JoinURL(base, id, v, a.filename)
	if err != nil {
		return a, err
	}
	a.paths = append(a.paths, a.target)
	err = s.probe(ctx, &a)
	return a, err
}

// Package reports a missing version or archive as a successful negative lookup.
func (s *Service) Package(ctx context.Context, mirror string, q core.PackageQuery) (core.PackageResult, error) {
	start := time.Now()
	a, err := s.lookup(ctx, mirror, q)
	r := core.PackageResult{Name: q.Name, Version: a.version, CheckedPaths: a.paths}
	if err == nil {
		r.Found, r.FoundPath = true, a.target
	} else if errors.Is(err, core.ErrNotFound) {
		err = nil
	}
	finish(&r.Envelope, mirror, start, err == nil)
	return r, err
}

// The flat-container protocol does not require checksum sidecars. Use only
// digests published for this archive, never a checksum of the index itself.
func digest(h http.Header) (string, error) {
	var result string
	for _, field := range []struct{ name, prefix string }{
		{"X-Ms-Meta-Sha512", "sha512-"},
		{"X-Checksum-Sha512", "sha512:"},
		{"X-Checksum-Sha256", "sha256:"},
	} {
		values := h.Values(field.name)
		if len(values) == 0 {
			continue
		}
		algo, sum, ok := core.ParseDigest(field.prefix + strings.TrimSpace(values[0]))
		if len(values) != 1 || !ok {
			return "", fmt.Errorf("%w: invalid %s", core.ErrInvalidMirror, field.name)
		}
		value := algo + ":" + sum
		if result == "" {
			result = value
		} else if strings.HasPrefix(result, algo+":") && result != value {
			return "", fmt.Errorf("%w: conflicting NuGet digests", core.ErrInvalidMirror)
		}
	}
	return result, nil
}

// Resolve returns the selected nupkg and the strongest available digest.
func (s *Service) Resolve(ctx context.Context, mirror string, q core.PackageQuery) (r core.DownloadResult, err error) {
	start := time.Now()
	defer func() { finish(&r.Envelope, mirror, start, err == nil) }()
	a, err := s.lookup(ctx, mirror, q)
	if err != nil {
		return r, err
	}
	r.URL, r.Filename, r.Kind, r.Size = a.target, a.filename, "nupkg", a.size
	r.Digest, err = digest(a.header)
	if sum, ok := strings.CutPrefix(r.Digest, "sha256:"); ok {
		r.SHA256 = sum
	}
	return r, err
}

// Verify reports skipped when the server does not advertise a usable digest.
func (s *Service) Verify(ctx context.Context, mirror string, q core.PackageQuery) (core.VerifyResult, error) {
	dl, err := s.Resolve(ctx, mirror, q)
	if err != nil {
		return core.VerifyResult{Envelope: dl.Envelope, Name: q.Name, Version: q.Version}, err
	}
	r, err := core.VerifyDownload(ctx, s.client, dl, core.DefaultVerifyMaxBytes)
	r.Name = q.Name
	r.Version = strings.TrimSuffix(strings.TrimPrefix(dl.Filename, strings.ToLower(q.Name)+"."), ".nupkg")
	r.Latency = core.Duration(time.Since(dl.CheckedAt))
	return r, probeError(err)
}

// Speed samples a package or a test file relative to PackageBaseAddress.
func (s *Service) Speed(ctx context.Context, mirror string, o core.SpeedOptions) (r core.SpeedResult, err error) {
	start := time.Now()
	defer func() { finish(&r.Envelope, mirror, start, err == nil) }()
	var a artifact
	if o.TestFile != "" {
		if len(o.TestFile) > 2048 {
			return r, &core.ValidationError{Field: "test_file", Message: "path too long"}
		}
		for _, part := range strings.Split(o.TestFile, "/") {
			if !packageID.MatchString(part) {
				return r, &core.ValidationError{Field: "test_file", Message: "expected a relative path"}
			}
		}
		base, _, err := s.discover(ctx, mirror)
		if err != nil {
			return r, err
		}
		a.target, err = httpx.JoinURL(base, o.TestFile)
		if err != nil {
			return r, err
		}
	} else {
		q := core.PackageQuery{Name: "Newtonsoft.Json", Version: "13.0.3"}
		if o.Package != "" {
			q = core.PackageQuery{Name: o.Package}
		}
		a, err = s.lookup(ctx, mirror, q)
		if err != nil {
			return r, err
		}
	}
	if o.Duration <= 0 {
		o.Duration = 10 * time.Second
	}
	if o.MinBytes <= 0 {
		o.MinBytes = 32 << 10
	}
	opts := httpx.MeasureOptions{Duration: o.Duration, MinBytes: o.MinBytes}
	if o.OnProgress != nil {
		opts.OnProgress = func(p httpx.Progress) { o.OnProgress(core.Progress(p)) }
	}
	speed, n, elapsed, target, err := httpx.MeasureSpeed(ctx, s.client, a.target, opts)
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	if err != nil {
		return r, &core.SpeedError{URL: a.target, Bytes: n, Elapsed: elapsed, Err: probeError(err)}
	}
	r.SpeedMBps, r.Bytes, r.TestURL = speed, n, target
	r.DownloadedMB, r.DurationSec = float64(n)/(1<<20), elapsed.Seconds()
	r.Rating, r.ContentLength = core.SpeedRating(speed), a.size
	return r, nil
}
