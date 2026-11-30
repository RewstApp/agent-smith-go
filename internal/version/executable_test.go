package version

import (
	"os"
	"path/filepath"
	"testing"
)

func TestStampedVersion_ReadsTheTagFromTheLinkerFlags(t *testing.T) {
	cases := []struct {
		name, ldflags, want string
	}{
		{
			"release build",
			"-w -s -X github.com/RewstApp/agent-smith-go/internal/version.Version=v1.11.0",
			"v1.11.0",
		},
		{
			"integration build, more flags after it",
			"-w -s -X github.com/RewstApp/agent-smith-go/internal/version.Version=v0.0.0-it " +
				"-X github.com/RewstApp/agent-smith-go/internal/agent.updateIntervalStr=30s",
			"v0.0.0-it",
		},
		{
			"quoted value",
			"-X 'github.com/RewstApp/agent-smith-go/internal/version.Version=v1.2.3-beta.1'",
			"v1.2.3-beta.1",
		},
		{"no stamp", "-w -s", ""},
		{"another package's Version", "-X example.com/other/version.Version=v9.9.9", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := stampedVersion(tc.ldflags); got != tc.want {
				t.Fatalf("stampedVersion(%q) = %q, want %q", tc.ldflags, got, tc.want)
			}
		})
	}
}

// The test binary is a Go executable built without the stamp, and a text
// file is not a Go executable at all: both are errors, never a made-up tag.
func TestOfExecutable_RefusesWhatItCannotRead(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if v, err := OfExecutable(self); err == nil {
		t.Errorf("the unstamped test binary read as %q", v)
	}

	text := filepath.Join(t.TempDir(), "agent")
	if err := os.WriteFile(text, []byte("not an executable"), 0o600); err != nil {
		t.Fatal(err)
	}
	if v, err := OfExecutable(text); err == nil {
		t.Errorf("a text file read as %q", v)
	}
	if v, err := OfExecutable(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Errorf("a missing file read as %q", v)
	}
}
