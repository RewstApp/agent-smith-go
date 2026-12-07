package agent

import (
	"strings"
	"testing"
)

func TestValidatePostbackURL(t *testing.T) {
	cases := []struct {
		template string
		errHas   string
	}{
		{template: ""},
		{template: "https://results.example.com/agent-smith/{post_id}"},
		{template: "https://results.example.com:8443/r/{post_id}/done"},
		{template: "http://results.example.com/{post_id}", errHas: "must be an https:// URL"},
		{template: "https:///{post_id}", errHas: "names no host"},
		{
			template: "https://results.example.com/results",
			errHas:   "exactly once (it has it 0 times)",
		},
		{
			template: "https://results.example.com/{post_id}/{post_id}",
			errHas:   "exactly once (it has it 2 times)",
		},
		{
			template: "https://results.example.com/results?id={post_id}",
			errHas:   "in the path, not the query",
		},
	}
	for _, tc := range cases {
		err := ValidatePostbackURL(tc.template)
		switch {
		case tc.errHas == "" && err != nil:
			t.Errorf("%q refused: %v", tc.template, err)
		case tc.errHas != "" && (err == nil || !strings.Contains(err.Error(), tc.errHas)):
			t.Errorf("%q: %v, want an error containing %q", tc.template, err, tc.errHas)
		}
	}
}

// A refused template's error never carries the credentials it holds.
func TestValidatePostbackURL_MasksCredentialsInItsError(t *testing.T) {
	err := ValidatePostbackURL("http://agent:hunter2-secret@results.example.com/{post_id}")
	if err == nil || strings.Contains(err.Error(), "hunter2-secret") {
		t.Errorf("error %v, want a refusal without the password", err)
	}
}

// The default is Rewst's URL byte for byte, ':' turned into '/', as the agent
// has always built it.
func TestResultURL_DefaultIsRewstsPath(t *testing.T) {
	d := Device{RewstEngineHost: "engine.rewst.io"}
	const postID = "019a1219b459757a9d1e4df9f6fa1b47__r0:01a20b0e-01c7-7df1-a96a-f21087b18720"
	got, err := d.ResultURL(postID)
	want := "https://engine.rewst.io/webhooks/custom/action/" +
		"019a1219b459757a9d1e4df9f6fa1b47__r0/01a20b0e-01c7-7df1-a96a-f21087b18720"
	if err != nil || got != want {
		t.Errorf("ResultURL = %q, %v; want %q", got, err, want)
	}

	d.RewstEngineHost = "127.0.0.1:8443"
	if got, _ := d.ResultURL("a:b"); got != "https://127.0.0.1:8443/webhooks/custom/action/a/b" {
		t.Errorf("a host with a port: %q", got)
	}

	if _, err := (Device{}).ResultURL("x"); err == nil {
		t.Error("a URL was built with neither postback_url nor rewst_engine_host")
	}
}

// A template takes the post id path-escaped: a '/' or a space cannot add a
// path segment or break the URL, and ':' is kept as the id has it.
func TestResultURL_TemplateSubstitutesAndEscapes(t *testing.T) {
	d := Device{
		RewstEngineHost: "engine.rewst.io",
		PostbackURL:     "https://results.example.com/agent-smith/{post_id}/result",
	}
	cases := map[string]string{
		"run-42":     "https://results.example.com/agent-smith/run-42/result",
		"a:b":        "https://results.example.com/agent-smith/a:b/result",
		"a/b c?d#e%": "https://results.example.com/agent-smith/a%2Fb%20c%3Fd%23e%25/result",
	}
	for postID, want := range cases {
		if got, err := d.ResultURL(postID); err != nil || got != want {
			t.Errorf("ResultURL(%q) = %q, %v; want %q", postID, got, err, want)
		}
	}

	d.PostbackURL = "http://results.example.com/{post_id}"
	if _, err := d.ResultURL("x"); err == nil {
		t.Error("an invalid template built a URL")
	}
}

func TestRedactPostbackURL(t *testing.T) {
	if got := RedactPostbackURL("https://results.example.com/r/{post_id}"); got !=
		"https://results.example.com/r/{post_id}" {
		t.Errorf("a template without credentials changed: %q", got)
	}
	got := RedactPostbackURL("https://agent:hunter2-secret@results.example.com/r/{post_id}")
	if strings.Contains(got, "hunter2-secret") || !strings.Contains(got, "{post_id}") ||
		!strings.Contains(got, "agent:") {
		t.Errorf("masked to %q, want the password hidden and the placeholder kept", got)
	}
	if got := PostbackURLSecret(
		"https://agent:hunter2-secret@results.example.com/r/{post_id}",
	); got != "hunter2-secret" {
		t.Errorf("secret %q", got)
	}
	if got := PostbackURLSecret("https://token123@results.example.com/r/{post_id}"); got !=
		"token123@" {
		t.Errorf("a bare user name is a secret in its URL form: %q", got)
	}
	if got := (Device{PostbackURL: "https://a:b-secret@h/{post_id}"}).Redacted().PostbackURL; strings.Contains(
		got,
		"b-secret",
	) {
		t.Errorf("Redacted left %q", got)
	}
}
