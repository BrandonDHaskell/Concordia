package slug

import "testing"

func TestMake(t *testing.T) {
	tests := []struct{ in, want string }{
		{"Work Gmail", "work-gmail"},
		{"brandon@example.com", "brandon-example-com"},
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
