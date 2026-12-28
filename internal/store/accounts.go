package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/bhaskell/Concordia/internal/model"
)

const timeLayout = time.RFC3339

// UpsertAccount inserts a, or updates the existing account with the same
// credential_ref, and returns it with ID populated.
func (s *Store) UpsertAccount(ctx context.Context, a model.Account) (model.Account, error) {
	err := s.db.QueryRowContext(ctx, `
		INSERT INTO accounts (person, provider, display_name, credential_ref, enabled)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT (credential_ref) DO UPDATE SET
			person       = excluded.person,
			provider     = excluded.provider,
			display_name = excluded.display_name,
			enabled      = excluded.enabled
		RETURNING id`,
		a.Person, a.Provider, a.DisplayName, a.CredentialRef, boolToInt(a.Enabled),
	).Scan(&a.ID)
	if err != nil {
		return model.Account{}, fmt.Errorf("store: upsert account %q: %w", a.CredentialRef, err)
	}
	return a, nil
}

// AccountByCredentialRef looks up an account by its credential_ref. It returns
// ErrNotFound if there is no such account.
func (s *Store) AccountByCredentialRef(ctx context.Context, ref string) (model.Account, error) {
	var a model.Account
	var enabled int
	err := s.db.QueryRowContext(ctx, `
		SELECT id, person, provider, display_name, credential_ref, enabled
		FROM accounts WHERE credential_ref = ?`, ref,
	).Scan(&a.ID, &a.Person, &a.Provider, &a.DisplayName, &a.CredentialRef, &enabled)
	if errors.Is(err, sql.ErrNoRows) {
		return model.Account{}, fmt.Errorf("store: account %q: %w", ref, ErrNotFound)
	}
	if err != nil {
		return model.Account{}, fmt.Errorf("store: account %q: %w", ref, err)
	}
	a.Enabled = enabled != 0
	return a, nil
}

// UpsertCalendar inserts c, or updates the existing calendar with the same
// (account_id, remote_id). On update it only writes discovery fields:
// display_name and enabled. sync_token, last_sync_at, and last_error belong to
// the sync path, and redact belongs to SetCalendarRedact, because turning it on
// must also scrub what is already stored. A new calendar takes c.Redact.
func (s *Store) UpsertCalendar(ctx context.Context, c model.Calendar) (model.Calendar, error) {
	err := s.db.QueryRowContext(ctx, `
		INSERT INTO calendars (account_id, remote_id, display_name, redact, enabled)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT (account_id, remote_id) DO UPDATE SET
			display_name = excluded.display_name,
			enabled      = excluded.enabled
		RETURNING id`,
		c.AccountID, c.RemoteID, c.DisplayName, boolToInt(c.Redact), boolToInt(c.Enabled),
	).Scan(&c.ID)
	if err != nil {
		return model.Calendar{}, fmt.Errorf("store: upsert calendar %q: %w", c.RemoteID, err)
	}
	return c, nil
}

// Calendars returns every calendar for an account, ordered by display name.
func (s *Store) Calendars(ctx context.Context, accountID int64) ([]model.Calendar, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, account_id, remote_id, display_name,
		       COALESCE(sync_token, ''), COALESCE(last_sync_at, ''),
		       COALESCE(last_error, ''), redact, enabled
		FROM calendars WHERE account_id = ? ORDER BY display_name`, accountID)
	if err != nil {
		return nil, fmt.Errorf("store: list calendars for account %d: %w", accountID, err)
	}
	return scanCalendars(rows)
}

// EnabledCalendars returns every enabled calendar whose account is also
// enabled, ordered by account then display name. This is the sync worklist.
func (s *Store) EnabledCalendars(ctx context.Context) ([]model.Calendar, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT c.id, c.account_id, c.remote_id, c.display_name,
		       COALESCE(c.sync_token, ''), COALESCE(c.last_sync_at, ''),
		       COALESCE(c.last_error, ''), c.redact, c.enabled
		FROM calendars c
		JOIN accounts a ON a.id = c.account_id
		WHERE c.enabled = 1 AND a.enabled = 1
		ORDER BY c.account_id, c.display_name`)
	if err != nil {
		return nil, fmt.Errorf("store: list enabled calendars: %w", err)
	}
	return scanCalendars(rows)
}

// ServedCalendar is an enabled calendar with the account it belongs to, for
// the web view's calendar filter.
type ServedCalendar struct {
	ID            int64
	Name          string
	RemoteID      string
	Account       string // the account's display name, its email
	CredentialRef string
	Person        string
}

