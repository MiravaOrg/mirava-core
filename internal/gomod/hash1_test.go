package gomod

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"testing"
)

func TestHash1MatchesGoSum(t *testing.T) {
	// A one-file zip, hashed here by hand in the format of golang.org/x/mod/sumdb/dirhash.
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, _ := zw.Create("example.com/m@v1.0.0/a.txt")
	_, _ = w.Write([]byte("hello\n"))
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	got, err := hash1(buf.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	file := sha256.Sum256([]byte("hello\n"))
	list := hex.EncodeToString(file[:]) + "  example.com/m@v1.0.0/a.txt\n"
	sum := sha256.Sum256([]byte(list))
	if want := "h1:" + base64.StdEncoding.EncodeToString(sum[:]); got != want {
		t.Fatalf("hash %q, want %q", got, want)
	}
}

func TestEscapeModule(t *testing.T) {
	if got := escapeModule("github.com/Azure/go-autorest"); got != "github.com/!azure/go-autorest" {
		t.Fatal(got)
	}
}
