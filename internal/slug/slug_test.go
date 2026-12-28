package slug

import "testing"

func TestMake(t *testing.T) {
	tests := []struct{ in, want string }{
		{"Work Gmail", "work-gmail"},
		{"alex@example.com", "alex-example-com"},
		{"  iCloud!  ", "icloud"},
		{"Mary Ann", "mary-ann"},
		{"mary-ann", "mary-ann"},
		{"Zoë", "zo"},
		{"日本", ""},
		{"", ""},
	}
	for _, tt := range tests {
		if got := Make(tt.in); got != tt.want {
			t.Errorf("Make(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
	if Person("Mary Ann") != "p-mary-ann" || View("no-work") != "v-no-work" {
		t.Error("Person or View prefix wrong")
	}
}

func TestCalendar(t *testing.T) {
	a := Calendar("google-alex-example-com", "family@group.calendar.google.com")
	if a != Calendar("google-alex-example-com", "family@group.calendar.google.com") {
		t.Error("Calendar is not deterministic")
	}
	if len(a) != len("c-")+10 || a[:2] != "c-" {
		t.Errorf("Calendar = %q, want c- and 10 hex digits", a)
	}
	// The same calendar ID under another account is another calendar, and the
	// separator keeps ("ab", "c") apart from ("a", "bc").
	if a == Calendar("ms-graph-alex-example-com", "family@group.calendar.google.com") {
		t.Error("keys of different accounts collide")
	}
	if Calendar("ab", "c") == Calendar("a", "bc") {
		t.Error("ref and ID run together")
	}
}
