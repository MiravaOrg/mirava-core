package core

import (
	"context"
	"crypto/sha1" //nolint:gosec // npm and composer publish SHA-1 digests; used only to compare, never to sign
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"hash"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/MiravaOrg/mirava-core/internal/httpx"
)

// DefaultVerifyMaxBytes is the largest file Verify downloads. Bigger
// artifacts are reported as skipped instead of pulled in full.
const DefaultVerifyMaxBytes int64 = 8 << 20

// Digest algorithms reported in VerifyResult.Algorithm.
const (
	AlgoSHA1   = "sha1"
	AlgoSHA256 = "sha256"
	AlgoSHA512 = "sha512"
	AlgoH1     = "h1" // Go module zip hash, as recorded in go.sum
)

// VerifyResult reports whether the bytes a mirror serves match the digest
// that ecosystem publishes for them.
//
// Verified is true only when a digest was published and matched. Mismatch is
// true when one was published and the bytes differ. When neither is true the
// check was skipped and Message says why (no digest, file too large, ...).
type VerifyResult struct {
	Envelope
	Name      string `json:"name"`
	Version   string `json:"version,omitempty"`
	URL       string `json:"url,omitempty"`
	Algorithm string `json:"algorithm,omitempty"`
	Expected  string `json:"expected,omitempty"`
	Actual    string `json:"actual,omitempty"`
	Bytes     int64  `json:"bytes,omitempty"`
	Verified  bool   `json:"verified"`
	Mismatch  bool   `json:"mismatch,omitempty"`
	Message   string `json:"message,omitempty"`
}

// ParseDigest normalizes a published digest to an algorithm and lower-case
// hex. It accepts "sha256:<hex>", subresource-integrity "sha512-<base64>"
// and bare hex, whose length picks the algorithm (40, 64 or 128 digits).
func ParseDigest(s string) (algo, hexSum string, ok bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", "", false
	}
	if i := strings.IndexAny(s, ":-"); i > 0 {
		prefix := strings.ToLower(s[:i])
		if prefix == AlgoSHA1 || prefix == AlgoSHA256 || prefix == AlgoSHA512 {
			value := s[i+1:]
			if s[i] == '-' { // SRI: base64
				raw, err := base64.StdEncoding.DecodeString(value)
				if err != nil {
					return "", "", false
				}
				value = hex.EncodeToString(raw)
			}
			return checkHex(prefix, strings.ToLower(value))
		}
	}
	h := strings.ToLower(s)
	switch len(h) {
	case 40:
		return checkHex(AlgoSHA1, h)
	case 64:
		return checkHex(AlgoSHA256, h)
	case 128:
		return checkHex(AlgoSHA512, h)
	}
	return "", "", false
}

func checkHex(algo, h string) (string, string, bool) {
	want := map[string]int{AlgoSHA1: 40, AlgoSHA256: 64, AlgoSHA512: 128}[algo]
	if len(h) != want {
		return "", "", false
	}
	if _, err := hex.DecodeString(h); err != nil {
		return "", "", false
	}
	return algo, h, true
}

func newHash(algo string) hash.Hash {
	switch algo {
	case AlgoSHA1:
		return sha1.New() //nolint:gosec // see import
	case AlgoSHA512:
		return sha512.New()
	default:
		return sha256.New()
	}
}

// Fetch downloads the file a DownloadResult points at, applying its headers,
// and returns at most max bytes. tooLarge is true when the file is bigger.
func Fetch(ctx context.Context, client *http.Client, dl DownloadResult, max int64) (body []byte, tooLarge bool, err error) {
	if max <= 0 {
		max = DefaultVerifyMaxBytes
	}
	if dl.Size > max {
		return nil, true, nil
	}
	req, err := httpx.NewRequest(ctx, http.MethodGet, dl.URL)
	if err != nil {
		return nil, false, &RequestError{URL: dl.URL, Err: err}
	}
	for k, v := range dl.Headers {
		req.Header.Set(k, v)
	}
	resp, err := httpx.ClientOr(client).Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, false, ctx.Err()
		}
		return nil, false, &RequestError{URL: dl.URL, Err: err}
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, false, &StatusError{URL: dl.URL, StatusCode: resp.StatusCode}
	}
	body, err = io.ReadAll(io.LimitReader(resp.Body, max+1))
	if err != nil {
		return nil, false, &RequestError{URL: dl.URL, Err: err}
	}
	if int64(len(body)) > max {
		return nil, true, nil
	}
	return body, false, nil
}

// VerifyDownload downloads the file of dl and compares it with the digest
// dl carries (Digest, else SHA256). A download failure is an error; a missing
// digest or an oversized file is a skipped result, not an error.
func VerifyDownload(ctx context.Context, client *http.Client, dl DownloadResult, max int64) (VerifyResult, error) {
	res := VerifyResult{Envelope: dl.Envelope, Name: dl.Filename, URL: dl.URL}
	res.Envelope.OK = false

	published := dl.Digest
	if published == "" {
		published = dl.SHA256
	}
	algo, want, ok := ParseDigest(published)
	if !ok {
		res.Message = "the mirror's metadata publishes no usable digest for this file"
		return res, nil
	}
	res.Algorithm, res.Expected = algo, want

	started := time.Now()
	body, tooLarge, err := Fetch(ctx, client, dl, max)
	res.Envelope.Latency = Duration(time.Since(started))
	if err != nil {
		return res, err
	}
	if tooLarge {
		res.Message = "file is larger than the verification limit; skipped"
		return res, nil
	}
	h := newHash(algo)
	_, _ = h.Write(body)
	res.Bytes = int64(len(body))
	res.Actual = hex.EncodeToString(h.Sum(nil))
	if res.Actual == want {
		res.Verified = true
		res.Envelope.OK = true
		return res, nil
	}
	res.Mismatch = true
	res.Message = fmt.Sprintf("%s mismatch: the mirror serves different bytes than it publishes", algo)
	return res, nil
}

// VerifyResolved is the shared Verify implementation of the ecosystems whose
// metadata publishes a digest: it resolves the package to a download, then
// verifies that download.
func VerifyResolved(
	ctx context.Context,
	client *http.Client,
	resolve func(context.Context, string, PackageQuery) (DownloadResult, error),
	mirror string,
	q PackageQuery,
) (VerifyResult, error) {
	dl, err := resolve(ctx, mirror, q)
	if err != nil {
		return VerifyResult{Envelope: dl.Envelope, Name: q.Name}, err
	}
	res, err := VerifyDownload(ctx, client, dl, DefaultVerifyMaxBytes)
	res.Name = q.Name
	res.Version = q.Version
	return res, err
}
