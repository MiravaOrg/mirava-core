package nuget

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/MiravaOrg/mirava-core/internal/core"
)

var (
	packageID = regexp.MustCompile(`^[A-Za-z0-9_]+([.-][A-Za-z0-9_]+)*$`)
	exact     = regexp.MustCompile(`^([0-9]+(\.[0-9]+){0,3})(-[A-Za-z0-9-]+(\.[A-Za-z0-9-]+)*)?(\+[A-Za-z0-9-]+(\.[A-Za-z0-9-]+)*)?$`)
)

type version struct {
	numbers [4]int
	suffix  string
}

// Flat-container paths omit build metadata, leading zeros and a zero revision.
func parseVersion(raw string) (version, bool) {
	var v version
	if len(raw) > 256 {
		return v, false
	}
	match := exact.FindStringSubmatch(raw)
	if match == nil {
		return v, false
	}
	for i, part := range strings.Split(match[1], ".") {
		n, err := strconv.ParseUint(part, 10, 31)
		if err != nil {
			return v, false
		}
		v.numbers[i] = int(n)
	}
	v.suffix = strings.ToLower(match[3])
	return v, true
}

func (v version) String() string {
	n := v.numbers
	base := fmt.Sprintf("%d.%d.%d", n[0], n[1], n[2])
	if n[3] != 0 {
		base += "." + strconv.Itoa(n[3])
	}
	return base + v.suffix
}

// The index can be unsorted and includes unlisted releases. Compare stable
// versions numerically, allowing prereleases only for an explicit request.
func selectVersion(versions []string, want string) (string, error) {
	if versions == nil {
		return "", fmt.Errorf("%w: missing NuGet versions array", core.ErrInvalidMirror)
	}
	var best version
	found := false
	for _, raw := range versions {
		v, ok := parseVersion(raw)
		if !ok || raw != v.String() {
			return "", fmt.Errorf("%w: invalid flat-container version", core.ErrInvalidMirror)
		}
		if want != "" {
			if raw == want {
				found = true
			}
		} else if v.suffix == "" && (!found || slices.Compare(v.numbers[:], best.numbers[:]) > 0) {
			best, found = v, true
		}
	}
	if !found {
		return "", fmt.Errorf("%w: no matching NuGet version", core.ErrNotFound)
	}
	if want != "" {
		return want, nil
	}
	return best.String(), nil
}

func validate(q core.PackageQuery) (string, error) {
	if q.Options != nil {
		return "", fmt.Errorf("NuGet options: %w", core.ErrNotImplemented)
	}
	if len(q.Name) > 100 || !packageID.MatchString(q.Name) {
		return "", &core.ValidationError{Field: "name", Message: "expected a NuGet package ID"}
	}
	if q.Version == "" {
		return "", nil
	}
	v, ok := parseVersion(q.Version)
	if !ok {
		return "", &core.ValidationError{Field: "version", Message: "expected an exact NuGet version"}
	}
	return v.String(), nil
}
