package maven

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
	coordinate
	target string
	size   int64
	header http.Header
	paths  []string
}

// probe reads a ZIP local-header signature, not just HTTP headers. This is
// a lightweight availability check, not a full validation of the archive.
func (s *Service) probe(ctx context.Context, a *artifact) error {
	resp, err := s.get(ctx, a.target, true)
	if err != nil {
		return err
	}
	defer closeBody(resp)
	switch resp.StatusCode {
	case http.StatusOK:
		a.size = resp.ContentLength
	case http.StatusPartialContent:
		total, ok := strings.CutPrefix(resp.Header.Get("Content-Range"), "bytes 0-3/")
		if !ok {
			return fmt.Errorf("%w: incorrect Content-Range", core.ErrInvalidMirror)
		}
		if total != "*" {
			a.size, err = strconv.ParseInt(total, 10, 64)
			if err != nil || a.size < 4 {
				return fmt.Errorf("%w: invalid archive size", core.ErrInvalidMirror)
			}
		}
	default:
		return &core.StatusError{URL: a.target, StatusCode: resp.StatusCode}
	}
	var prefix [4]byte
	_, err = io.ReadFull(resp.Body, prefix[:])
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return core.AsError(err)
	}
	if string(prefix[:]) != "PK\x03\x04" {
		return fmt.Errorf("%w: expected a JAR at %s", core.ErrInvalidMirror, a.target)
	}
	a.header = resp.Header
	return nil
}

func (s *Service) lookup(ctx context.Context, base string, q core.PackageQuery) (a artifact, err error) {
	a.coordinate, err = parse(q)
	if err != nil {
		return a, err
	}
	if a.version == "" {
		meta, err := join(base, a.path(), "maven-metadata.xml")
		if err != nil {
			return a, err
		}
		a.paths = append(a.paths, meta)
		a.version, _, err = s.release(ctx, meta, a.coordinate)
		if err != nil {
			return a, err
		}
	}
	a.target, err = join(base, a.path(), a.version, a.file())
	if err != nil {
		return a, err
	}
	a.paths = append(a.paths, a.target)
	err = s.probe(ctx, &a)
	return a, err
}

// Package looks for the primary JAR, even when the metadata lists a version.
func (s *Service) Package(ctx context.Context, base string, q core.PackageQuery) (core.PackageResult, error) {
	start := time.Now()
	a, err := s.lookup(ctx, base, q)
	r := core.PackageResult{Name: q.Name, Version: a.version, CheckedPaths: a.paths}
	if err == nil {
		r.Found, r.FoundPath = true, a.target
	} else if errors.Is(err, core.ErrNotFound) {
		err = nil
	}
	finish(&r.Envelope, base, start, err == nil)
	return r, err
}

func (s *Service) digest(ctx context.Context, a artifact) (string, error) {
	for _, algo := range []string{"sha512", "sha256", "sha1"} {
		values := a.header.Values("X-Checksum-" + algo)
		if len(values) > 0 {
			if len(values) == 1 {
				value := strings.TrimSpace(values[0])
				if name, sum, ok := core.ParseDigest(algo + ":" + value); ok && name == algo {
					return name + ":" + sum, nil
				}
			}
			return "", fmt.Errorf("%w: invalid or ambiguous %s header", core.ErrInvalidMirror, algo)
		}
		// A strong header is sufficient without another network round trip.
		if algo == "sha512" && len(a.header.Values("X-Checksum-sha256")) > 0 {
			continue
		}
		target := a.target + "." + algo
		resp, err := s.get(ctx, target, false)
		if err != nil {
			return "", err
		}
		if resp.StatusCode != http.StatusOK {
			closeBody(resp)
			if resp.StatusCode == http.StatusNotFound {
				continue
			}
			return "", &core.StatusError{URL: target, StatusCode: resp.StatusCode}
		}
		b, err := readSmall(ctx, resp, 4096)
		closeBody(resp)
		if err != nil {
			return "", err
		}
		fields := strings.Fields(string(b))
		if len(fields) > 0 {
			if name, sum, ok := core.ParseDigest(algo + ":" + fields[0]); ok && name == algo {
				return name + ":" + sum, nil
			}
		}
		return "", fmt.Errorf("%w: invalid %s checksum", core.ErrInvalidMirror, algo)
	}
	return "", nil
}

// Resolve returns the repository URL and any published digest.
func (s *Service) Resolve(ctx context.Context, base string, q core.PackageQuery) (r core.DownloadResult, err error) {
	start := time.Now()
	defer func() { finish(&r.Envelope, base, start, err == nil) }()
	a, err := s.lookup(ctx, base, q)
	if err != nil {
		return r, err
	}
	r.URL, r.Filename, r.Kind = a.target, a.file(), "jar"
	if a.size > 0 {
		r.Size = a.size
	}
	r.Digest, err = s.digest(ctx, a)
	if sum, ok := strings.CutPrefix(r.Digest, "sha256:"); ok {
		r.SHA256 = sum
	}
	return r, err
}

// Verify compares the downloaded JAR with the repository's checksum.
func (s *Service) Verify(ctx context.Context, base string, q core.PackageQuery) (core.VerifyResult, error) {
	dl, err := s.Resolve(ctx, base, q)
	if err != nil {
		return core.VerifyResult{Envelope: dl.Envelope, Name: q.Name, Version: q.Version}, err
	}
	r, err := core.VerifyDownload(ctx, s.client, dl, core.DefaultVerifyMaxBytes)
	r.Name = q.Name
	_, id, _ := strings.Cut(q.Name, ":")
	r.Version = strings.TrimSuffix(strings.TrimPrefix(dl.Filename, id+"-"), ".jar")
	return r, core.AsError(err)
}

// Speed samples the default JAR, a selected package or a relative test file.
func (s *Service) Speed(ctx context.Context, base string, o core.SpeedOptions) (r core.SpeedResult, err error) {
	start := time.Now()
	defer func() { finish(&r.Envelope, base, start, err == nil) }()
	var a artifact
	if len(o.TestFile) > 2048 {
		return r, &core.ValidationError{Field: "test_file", Message: "path too long"}
	}
	if o.TestFile != "" {
		for _, part := range strings.Split(o.TestFile, "/") {
			if !segment.MatchString(part) {
				return r, &core.ValidationError{Field: "test_file", Message: "expected a relative path"}
			}
		}
		a.target, err = join(base, o.TestFile)
	} else {
		q := core.PackageQuery{Name: sample, Version: "3.14.0"}
		if o.Package != "" {
			q = core.PackageQuery{Name: o.Package}
		}
		a, err = s.lookup(ctx, base, q)
	}
	if err != nil {
		return r, err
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
		return r, &core.SpeedError{URL: a.target, Bytes: n, Elapsed: elapsed, Err: core.AsError(err)}
	}
	r.SpeedMBps, r.Bytes, r.TestURL = speed, n, target
	r.DownloadedMB, r.DurationSec = float64(n)/(1<<20), elapsed.Seconds()
	r.Rating, r.ContentLength = core.SpeedRating(speed), a.size
	return r, nil
}
