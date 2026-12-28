package auth

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/oauth2"
)

// ErrNoToken means no token has been stored for a credential ref yet: the
// account has not completed the authorization flow.
var ErrNoToken = errors.New("auth: no stored token")

// FileTokenStore keeps one 0600 JSON file per credential ref under a directory,
// typically $STATE_DIRECTORY/tokens. Saves are atomic (write temp, rename).
type FileTokenStore struct {
	dir string
}

// NewFileTokenStore returns a store rooted at dir, creating it 0700 if needed.
func NewFileTokenStore(dir string) (*FileTokenStore, error) {
	if dir == "" {
		return nil, fmt.Errorf("auth: empty token store directory")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("auth: creating token store %s: %w", dir, err)
	}
	return &FileTokenStore{dir: dir}, nil
}

// Load returns the stored token for ref, or ErrNoToken if there is none.
func (s *FileTokenStore) Load(ref string) (*oauth2.Token, error) {
	path, err := s.path(ref)
	if err != nil {
		return nil, err
	}
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("%q: %w", ref, ErrNoToken)
	}
	if err != nil {
		return nil, fmt.Errorf("auth: reading token for %q: %w", ref, err)
	}
	tok, err := unmarshalToken(b)
	if err != nil {
		return nil, fmt.Errorf("auth: decoding token for %q: %w", ref, err)
	}
	return tok, nil
}

// Save writes the token for ref, replacing any existing one, with 0600 perms.
func (s *FileTokenStore) Save(ref string, tok *oauth2.Token) error {
	path, err := s.path(ref)
	if err != nil {
		return err
	}
	b, err := marshalToken(tok)
	if err != nil {
		return fmt.Errorf("auth: encoding token for %q: %w", ref, err)
	}
	return s.write(ref, path, b)
}

// AppPassword is a CalDAV account's username and app-specific password. Its
// String, GoString, and LogValue never show the password, so printing or
// logging one by mistake leaks nothing.
type AppPassword struct {
	Username string `json:"username"`
	Password string `json:"app_password"`
}

const redacted = "[redacted]"

func (p AppPassword) String() string   { return "AppPassword{" + p.Username + " " + redacted + "}" }
func (p AppPassword) GoString() string { return p.String() }

// LogValue keeps the password out of structured logs.
func (p AppPassword) LogValue() slog.Value {
	return slog.GroupValue(slog.String("username", p.Username), slog.String("app_password", redacted))
}

// SavePassword writes the app-specific password for ref, replacing any
// existing one, with 0600 perms. It shares the ref's file name with an OAuth
// token: one account has one or the other.
func (s *FileTokenStore) SavePassword(ref string, p AppPassword) error {
	if p.Username == "" || p.Password == "" {
		return fmt.Errorf("auth: empty username or password for %q", ref)
	}
	path, err := s.path(ref)
	if err != nil {
		return err
	}
	b, err := json.Marshal(p)
	if err != nil {
		return fmt.Errorf("auth: encoding password for %q: %w", ref, err)
	}
	return s.write(ref, path, b)
}

// LoadPassword returns the stored app-specific password for ref, or ErrNoToken
// if there is none.
func (s *FileTokenStore) LoadPassword(ref string) (AppPassword, error) {
	path, err := s.path(ref)
	if err != nil {
		return AppPassword{}, err
	}
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return AppPassword{}, fmt.Errorf("%q: %w", ref, ErrNoToken)
	}
	if err != nil {
		return AppPassword{}, fmt.Errorf("auth: reading password for %q: %w", ref, err)
	}
	var p AppPassword
	// The decode error is not wrapped: it can quote the file's bytes.
	if json.Unmarshal(b, &p) != nil || p.Username == "" || p.Password == "" {
		return AppPassword{}, fmt.Errorf("auth: stored credential for %q is not an app-specific password", ref)
	}
	return p, nil
}

// write replaces path atomically (temp file, rename) with 0600 perms.
func (s *FileTokenStore) write(ref, path string, b []byte) error {
	tmp, err := os.CreateTemp(s.dir, ".tok-*")
	if err != nil {
		return fmt.Errorf("auth: staging credential for %q: %w", ref, err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)

	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return fmt.Errorf("auth: chmod credential for %q: %w", ref, err)
	}
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return fmt.Errorf("auth: writing credential for %q: %w", ref, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("auth: closing credential for %q: %w", ref, err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("auth: replacing credential for %q: %w", ref, err)
	}
	return nil
}

// path validates ref as a single safe filename component and returns its full
// path in the store.
func (s *FileTokenStore) path(ref string) (string, error) {
	if ref == "" || ref != filepath.Base(ref) || strings.ContainsAny(ref, `/\`) || ref == "." || ref == ".." {
		return "", fmt.Errorf("auth: invalid credential ref %q", ref)
	}
	return filepath.Join(s.dir, ref+".json"), nil
}
