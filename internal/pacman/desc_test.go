package pacman

import "testing"

func TestParseDesc(t *testing.T) {
	desc := "%FILENAME%\ncurl-8.5.0-1-x86_64.pkg.tar.zst\n\n%NAME%\ncurl\n\n%CSIZE%\n123456\n\n%SHA256SUM%\nabc123\n\n%DEPENDS%\na\nb\n"
	f := parseDesc(desc)
	if f["FILENAME"] != "curl-8.5.0-1-x86_64.pkg.tar.zst" || f["SHA256SUM"] != "abc123" || f["CSIZE"] != "123456" || f["DEPENDS"] != "a" {
		t.Fatalf("%v", f)
	}
}
