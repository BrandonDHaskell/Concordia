package syncer

import (
	"net/url"
	"regexp"
)

// urlPattern finds URLs embedded in error text. net/http formats transport
// failures as `Get "https://...": ...`, and that URL carries the sync token or
// delta token in its query string.
var urlPattern = regexp.MustCompile(`https?://[^\s"'<>]+`)

// ScrubError renders err for storage, logs, and the web view with every URL's
// query string and fragment removed. Provider cursors (syncToken, $deltatoken,
// $skiptoken) travel in query strings and have no business in last_error.
func ScrubError(err error) string {
	if err == nil {
		return ""
	}
	return urlPattern.ReplaceAllStringFunc(err.Error(), func(raw string) string {
		u, perr := url.Parse(raw)
		if perr != nil {
			return "[url]"
		}
		if u.RawQuery == "" && u.Fragment == "" && !u.ForceQuery && u.User == nil {
			return raw
		}
		u.RawQuery, u.Fragment, u.ForceQuery, u.User = "", "", false, nil
		return u.String() + "?[redacted]"
	})
}
