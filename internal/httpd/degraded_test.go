package httpd

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/bhaskell/Concordia/internal/model"
)

func TestDegradedCalendarBanner(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()

	acct, _ := st.UpsertAccount(ctx, model.Account{
		Person: "brandon", Provider: model.ProviderGoogle,
		DisplayName: "G", CredentialRef: "g", Enabled: true,
	})
	cal, _ := st.UpsertCalendar(ctx, model.Calendar{
		AccountID: acct.ID, RemoteID: "w", DisplayName: "Work Calendar", Enabled: true,
	})

	s := New(Config{
		Addr:      "127.0.0.1:0",
		Store:     st,
		Feeds:     []Feed{{Slug: "p-brandon", Name: "brandon", Owner: "brandon"}},
		DisplayTZ: time.UTC,
		Log:       slog.New(slog.NewTextHandler(io.Discard, nil)),
		Now:       fixedNow,
	})

	// Healthy: no banner.
	if body := do(t, s, http.MethodGet, "/", nil).Body.String(); strings.Contains(body, "not syncing") {
		t.Errorf("banner shown with no failing calendar:\n%s", body)
	}

	if err := st.SetCalendarError(ctx, cal.ID, "410: sync token expired"); err != nil {
		t.Fatal(err)
	}

	body := do(t, s, http.MethodGet, "/", nil).Body.String()
	if !strings.Contains(body, "1 calendar not syncing") {
		t.Errorf("no degraded banner:\n%s", body)
	}
	if !strings.Contains(body, `title="410: sync token expired"`) {
		t.Errorf("error not in the banner tooltip:\n%s", body)
	}
	if !strings.Contains(body, "Work Calendar</span>") {
		t.Errorf("calendar name not in banner:\n%s", body)
	}
}
