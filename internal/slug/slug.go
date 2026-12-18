// Package slug turns display names into URL path segments and file names. It
// is a leaf: config, davd, and cmd all build names through it, so a name that
// config validates is the name that gets served.
package slug

import "strings"

// Make reduces s to lowercase ASCII letters and digits, with each run of other
// characters collapsed to one hyphen and no hyphen at either end. A name with
// no ASCII letters or digits yields "".
func Make(s string) string {
	var b strings.Builder
	hyphen := false
	for _, r := range strings.ToLower(s) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
			hyphen = false
		default:
			if b.Len() > 0 && !hyphen {
				b.WriteByte('-')
				hyphen = true
			}
		}
	}
	return strings.Trim(b.String(), "-")
}

// Person is the feed and CalDAV collection name for a person.
func Person(name string) string { return "p-" + Make(name) }

// View is the feed and CalDAV collection name for a named view.
func View(name string) string { return "v-" + Make(name) }
