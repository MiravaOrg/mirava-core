package gomod

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"sort"
	"strings"
)

// maxUnpacked bounds the unpacked size of a module zip being hashed.
const maxUnpacked = 64 << 20

// hash1 returns the go.sum "h1:" hash of a module zip: the SHA-256 of the
// sorted "<sha256 of file>  <name>\n" lines of its files.
func hash1(zipBytes []byte) (string, error) {
	r, err := zip.NewReader(bytes.NewReader(zipBytes), int64(len(zipBytes)))
	if err != nil {
		return "", err
	}
	type entry struct{ name, sum string }
	var files []entry
	var total uint64
	for _, f := range r.File {
		if f.FileInfo().IsDir() {
			continue
		}
		total += f.UncompressedSize64
		if total > maxUnpacked {
			return "", fmt.Errorf("module zip unpacks to more than %d bytes", maxUnpacked)
		}
		rc, err := f.Open()
		if err != nil {
			return "", err
		}
		h := sha256.New()
		_, copyErr := io.Copy(h, io.LimitReader(rc, maxUnpacked+1))
		_ = rc.Close()
		if copyErr != nil {
			return "", copyErr
		}
		files = append(files, entry{f.Name, hex.EncodeToString(h.Sum(nil))})
	}
	sort.Slice(files, func(i, j int) bool { return files[i].name < files[j].name })
	var b strings.Builder
	for _, f := range files {
		b.WriteString(f.sum + "  " + f.name + "\n")
	}
	sum := sha256.Sum256([]byte(b.String()))
	return "h1:" + base64.StdEncoding.EncodeToString(sum[:]), nil
}
