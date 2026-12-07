package syncer

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

func TestScrubError(t *testing.T) {
	tests := []struct {
		name    string
		err     error
		want    string
		mustNot []string
	}{
		{
			name: "nil",
			err:  nil,
			want: "",
		},
		{
			name: "no url",
			err:  errors.New("graph: HTTP 500: internal"),
			want: "graph: HTTP 500: internal",
		},
		{
			name: "google sync token in transport error",
			err: fmt.Errorf("google: events.list for primary: %w",
				errors.New(`Get "https://www.googleapis.com/calendar/v3/calendars/primary/events?alt=json&syncToken=CPDAlvWDx70CEPDAlvWDx70CGAU%3D": context deadline exceeded`)),
			want:    `google: events.list for primary: Get "https://www.googleapis.com/calendar/v3/calendars/primary/events?[redacted]": context deadline exceeded`,
			mustNot: []string{"syncToken", "CPDAlvWDx70C"},
		},
		{
			name:    "graph delta token",
			err:     errors.New(`graph: request failed: Get "https://graph.microsoft.com/v1.0/me/calendars/AAMk/calendarView/delta?$deltatoken=SECRETDELTA": EOF`),
			mustNot: []string{"SECRETDELTA", "$deltatoken"},
		},
		{
			name: "url without query untouched",
			err:  errors.New(`Get "https://graph.microsoft.com/v1.0/me/calendars": EOF`),
			want: `Get "https://graph.microsoft.com/v1.0/me/calendars": EOF`,
		},
		{
			name:    "fragment and userinfo dropped",
			err:     errors.New(`dial https://user:pw@example.com/x#frag failed`),
			mustNot: []string{"pw", "frag"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ScrubError(tt.err)
			if tt.want != "" && got != tt.want {
				t.Errorf("ScrubError =\n %q\nwant\n %q", got, tt.want)
			}
			if tt.err == nil && got != "" {
				t.Errorf("ScrubError(nil) = %q", got)
			}
			for _, s := range tt.mustNot {
				if strings.Contains(got, s) {
					t.Errorf("ScrubError leaked %q: %q", s, got)
				}
			}
		})
	}
}