// ServedCalendars lists the calendars whose events are served: enabled, in an
// enabled account. Ordered by calendar name, then account.
func (s *Store) ServedCalendars(ctx context.Context) ([]ServedCalendar, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT c.id, c.display_name, c.remote_id, a.display_name, a.credential_ref, a.person
		FROM calendars c
		JOIN accounts a ON a.id = c.account_id
		WHERE c.enabled = 1 AND a.enabled = 1
		ORDER BY c.display_name, a.display_name, c.id`)
	if err != nil {
		return nil, fmt.Errorf("store: list served calendars: %w", err)
	}
	defer rows.Close()
	var out []ServedCalendar
	for rows.Next() {
		var c ServedCalendar
		if err := rows.Scan(&c.ID, &c.Name, &c.RemoteID, &c.Account, &c.CredentialRef, &c.Person); err != nil {
			return nil, fmt.Errorf("store: scanning served calendar: %w", err)
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// CalendarByID loads one calendar. The scheduler reloads it before each sync so
// it always uses the freshest sync token.
func (s *Store) CalendarByID(ctx context.Context, id int64) (model.Calendar, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, account_id, remote_id, display_name,
		       COALESCE(sync_token, ''), COALESCE(last_sync_at, ''),
		       COALESCE(last_error, ''), redact, enabled
		FROM calendars WHERE id = ?`, id)
	if err != nil {
		return model.Calendar{}, fmt.Errorf("store: calendar %d: %w", id, err)
	}
	cals, err := scanCalendars(rows)
	if err != nil {
		return model.Calendar{}, err
	}
	if len(cals) == 0 {
		return model.Calendar{}, fmt.Errorf("store: calendar %d: %w", id, ErrNotFound)
	}
	return cals[0], nil
}

// CalendarStatus is a calendar's sync health, for the web view.
type CalendarStatus struct {
	Name       string
	LastError  string
	LastSyncAt time.Time
}

// FailingCalendars returns enabled calendars whose last sync recorded an error,
// so the web view can surface a degraded calendar instead of failing silently.
func (s *Store) FailingCalendars(ctx context.Context) ([]CalendarStatus, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT c.display_name, c.last_error, COALESCE(c.last_sync_at, '')
		FROM calendars c
		JOIN accounts a ON a.id = c.account_id
		WHERE c.enabled = 1 AND a.enabled = 1
		  AND c.last_error IS NOT NULL AND c.last_error != ''
		ORDER BY c.display_name`)
	if err != nil {
		return nil, fmt.Errorf("store: list failing calendars: %w", err)
	}
	defer rows.Close()

	var out []CalendarStatus
	for rows.Next() {
		var cs CalendarStatus
		var lastSync string
		if err := rows.Scan(&cs.Name, &cs.LastError, &lastSync); err != nil {
			return nil, err
		}
		if lastSync != "" {
			cs.LastSyncAt, _ = time.Parse(timeLayout, lastSync)
		}
		out = append(out, cs)
	}
	return out, rows.Err()
}

// EnabledAccounts returns every enabled account, keyed by id, for the scheduler
// to resolve a calendar's provider and owner.
func (s *Store) EnabledAccounts(ctx context.Context) (map[int64]model.Account, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, person, provider, display_name, credential_ref, enabled
		FROM accounts WHERE enabled = 1`)
	if err != nil {
		return nil, fmt.Errorf("store: list enabled accounts: %w", err)
	}
	defer rows.Close()

	out := make(map[int64]model.Account)
	for rows.Next() {
		var a model.Account
		var enabled int
		if err := rows.Scan(&a.ID, &a.Person, &a.Provider, &a.DisplayName, &a.CredentialRef, &enabled); err != nil {
			return nil, fmt.Errorf("store: scan account: %w", err)
		}
		a.Enabled = enabled != 0
		out[a.ID] = a
	}
	return out, rows.Err()
}

// CalendarRedact reads a calendar's redact flag inside tx. The sync path checks
// it in its own transaction, so a flag turned on after the sync started (and
// its stored detail scrubbed) is seen before plaintext is written.
func (s *Store) CalendarRedact(ctx context.Context, tx *sql.Tx, calID int64) (bool, error) {
	var redact int
	err := tx.QueryRowContext(ctx, `SELECT redact FROM calendars WHERE id = ?`, calID).Scan(&redact)
	if errors.Is(err, sql.ErrNoRows) {
		return false, fmt.Errorf("store: calendar %d: %w", calID, ErrNotFound)
	}
	if err != nil {
		return false, fmt.Errorf("store: reading redact for calendar %d: %w", calID, err)
	}
	return redact != 0, nil
}

