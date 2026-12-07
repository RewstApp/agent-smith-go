package agent

import (
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/RewstApp/agent-smith-go/internal/utils"
)

// PostIDPlaceholder is where a postback_url template takes the command's
// post id (sc-139472).
const PostIDPlaceholder = "{post_id}"

// postIDMarker stands in for the placeholder while a template is parsed: the
// braces are not URL characters, so the template is checked as the URL a
// post id would make of it.
const postIDMarker = "agentsmithpostid"

// ValidatePostbackURL checks a postback_url template: an https:// URL with a
// host and exactly one {post_id}, in its path, where the post id is
// path-escaped. Empty is valid: it selects Rewst's default.
func ValidatePostbackURL(template string) error {
	if template == "" {
		return nil
	}
	// Errors name the template with any credentials it carries masked: they
	// are printed at install and logged by the service.
	shown := RedactPostbackURL(template)
	if n := strings.Count(template, PostIDPlaceholder); n != 1 {
		return fmt.Errorf(
			"postback_url %q must hold %s exactly once (it has it %d times)",
			shown, PostIDPlaceholder, n,
		)
	}
	u, err := url.Parse(strings.Replace(template, PostIDPlaceholder, postIDMarker, 1))
	if err != nil {
		return fmt.Errorf("postback_url %q does not parse as a URL", shown)
	}
	if u.Scheme != "https" {
		return fmt.Errorf("postback_url %q must be an https:// URL", shown)
	}
	if u.Hostname() == "" {
		return fmt.Errorf("postback_url %q names no host", shown)
	}
	if !strings.Contains(u.Path, postIDMarker) {
		return fmt.Errorf(
			"postback_url %q must put %s in the path, not the query or fragment",
			shown, PostIDPlaceholder,
		)
	}
	return nil
}

// ResultURL is where the result of the command with postID is posted:
//
//   - by default, Rewst's https://{rewst_engine_host}/webhooks/custom/action/
//     followed by the post id with every ':' turned into '/', byte for byte
//     what the agent has always built;
//   - with postback_url set, that template with the post id, path-escaped,
//     in place of {post_id} (sc-139472).
//
// It is the one place the URL is built: the in-line postback, the spool flush
// (an entry is rebuilt with the template in effect when it is retried) and
// --diagnostic's engine check all use it.
func (d Device) ResultURL(postID string) (string, error) {
	if d.PostbackURL == "" {
		if d.RewstEngineHost == "" {
			return "", errors.New("neither postback_url nor rewst_engine_host is set")
		}
		return fmt.Sprintf(
			"https://%s/webhooks/custom/action/%s",
			d.RewstEngineHost,
			strings.ReplaceAll(postID, ":", "/"),
		), nil
	}
	if err := ValidatePostbackURL(d.PostbackURL); err != nil {
		return "", err
	}
	return strings.Replace(d.PostbackURL, PostIDPlaceholder, url.PathEscape(postID), 1), nil
}

// RedactPostbackURL is a postback_url template as it may be logged: any
// user:password@ masked the way the proxy URL's is, the placeholder kept as
// written. A template that does not parse is withheld.
func RedactPostbackURL(template string) string {
	if template == "" {
		return ""
	}
	u, err := url.Parse(strings.Replace(template, PostIDPlaceholder, postIDMarker, 1))
	if err != nil {
		return "[unparseable postback URL withheld]"
	}
	if u.User == nil {
		return template
	}
	return strings.Replace(utils.DescribeProxy(u), postIDMarker, PostIDPlaceholder, 1)
}

// PostbackURLSecret is the credential a postback_url template carries in its
// user:password@ - the password, or a user name given without one - for the
// support bundle to scrub from every entry; empty when there is none.
func PostbackURLSecret(template string) string {
	u, err := url.Parse(strings.Replace(template, PostIDPlaceholder, postIDMarker, 1))
	if err != nil || u.User == nil {
		return ""
	}
	if password, ok := u.User.Password(); ok && password != "" {
		return password
	}
	if u.User.Username() != "" {
		return u.User.Username() + "@"
	}
	return ""
}
