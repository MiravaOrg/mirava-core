package core

import (
	"context"
	"crypto/sha1" //nolint:gosec // test of SHA-1 digests
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestParseDigest(t *testing.T) {
	body := []byte("x")
	s1 := sha1.Sum(body) //nolint:gosec
	s256 := sha256.Sum256(body)
	s512 := sha512.Sum512(body)
	cases := map[string]struct{ algo, hex string }{
		hex.EncodeToString(s1[:]):                              {AlgoSHA1, hex.EncodeToString(s1[:])},
		hex.EncodeToString(s256[:]):                            {AlgoSHA256, hex.EncodeToString(s256[:])},
		"sha256:" + hex.EncodeToString(s256[:]):                {AlgoSHA256, hex.EncodeToString(s256[:])},
		"sha512-" + base64.StdEncoding.EncodeToString(s512[:]): {AlgoSHA512, hex.EncodeToString(s512[:])},
		" SHA256:" + hex.EncodeToString(s256[:]) + " ":         {AlgoSHA256, hex.EncodeToString(s256[:])},
	}
	for in, want := range cases {
		algo, h, ok := ParseDigest(in)
		if !ok || algo != want.algo || h != want.hex {
			t.Errorf("ParseDigest(%q) = %q %q %v", in, algo, h, ok)
		}
	}
	for _, bad := range []string{"", "abc", "sha256:zz", "md5:00", "sha512-!!!"} {
		if _, _, ok := ParseDigest(bad); ok {
			t.Errorf("ParseDigest(%q) should fail", bad)
		}
	}
}

func TestVerifyDownload(t *testing.T) {
	body := []byte("package bytes")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/missing" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("X-Token") != "t" && r.URL.Path == "/auth" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = w.Write(body)
	}))
	defer srv.Close()
	sum := sha256.Sum256(body)
	good := hex.EncodeToString(sum[:])
	s512 := sha512.Sum512(body)
	run := func(dl DownloadResult, max int64) (VerifyResult, error) {
		return VerifyDownload(context.Background(), nil, dl, max)
	}

	if r, err := run(DownloadResult{URL: srv.URL, SHA256: good}, 0); err != nil || !r.Verified || r.Mismatch || r.Algorithm != AlgoSHA256 {
		t.Errorf("sha256 match: %+v %v", r, err)
	}
	// Digest wins over the SHA256 field (npm: sha1 in SHA256, sha512 in Digest).
	if r, err := run(DownloadResult{URL: srv.URL, SHA256: "0000000000000000000000000000000000000000", Digest: "sha512:" + hex.EncodeToString(s512[:])}, 0); err != nil || !r.Verified || r.Algorithm != AlgoSHA512 {
		t.Errorf("digest precedence: %+v %v", r, err)
	}
	if r, err := run(DownloadResult{URL: srv.URL, SHA256: hex.EncodeToString(make([]byte, 32))}, 0); err != nil || r.Verified || !r.Mismatch || r.Message == "" {
		t.Errorf("mismatch: %+v %v", r, err)
	}
	if r, err := run(DownloadResult{URL: srv.URL}, 0); err != nil || r.Verified || r.Mismatch || r.Message == "" {
		t.Errorf("no digest: %+v %v", r, err)
	}
	if r, err := run(DownloadResult{URL: srv.URL, SHA256: good}, 4); err != nil || r.Verified || r.Mismatch || r.Message == "" {
		t.Errorf("too large: %+v %v", r, err)
	}
	if _, err := run(DownloadResult{URL: srv.URL + "/missing", SHA256: good}, 0); err == nil {
		t.Errorf("a failed download is an error")
	}
	if r, err := run(DownloadResult{URL: srv.URL + "/auth", SHA256: good, Headers: map[string]string{"X-Token": "t"}}, 0); err != nil || !r.Verified {
		t.Errorf("headers are sent: %+v %v", r, err)
	}
}