// CalendarSyncable reports, inside tx, whether a calendar and its account are
// both still enabled. A sync checks it before writing, so events fetched
// before config stopped including the calendar are not written after the
// purge. The transaction holds the write lock, so the answer cannot change
// before it commits.
func (s *Store) CalendarSyncable(ctx context.Context, tx *sql.Tx, calID int64) (bool, error) {
	var ok int
	err := tx.QueryRowContext(ctx, `
		SELECT c.enabled AND a.enabled FROM calendars c
		JOIN accounts a ON a.id = c.account_id WHERE c.id = ?`, calID).Scan(&ok)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("store: reading enabled for calendar %d: %w", calID, err)
	}
	return ok != 0, nil
}

// CalendarChanges reports what ReconcileCalendars did, for logging.
type CalendarChanges struct {
	Added     []model.Calendar
	Disabled  []model.Calendar
	Reenabled []model.Calendar
	// Excluded holds stored calendars that config no longer includes. Their
	// events were deleted and their sync state cleared.
	Excluded []model.Calendar
}

// ReconcileCalendars makes an account's stored calendars match a fresh listing
// from its provider, in one transaction. include reports whether config
// includes a calendar; nil includes every one.
//
// A listed calendar that is included is stored (or renamed) and enabled. A
// listed calendar that is not included is never stored: if it was, its events
// are deleted, its sync token and status cleared, and it is disabled, so
// nothing from it stays on disk and including it again starts with a full
// sync. A stored calendar missing from the listing is disabled, not deleted:
// its events stay, unserved, until it reappears.
//
// A calendar new to the store takes the listing's Redact, so a calendar marked
// for redaction is redacted from its first sync. The redact flag of an
// existing calendar is left alone; SetCalendarRedact owns it.
//
// An empty listing disables nothing, since a provider glitch that returns no
// calendars must not hide a whole account.
//
// A disable, exclusion, re-enable, or rename changes what is served (and the
// calendar name inside every served event), so it bumps change_seq.
func (s *Store) ReconcileCalendars(ctx context.Context, accountID int64, listed []model.Calendar, include func(model.Calendar) bool) (CalendarChanges, error) {
	var ch CalendarChanges
	purged := false
	err := s.WithTx(ctx, func(tx *sql.Tx) error {
		renamed := false
		rows, err := tx.QueryContext(ctx, `
			SELECT id, account_id, remote_id, display_name,
			       COALESCE(sync_token, ''), COALESCE(last_sync_at, ''),
			       COALESCE(last_error, ''), redact, enabled
			FROM calendars WHERE account_id = ?`, accountID)
		if err != nil {
			return fmt.Errorf("store: listing calendars for account %d: %w", accountID, err)
		}
		stored, err := scanCalendars(rows)
		if err != nil {
			return err
		}
		byRemote := make(map[string]model.Calendar, len(stored))
		for _, c := range stored {
			byRemote[c.RemoteID] = c
		}

		seen := make(map[string]bool, len(listed))
		for _, c := range listed {
			seen[c.RemoteID] = true
			included := include == nil || include(c)
			old, ok := byRemote[c.RemoteID]
			switch {
			case !ok && !included:
				continue
			case !ok:
				c.AccountID, c.Enabled = accountID, true
				if err := tx.QueryRowContext(ctx, `
					INSERT INTO calendars (account_id, remote_id, display_name, redact, enabled)
					VALUES (?, ?, ?, ?, 1) RETURNING id`,
					accountID, c.RemoteID, c.DisplayName, boolToInt(c.Redact),
				).Scan(&c.ID); err != nil {
					return fmt.Errorf("store: adding calendar %q: %w", c.RemoteID, err)
				}
				ch.Added = append(ch.Added, c)
			case !included:
				n, err := purgeCalendar(ctx, tx, old.ID)
				if err != nil {
					return err
				}
				if old.Enabled || n > 0 {
					purged = purged || n > 0
					old.Enabled = false
					ch.Excluded = append(ch.Excluded, old)
				}
			default:
				if _, err := tx.ExecContext(ctx, `
					UPDATE calendars SET display_name = ?, enabled = 1 WHERE id = ?`,
					c.DisplayName, old.ID); err != nil {
					return fmt.Errorf("store: updating calendar %q: %w", c.RemoteID, err)
				}
				renamed = renamed || old.DisplayName != c.DisplayName
				if !old.Enabled {
					old.DisplayName, old.Enabled = c.DisplayName, true
					ch.Reenabled = append(ch.Reenabled, old)
				}
			}
		}

		if len(listed) > 0 {
			if err := disableUnlisted(ctx, tx, stored, seen, &ch); err != nil {
				return err
			}
		}
		if renamed || len(ch.Reenabled) > 0 || len(ch.Disabled) > 0 || len(ch.Excluded) > 0 {
			return s.BumpChangeSeq(ctx, tx)
		}
		return nil
	})
	if err == nil && purged {
		err = s.checkpointAfterPurge(ctx)
	}
	return ch, err
}

