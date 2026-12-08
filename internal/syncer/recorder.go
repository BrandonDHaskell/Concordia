package syncer

import (
	"time"

	"github.com/bhaskell/Concordia/internal/model"
)

// SyncReport describes one finished sync attempt. It carries no error text:
// a recorder only needs the outcome, and keeping errors out means it cannot
// leak one into a metric label.
type SyncReport struct {
	Calendar model.Calendar
	Account  model.Account
	Full     bool
	OK       bool
	Duration time.Duration
	Result   Result // zero when !OK
	// Failures is the consecutive failure count after this attempt.
	Failures int
	Degraded bool
}

// Recorder receives scheduler outcomes, for metrics. Calls come from every
// calendar's goroutine, so implementations must be safe for concurrent use.
type Recorder interface {
	RecordSync(SyncReport)
	// RecordHold reports that a provider throttled the account for d.
	RecordHold(acct model.Account, d time.Duration)
}

type nopRecorder struct{}

func (nopRecorder) RecordSync(SyncReport)                   {}
func (nopRecorder) RecordHold(model.Account, time.Duration) {}
