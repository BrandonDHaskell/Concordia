package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bhaskell/Concordia/internal/auth"
	"github.com/bhaskell/Concordia/internal/config"
	"github.com/bhaskell/Concordia/internal/model"
	"github.com/bhaskell/Concordia/internal/store"
)

const (
	icloudFixtures = "../../testdata/fixtures/icloud"
	icloudPassword = "qrst-qrst-qrst-qrst"
)

// fakeICloudServer answers discovery from the recorded fixtures, accepting
// only icloudPassword. rejected counts refused logins.
func fakeICloudServer(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var rejected atomic.Int32
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, pass, ok := r.BasicAuth(); !ok || pass != icloudPassword {
			rejected.Add(1)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		body, _ := io.ReadAll(r.Body)
		var name string
		switch {
		case r.URL.Path == "/" && bytes.Contains(body, []byte("current-user-principal")):
			name = "principal.xml"
		case r.URL.Path == "/1234567890/principal/":
			name = "homeset.xml"
		case r.URL.Path == "/1234567890/calendars/" && r.Header.Get("Depth") == "1":
			name = "calendars.xml"
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		b, err := os.ReadFile(filepath.Join(icloudFixtures, name))
		if err != nil {
			t.Fatal(err)
		}
		w.WriteHeader(http.StatusMultiStatus)
		w.Write(bytes.ReplaceAll(b, []byte("{{HOME}}"), []byte(srv.URL)))
	}))
	t.Cleanup(srv.Close)
	return srv, &rejected
}

func icloudTestConfig(t *testing.T, endpoint string) (*config.Config, config.Account) {
	t.Helper()
	t.Setenv("STATE_DIRECTORY", "")
	acct := config.Account{
		Person: "alex", Provider: model.ProviderICloud, Email: "alex@example.com",
		Calendars: []string{"Concordia Test"},
	}
	cfg := &config.Config{
		Server: config.Server{
			Database:   filepath.Join(t.TempDir(), "concordia.db"),
			WindowBack: config.Duration(24 * time.Hour),
			WindowFwd:  config.Duration(24 * time.Hour),
		},
		ICloud:   config.ICloud{Endpoint: endpoint},
		Accounts: []config.Account{acct},
	}
	return cfg, acct
}

func captureAuthOut(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := authOut
	authOut = &buf
	t.Cleanup(func() { authOut = prev })
	return &buf
}

func password(pw string) passwordReader {
	return func(string) (string, error) { return pw, nil }
}

func quietLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func TestAuthICloudSavesCheckedPasswordAndCalendars(t *testing.T) {
	srv, _ := fakeICloudServer(t)
	cfg, acct := icloudTestConfig(t, srv.URL)
	out := captureAuthOut(t)
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, nil))

	// Surrounding space from a paste is trimmed.
	if err := authICloud(context.Background(), cfg, acct, password(" "+icloudPassword+"\n"), log); err != nil {
		t.Fatalf("authICloud: %v", err)
	}

	tokStore, _ := authFileTokenStore(cfg)
	got, err := tokStore.LoadPassword(acct.Ref())
	if err != nil {
		t.Fatalf("LoadPassword: %v", err)
	}
	if got.Username != "alex@example.com" || got.Password != icloudPassword {
		t.Errorf("saved %v", got)
	}

	st, err := store.Open(context.Background(), cfg.Server.Database)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	cals, err := st.ServedCalendars(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(cals) != 1 || cals[0].Name != "Concordia Test" || cals[0].Person != "alex" {
		t.Errorf("served calendars = %+v, want only Concordia Test for alex", cals)
	}

	text := out.String()
	if !strings.Contains(text, "included") || !strings.Contains(text, "Concordia Test") || strings.Contains(text, "Reminders") {
		t.Errorf("listing output:\n%s", text)
	}
	for _, s := range []string{text, logs.String()} {
		if strings.Contains(s, icloudPassword) {
			t.Errorf("password printed: %s", s)
		}
	}
}

func TestAuthICloudRejectedPasswordSavesNothing(t *testing.T) {
	srv, rejected := fakeICloudServer(t)
	cfg, acct := icloudTestConfig(t, srv.URL)
	captureAuthOut(t)

	err := authICloud(context.Background(), cfg, acct, password("wrong-wrong-wrong-wrong"), quietLog())
	if err == nil || !strings.Contains(err.Error(), "app-specific password") || !strings.Contains(err.Error(), "nothing was saved") {
		t.Fatalf("err = %v", err)
	}
	if strings.Contains(err.Error(), "wrong-wrong") {
		t.Error("error quotes the password")
	}
	if rejected.Load() == 0 {
		t.Error("the password was never checked")
	}
	tokStore, _ := authFileTokenStore(cfg)
	if _, err := tokStore.LoadPassword(acct.Ref()); !errors.Is(err, auth.ErrNoToken) {
		t.Errorf("a rejected password was saved: %v", err)
	}
	if _, err := os.Stat(cfg.Server.Database); !os.IsNotExist(err) {
		t.Error("a rejected sign-in touched the database")
	}
}

func TestAuthICloudEmptyPassword(t *testing.T) {
	cfg, acct := icloudTestConfig(t, "http://127.0.0.1:1")
	captureAuthOut(t)
	if err := authICloud(context.Background(), cfg, acct, password("  "), quietLog()); err == nil {
		t.Fatal("accepted an empty password")
	}
}

func TestReadPasswordNeedsATerminal(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	w.WriteString(icloudPassword + "\n")
	w.Close()
	prev := os.Stdin
	os.Stdin = r
	t.Cleanup(func() { os.Stdin = prev })
	captureAuthOut(t)

	if _, err := readPasswordFromTerminal("pw: "); err == nil || !strings.Contains(err.Error(), "ssh -t") {
		t.Errorf("err = %v, want a refusal naming ssh -t", err)
	}
}

func TestBuildProviderForICloud(t *testing.T) {
	srv, _ := fakeICloudServer(t)
	cfg, acct := icloudTestConfig(t, srv.URL)
	tokStore, err := authFileTokenStore(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	if _, err := buildProvider(ctx, cfg, acct, tokStore); !errors.Is(err, auth.ErrNoToken) {
		t.Fatalf("before sign-in: err = %v, want ErrNoToken", err)
	}
	if err := tokStore.SavePassword(acct.Ref(), auth.AppPassword{Username: acct.Email, Password: icloudPassword}); err != nil {
		t.Fatal(err)
	}
	prov, err := buildProvider(ctx, cfg, acct, tokStore)
	if err != nil {
		t.Fatalf("buildProvider: %v", err)
	}
	cals, err := prov.Calendars(ctx)
	if err != nil || len(cals) != 2 {
		t.Errorf("Calendars = %+v, %v", cals, err)
	}
}