// PurgeExcludedCalendars deletes the events of every stored calendar of an
// account that include rejects, clears its sync state, and disables it, in one
// transaction. It uses only what is stored, so it can run at startup before
// the provider is reachable; re-enabling an included calendar is left to
// ReconcileCalendars, which sees the provider's listing. It returns the
// calendars it changed.
func (s *Store) PurgeExcludedCalendars(ctx context.Context, accountID int64, include func(model.Calendar) bool) ([]model.Calendar, error) {
	var out []model.Calendar
	purged := false
	err := s.WithTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT id, account_id, remote_id, display_name,
			       COALESCE(sync_token, ''), COALESCE(last_sync_at, ''),
			       COALESCE(last_error, ''), redact, enabled
			FROM calendars WHERE account_id = ?`, accountID)
		if err != nil {
			return fmt.Errorf("store: listing calendars for account %d: %w", accountID, err)
		}
		stored, err := scanCalendars(rows)
		if err != nil {
			return err
		}
		for _, c := range stored {
			if include(c) {
				continue
			}
			n, err := purgeCalendar(ctx, tx, c.ID)
			if err != nil {
				return err
			}
			if c.Enabled || n > 0 {
				purged = purged || n > 0
				c.Enabled = false
				out = append(out, c)
			}
		}
		if len(out) > 0 {
			return s.BumpChangeSeq(ctx, tx)
		}
		return nil
	})
	if err == nil && purged {
		err = s.checkpointAfterPurge(ctx)
	}
	return out, err
}

// purgeCalendar deletes every event of a calendar (its occurrences go with
// them by cascade), clears its sync state, and disables it. It returns the
// number of events deleted.
func purgeCalendar(ctx context.Context, tx *sql.Tx, calID int64) (int64, error) {
	res, err := tx.ExecContext(ctx, `DELETE FROM events WHERE calendar_id = ?`, calID)
	if err != nil {
		return 0, fmt.Errorf("store: deleting events of calendar %d: %w", calID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE calendars SET enabled = 0, sync_token = NULL, last_sync_at = NULL, last_error = ''
		WHERE id = ?`, calID); err != nil {
		return 0, fmt.Errorf("store: clearing calendar %d: %w", calID, err)
	}
	return n, nil
}

// checkpointAfterPurge copies the post-delete pages into the database file and
// empties the WAL, which still holds the deleted rows' page images that
// secure_delete does not reach. It is best effort: with a reader active it
// reports busy instead of failing, and the WAL is reused soon anyway.
func (s *Store) checkpointAfterPurge(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		return fmt.Errorf("store: checkpoint after purge: %w", err)
	}
	return nil
}

// disableUnlisted disables every enabled stored calendar missing from seen and
// records it in ch.
func disableUnlisted(ctx context.Context, tx *sql.Tx, stored []model.Calendar, seen map[string]bool, ch *CalendarChanges) error {
	for _, c := range stored {
		if seen[c.RemoteID] || !c.Enabled {
			continue
		}
		if _, err := tx.ExecContext(ctx, `UPDATE calendars SET enabled = 0 WHERE id = ?`, c.ID); err != nil {
			return fmt.Errorf("store: disabling calendar %q: %w", c.RemoteID, err)
		}
		c.Enabled = false
		ch.Disabled = append(ch.Disabled, c)
	}
	return nil
}

