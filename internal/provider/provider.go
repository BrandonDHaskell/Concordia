// Package provider fetches calendar changes from a remote source. It is the
// only layer that knows about sync tokens, delta links, OAuth, or provider
// HTTP shapes; that vocabulary must not leak past internal/normalize.
//
// Every implementation is read-only. No implementation may issue a write to a
// remote calendar.
package provider

import (
	"context"
	"errors"
	"fmt"
	"time"

	"golang.org/x/oauth2"

	"github.com/bhaskell/Concordia/internal/model"
)

// ErrUnauthorized marks a sync that failed because the provider rejected the
// account's credentials: a refresh token that was revoked or replaced, or an
// HTTP 401. A caller holding a long-lived provider should discard it and build
// a new one, which reloads the token from disk (for example after
// "concordiad auth" was re-run).
var ErrUnauthorized = errors.New("provider: credentials rejected")

// ThrottledError reports that the remote told the caller to wait RetryAfter
// before trying again. Graph throttles per mailbox, so a caller should hold off
// every calendar of the account, not only the one that saw the error.
type ThrottledError struct {
	RetryAfter time.Duration
}

func (e *ThrottledError) Error() string {
	return fmt.Sprintf("provider: throttled, retry after %s", e.RetryAfter)
}

// ClassifyAuth wraps err with ErrUnauthorized when it stems from a failed
// OAuth token refresh, and returns it unchanged otherwise.
func ClassifyAuth(err error) error {
	var re *oauth2.RetrieveError
	if err != nil && !errors.Is(err, ErrUnauthorized) && errors.As(err, &re) {
		return fmt.Errorf("%w: %w", ErrUnauthorized, err)
	}
	return err
}

// RawEvent is an unparsed provider payload plus enough identity to normalize
// and store it. Body is the provider's own representation (JSON for Google and
// Graph, an iCalendar object for CalDAV).
type RawEvent struct {
	RemoteID string
	ETag     string
	Body     []byte
}

// Delta is the result of one incremental sync of one calendar.
type Delta struct {
	// Changed holds events that were created or modified since the token.
	Changed []RawEvent
	// Deleted holds provider-local event IDs that were removed or cancelled.
	Deleted []string
	// FullResync reports that the supplied token was invalid: the provider
	// re-fetched the whole window, so Changed is the complete current state
	// and any stored event for this calendar not present here is stale.
	FullResync bool
}

// AccountIdentifier reports the email address of the signed-in account, so
// "concordiad auth" can refuse a login that is not the configured account.
type AccountIdentifier interface {
	AccountEmail(ctx context.Context) (string, error)
}

// CalendarLister lists the calendars of a provider's account, for discovery.
// Only RemoteID, DisplayName, and Enabled are populated.
type CalendarLister interface {
	Calendars(ctx context.Context) ([]model.Calendar, error)
}

// Provider fetches changes for a single remote calendar. An implementation is
// bound to one account's credentials and may sync any calendar in that account.
type Provider interface {
	// Sync returns changes to cal since token. An empty token means a full
	// window sync. The returned string is the next token to persist; it must
	// be stored in the same transaction as the data it describes.
	Sync(ctx context.Context, cal model.Calendar, token string) (Delta, string, error)
}
