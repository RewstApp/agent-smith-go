package version

import (
	"debug/buildinfo"
	"errors"
	"strings"
)

// versionSymbol is the linker symbol the build scripts stamp the release tag
// into (scripts/build.ps1, scripts/build_integration_test.ps1).
const versionSymbol = "github.com/RewstApp/agent-smith-go/internal/version.Version="

// OfExecutable reads the version another agent binary was stamped with from
// the build information Go records in every executable (sc-132989): the
// -ldflags the build passed, which carry -X ...version.Version=<tag>. The
// --update helper names the copy of the binary it replaces this way, since
// that binary is not running and the agent that launched the helper may be
// a release that passes no version to it. A binary built without the stamp
// (go run, a plain go build) is an error.
func OfExecutable(path string) (string, error) {
	info, err := buildinfo.ReadFile(path)
	if err != nil {
		return "", err
	}
	for _, s := range info.Settings {
		if s.Key != "-ldflags" {
			continue
		}
		if v := stampedVersion(s.Value); v != "" {
			return v, nil
		}
	}
	return "", errors.New("the executable carries no version stamp")
}

// stampedVersion extracts the tag from an -ldflags value, or "".
func stampedVersion(ldflags string) string {
	_, rest, found := strings.Cut(ldflags, versionSymbol)
	if !found {
		return ""
	}
	end := strings.IndexAny(rest, " \t'\"")
	if end >= 0 {
		rest = rest[:end]
	}
	return strings.TrimSpace(rest)
}