// SetAccountsEnabled enables exactly the accounts whose credential_ref is in
// refs (the accounts config includes) and disables the rest, so an account
// removed from config, or left without an email or calendars, stops syncing.
// Every event of a disabled account is deleted and its calendars' sync state
// cleared, so nothing from it stays on disk; the account and calendar rows,
// and its token file, are kept. It returns the refs it disabled. An account
// not yet stored is not created here; "concordiad auth" does that.
func (s *Store) SetAccountsEnabled(ctx context.Context, refs []string) ([]string, error) {
	want := make(map[string]bool, len(refs))
	for _, r := range refs {
		want[r] = true
	}
	var disabled []string
	purged := false
	err := s.WithTx(ctx, func(tx *sql.Tx) error {
		changed := false
		rows, err := tx.QueryContext(ctx, `SELECT id, credential_ref, enabled FROM accounts`)
		if err != nil {
			return fmt.Errorf("store: listing accounts: %w", err)
		}
		type acct struct {
			id      int64
			ref     string
			enabled bool
		}
		var all []acct
		for rows.Next() {
			var a acct
			var en int
			if err := rows.Scan(&a.id, &a.ref, &en); err != nil {
				rows.Close()
				return fmt.Errorf("store: scanning account: %w", err)
			}
			a.enabled = en != 0
			all = append(all, a)
		}
		if err := rows.Close(); err != nil {
			return err
		}
		if err := rows.Err(); err != nil {
			return err
		}

		for _, a := range all {
			if a.enabled == want[a.ref] {
				continue
			}
			if _, err := tx.ExecContext(ctx, `UPDATE accounts SET enabled = ? WHERE id = ?`,
				boolToInt(want[a.ref]), a.id); err != nil {
				return fmt.Errorf("store: setting account %q enabled: %w", a.ref, err)
			}
			if !want[a.ref] {
				disabled = append(disabled, a.ref)
			}
			changed = true
		}

		// Also catches events left by an account disabled before this rule.
		res, err := tx.ExecContext(ctx, `
			DELETE FROM events WHERE calendar_id IN (
				SELECT c.id FROM calendars c JOIN accounts a ON a.id = c.account_id
				WHERE a.enabled = 0)`)
		if err != nil {
			return fmt.Errorf("store: deleting events of disabled accounts: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		purged = n > 0
		if _, err := tx.ExecContext(ctx, `
			UPDATE calendars SET sync_token = NULL, last_sync_at = NULL, last_error = ''
			WHERE account_id IN (SELECT id FROM accounts WHERE enabled = 0)`); err != nil {
			return fmt.Errorf("store: clearing calendars of disabled accounts: %w", err)
		}
		if changed || purged {
			return s.BumpChangeSeq(ctx, tx)
		}
		return nil
	})
	if err == nil && purged {
		err = s.checkpointAfterPurge(ctx)
	}
	return disabled, err
}

// SetCalendarRedact sets a calendar's redact flag and reports whether it
// changed. Normalize redacts new events for a flagged calendar (invariant 8),
// but events stored before the flag was set still hold their detail, so
// turning it on also scrubs every stored event of the calendar, deleted ones
// included: summary becomes model.RedactedSummary, and location and the raw
// payload are cleared. Its occurrences are deleted (they are derived and
// carry the old summary) and the sync token is cleared, so the next sync is a
// full one that rebuilds them. Turning it off only clears the token, so the
// next full sync brings the detail back. All of it runs in one transaction.
func (s *Store) SetCalendarRedact(ctx context.Context, calID int64, on bool) (bool, error) {
	changed := false
	err := s.WithTx(ctx, func(tx *sql.Tx) error {
		var cur int
		err := tx.QueryRowContext(ctx, `SELECT redact FROM calendars WHERE id = ?`, calID).Scan(&cur)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("store: calendar %d: %w", calID, ErrNotFound)
		}
		if err != nil {
			return fmt.Errorf("store: reading redact for calendar %d: %w", calID, err)
		}
		if (cur != 0) == on {
			return nil
		}
		changed = true

		if on {
			if _, err := tx.ExecContext(ctx, `
				UPDATE events SET summary = ?, location = '', raw = NULL
				WHERE calendar_id = ?`, model.RedactedSummary, calID); err != nil {
				return fmt.Errorf("store: scrubbing events of calendar %d: %w", calID, err)
			}
			if _, err := tx.ExecContext(ctx, `
				DELETE FROM occurrences
				WHERE event_id IN (SELECT id FROM events WHERE calendar_id = ?)`, calID); err != nil {
				return fmt.Errorf("store: clearing occurrences of calendar %d: %w", calID, err)
			}
			// Open web views still show the old detail; tell them to refresh.
			if err := s.BumpChangeSeq(ctx, tx); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE calendars SET redact = ?, sync_token = NULL WHERE id = ?`,
			boolToInt(on), calID); err != nil {
			return fmt.Errorf("store: setting redact for calendar %d: %w", calID, err)
		}
		return nil
	})
	if err != nil || !changed || !on {
		return changed, err
	}
	// The WAL still holds the pre-scrub page images, which secure_delete does
	// not reach. A truncating checkpoint copies the scrubbed pages into the
	// database and empties the WAL. It is best effort: with a reader active it
	// reports busy instead of failing, and the WAL is reused soon anyway.
	if _, err := s.db.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		return changed, fmt.Errorf("store: checkpoint after scrubbing calendar %d: %w", calID, err)
	}
	return changed, nil
}

// SetSyncToken records a successful sync of a calendar: the new delta token,
// the sync time, and a cleared error. It takes a transaction because the token
// must be persisted together with the event data it describes (invariant 9).
func (s *Store) SetSyncToken(ctx context.Context, tx *sql.Tx, calID int64, token string, syncedAt time.Time) error {
	_, err := tx.ExecContext(ctx, `
		UPDATE calendars SET sync_token = ?, last_sync_at = ?, last_error = ''
		WHERE id = ?`, token, syncedAt.UTC().Format(timeLayout), calID)
	if err != nil {
		return fmt.Errorf("store: set sync token for calendar %d: %w", calID, err)
	}
	return nil
}

// SetCalendarError records that a calendar's last sync failed. The sync token
// is left in place so the next attempt resumes from the same cursor, and
// last_sync_at is left alone: it is the time of the last successful sync, which
// is what a degraded calendar needs to show. Attempt times are in /metrics.
func (s *Store) SetCalendarError(ctx context.Context, calID int64, msg string) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE calendars SET last_error = ? WHERE id = ?`, msg, calID)
	if err != nil {
		return fmt.Errorf("store: set error for calendar %d: %w", calID, err)
	}
	return nil
}

func scanCalendars(rows *sql.Rows) ([]model.Calendar, error) {
	defer rows.Close()

	var out []model.Calendar
	for rows.Next() {
		var (
			c              model.Calendar
			lastSyncAt     string
			redact, enable int
		)
		if err := rows.Scan(
			&c.ID, &c.AccountID, &c.RemoteID, &c.DisplayName,
			&c.SyncToken, &lastSyncAt, &c.LastError, &redact, &enable,
		); err != nil {
			return nil, fmt.Errorf("store: scan calendar: %w", err)
		}
		if lastSyncAt != "" {
			t, err := time.Parse(timeLayout, lastSyncAt)
			if err != nil {
				return nil, fmt.Errorf("store: parse last_sync_at %q: %w", lastSyncAt, err)
			}
			c.LastSyncAt = t
		}
		c.Redact = redact != 0
		c.Enabled = enable != 0
		out = append(out, c)
	}
	return out, rows.Err()
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// SetAccountPerson records the person config names for the account with
// credential ref, and reports whether it changed. The person is copied into
// every occurrence when the sync pass builds it, so a change clears the
// account's sync tokens: the next pass does a full window sync and rebuilds
// each occurrence with the new name (invariant 6: only the sync pass writes
// occurrences). It returns ErrNotFound if no account has that ref.
func (s *Store) SetAccountPerson(ctx context.Context, ref, person string) (bool, error) {
	changed := false
	err := s.WithTx(ctx, func(tx *sql.Tx) error {
		var id int64
		var cur string
		err := tx.QueryRowContext(ctx, `SELECT id, person FROM accounts WHERE credential_ref = ?`, ref).Scan(&id, &cur)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("store: account %q: %w", ref, ErrNotFound)
		}
		if err != nil {
			return fmt.Errorf("store: account %q: %w", ref, err)
		}
		if cur == person {
			return nil
		}
		if _, err := tx.ExecContext(ctx, `UPDATE accounts SET person = ? WHERE id = ?`, person, id); err != nil {
			return fmt.Errorf("store: setting person of account %q: %w", ref, err)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE calendars SET sync_token = NULL WHERE account_id = ?`, id); err != nil {
			return fmt.Errorf("store: clearing sync tokens of account %q: %w", ref, err)
		}
		changed = true
		return nil
	})
	return changed, err
}
