package provider

import (
	"errors"
	"fmt"
	"net/url"
	"testing"

	"golang.org/x/oauth2"
)

func TestClassifyAuth(t *testing.T) {
	refresh := &url.Error{Op: "Get", URL: "https://example.com", Err: &oauth2.RetrieveError{ErrorCode: "invalid_grant"}}
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"plain", errors.New("boom"), false},
		{"refresh failure through url.Error", fmt.Errorf("graph: request failed: %w", refresh), true},
		{"already classified", fmt.Errorf("%w: x", ErrUnauthorized), true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ClassifyAuth(tt.err)
			if errors.Is(got, ErrUnauthorized) != tt.want {
				t.Errorf("ClassifyAuth(%v) unauthorized = %v, want %v", tt.err, !tt.want, tt.want)
			}
			if tt.err != nil && !errors.Is(got, tt.err) {
				t.Errorf("ClassifyAuth dropped the original error")
			}
		})
	}
}
