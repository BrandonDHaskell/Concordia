package auth

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/oauth2"
)

const testAppPassword = "wxyz-wxyz-wxyz-wxyz"

func TestPasswordRoundTrip(t *testing.T) {
	dir := t.TempDir()
	store, err := NewFileTokenStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	want := AppPassword{Username: "alex@example.com", Password: testAppPassword}
	if err := store.SavePassword("icloud-alex", want); err != nil {
		t.Fatalf("SavePassword: %v", err)
	}
	info, err := os.Stat(filepath.Join(dir, "icloud-alex.json"))
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("perms = %o, want 600", perm)
	}
	got, err := store.LoadPassword("icloud-alex")
	if err != nil || got != want {
		t.Errorf("LoadPassword = %v, %v", got, err)
	}

	// Replacing keeps one file.
	want.Password = "abab-abab-abab-abab"
	if err := store.SavePassword("icloud-alex", want); err != nil {
		t.Fatal(err)
	}
	if got, _ := store.LoadPassword("icloud-alex"); got != want {
		t.Errorf("after replace = %v", got)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Errorf("%d files in the store, want 1", len(entries))
	}
}

func TestLoadPasswordErrors(t *testing.T) {
	store, _ := NewFileTokenStore(t.TempDir())
	if _, err := store.LoadPassword("nope"); !errors.Is(err, ErrNoToken) {
		t.Errorf("missing: err = %v, want ErrNoToken", err)
	}
	// An OAuth token under the ref is not a password, and the error must not
	// quote the file.
	if err := store.Save("gmail", &oauth2.Token{AccessToken: "secret-access", RefreshToken: "secret-refresh", Expiry: time.Now()}); err != nil {
		t.Fatal(err)
	}
	_, err := store.LoadPassword("gmail")
	if err == nil || strings.Contains(err.Error(), "secret") {
		t.Errorf("oauth file: err = %v, want a refusal that quotes nothing", err)
	}
	if err := store.SavePassword("x", AppPassword{Username: "u"}); err == nil {
		t.Error("saved an empty password")
	}
	if err := store.SavePassword("../x", AppPassword{Username: "u", Password: "p"}); err == nil {
		t.Error("saved under an unsafe ref")
	}
}

func TestAppPasswordNeverPrinted(t *testing.T) {
	p := AppPassword{Username: "alex@example.com", Password: testAppPassword}
	var logs bytes.Buffer
	slog.New(slog.NewTextHandler(&logs, nil)).Info("x", "cred", p)
	slog.New(slog.NewJSONHandler(&logs, nil)).Info("x", "cred", p)
	for _, s := range []string{fmt.Sprint(p), fmt.Sprintf("%v %+v %#v %s", p, p, p, p), logs.String()} {
		if strings.Contains(s, testAppPassword) {
			t.Errorf("password shown: %s", s)
		}
		if !strings.Contains(s, "alex@example.com") {
			t.Errorf("username missing: %s", s)
		}
	}
}
