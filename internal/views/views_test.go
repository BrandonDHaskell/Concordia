package views

import "testing"

func TestParseAndMatch(t *testing.T) {
	alex := Subject{Owner: "alex", Tags: []string{"kids", "work"}}
	sam := Subject{Owner: "sam", Tags: []string{"kids"}}
	nobody := Subject{Owner: "pat", Tags: nil}

	tests := []struct {
		pred    string
		subject Subject
		want    bool
	}{
		{"tag:kids", alex, true},
		{"tag:kids", nobody, false},
		{"owner:alex", alex, true},
		{"owner:alex", sam, false},
		{"not tag:work", sam, true},
		{"not tag:work", alex, false},
		{"tag:kids and not tag:work", sam, true},
		{"tag:kids and not tag:work", alex, false},
		{"owner:alex or owner:sam", sam, true},
		{"owner:alex or owner:sam", nobody, false},
		{"(owner:alex or owner:sam) and tag:kids", alex, true},
		{"(owner:alex or owner:sam) and tag:kids", nobody, false},
		{"NOT tag:work", sam, true}, // keywords are case-insensitive
		{"tag:kids AND owner:sam", sam, true},
	}
	for _, tt := range tests {
		t.Run(tt.pred, func(t *testing.T) {
			p, err := Parse(tt.pred)
			if err != nil {
				t.Fatalf("Parse(%q): %v", tt.pred, err)
			}
			if got := p(tt.subject); got != tt.want {
				t.Errorf("%q against %+v = %v, want %v", tt.pred, tt.subject, got, tt.want)
			}
		})
	}
}

func TestParseErrors(t *testing.T) {
	for _, pred := range []string{
		"",
		"   ",
		"tag:",
		"kids",
		"color:red",
		"tag:kids and",
		"and tag:kids",
		"(tag:kids",
		"tag:kids)",
		"not",
		"tag:kids tag:work",
	} {
		t.Run(pred, func(t *testing.T) {
			if _, err := Parse(pred); err == nil {
				t.Errorf("Parse(%q) succeeded, want error", pred)
			}
		})
	}
}
