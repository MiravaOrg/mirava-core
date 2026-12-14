package docker

import (
	"net/http"
	"testing"
)

func TestSplitImageRef(t *testing.T) {
	image, tag := splitImageRef("nginx:latest", "")
	if image != "nginx" || tag != "latest" {
		t.Fatalf("image %q tag %q", image, tag)
	}
	image, tag = splitImageRef("library/nginx:1.27", "latest")
	if image != "library/nginx" || tag != "latest" {
		t.Fatalf("explicit version image %q tag %q", image, tag)
	}
	image, tag = splitImageRef("nginx", "1.27")
	if image != "nginx" || tag != "1.27" {
		t.Fatalf("version field image %q tag %q", image, tag)
	}
}

func TestJoinV2DoesNotRepeat(t *testing.T) {
	got, err := joinV2("https://mirror.example/v2", "library/nginx", "tags", "list")
	if err != nil {
		t.Fatal(err)
	}
	if got != "https://mirror.example/v2/library/nginx/tags/list" {
		t.Fatal(got)
	}
	got, err = joinV2("https://mirror.example", "library/nginx", "manifests", "latest")
	if err != nil {
		t.Fatal(err)
	}
	if got != "https://mirror.example/v2/library/nginx/manifests/latest" {
		t.Fatal(got)
	}
}

func TestRepositoryScope(t *testing.T) {
	got := repositoryScope("https://registry-1.docker.io/v2/library/alpine/manifests/3.20")
	if got != "repository:library/alpine:pull" {
		t.Fatal(got)
	}
}

func TestTokenURLFillsMissingScope(t *testing.T) {
	got, ok := tokenURL(
		"https://docker.m.daocloud.io/v2/library/alpine/manifests/3.20",
		http.StatusUnauthorized,
		`Bearer realm="https://docker.m.daocloud.io/auth/token",service="docker.m.daocloud.io"`,
	)
	if !ok || got != "https://docker.m.daocloud.io/auth/token?service=docker.m.daocloud.io&scope=repository:library/alpine:pull" {
		t.Fatal(ok, got)
	}
}

func TestTokenURLDockerHubForbidden(t *testing.T) {
	got, ok := tokenURL(
		"https://registry-1.docker.io/v2/library/alpine/manifests/3.20",
		http.StatusForbidden,
		"",
	)
	if !ok || got != "https://auth.docker.io/token?service=registry.docker.io&scope=repository:library/alpine:pull" {
		t.Fatal(ok, got)
	}
}
