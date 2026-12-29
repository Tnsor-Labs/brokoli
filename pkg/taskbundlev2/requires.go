package taskbundlev2

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// versionBound is one end of a range such as ">=3.11,<3.14".
type versionBound struct {
	below   bool // "<", and not ">="
	version []int
}

var (
	versionBoundRE = regexp.MustCompile(`^(>=|<)\s*(\d{1,9}(?:\.\d{1,9})*)$`)
	versionRE      = regexp.MustCompile(`\d{1,9}(?:\.\d{1,9})*`)
)

// parseRequires reads the range of a payload. Only ">=" and "<" are known: they
// can say every range, and "<=3.12" or "==3.12" would leave out 3.12.1.
func parseRequires(requires string) ([]versionBound, error) {
	if strings.TrimSpace(requires) == "" {
		return nil, nil
	}
	var bounds []versionBound
	for part := range strings.SplitSeq(requires, ",") {
		m := versionBoundRE.FindStringSubmatch(strings.TrimSpace(part))
		if m == nil {
			return nil, fmt.Errorf("requires %q is not a range of versions such as \">=3.11,<3.14\"", requires)
		}
		bounds = append(bounds, versionBound{below: m[1] == "<", version: parseVersion(m[2])})
	}
	return bounds, nil
}

// parseVersion reads a version that one of the patterns above has matched.
// Zeros at its end do not count, so that 3.11 is 3.11.0.
func parseVersion(text string) []int {
	var version []int
	for part := range strings.SplitSeq(text, ".") {
		n, _ := strconv.Atoi(part)
		version = append(version, n)
	}
	for len(version) > 0 && version[len(version)-1] == 0 {
		version = version[:len(version)-1]
	}
	return version
}

// VersionIn returns the version in what a runtime reports of itself, such as
// "3.12.3" in "Python 3.12.3", or "".
func VersionIn(reported string) string { return versionRE.FindString(reported) }

// CheckVersion returns an error if the payload does not run on a runtime that
// reports itself as reported, such as "Python 3.12.3".
func (p *Payload) CheckVersion(reported string) error {
	bounds, err := parseRequires(p.Requires)
	if err != nil || len(bounds) == 0 {
		return err
	}
	found := VersionIn(reported)
	if found == "" {
		return fmt.Errorf("requires %s %s, and the runtime here does not say its version: %q", p.Runtime, p.Requires, reported)
	}
	version := parseVersion(found)
	for _, bound := range bounds {
		if (slices.Compare(version, bound.version) < 0) != bound.below {
			return fmt.Errorf("requires %s %s, and this machine has %s", p.Runtime, p.Requires, found)
		}
	}
	return nil
}
