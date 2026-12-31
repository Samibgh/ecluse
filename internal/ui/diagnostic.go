package ui

import (
	"context"
	"net/http"
	"sync"
	"time"

	"github.com/Samibgh/ecluse/internal/auth"
	"github.com/Samibgh/ecluse/internal/doctor"
)

const (
	diagInterval = time.Minute
	// diagTimeout bounds one run: sources attach within two minutes at most.
	diagTimeout = 3 * time.Minute
)

// diagState holds the last diagnostic report, in memory only, and enforces
// one run at a time and at most one per minute.
type diagState struct {
	mu      sync.Mutex
	running bool
	started time.Time
	last    *doctor.Report
	ranAt   time.Time
}

type diagData struct {
	Available bool
	Report    *doctor.Report
	RanAt     string
	Error     string
}

func (u *ui) diagData() diagData {
	u.diag.mu.Lock()
	defer u.diag.mu.Unlock()
	d := diagData{Available: u.d.Doctor != nil, Report: u.diag.last}
	if u.diag.last != nil {
		d.RanAt = u.diag.ranAt.UTC().Format(time.DateTime)
	}
	return d
}

func (u *ui) diagnostic(w http.ResponseWriter, _ *http.Request, p auth.Principal) {
	u.render(w, http.StatusOK, "diagnostic", p, u.diagData())
}

func (u *ui) runDiagnostic(w http.ResponseWriter, r *http.Request, p auth.Principal) {
	if u.d.Doctor == nil {
		u.render(w, http.StatusServiceUnavailable, "diagnostic", p, u.diagData())
		return
	}
	u.diag.mu.Lock()
	if u.diag.running || (!u.diag.started.IsZero() && time.Since(u.diag.started) < diagInterval) {
		u.diag.mu.Unlock()
		d := u.diagData()
		d.Error = "a diagnostic ran less than a minute ago: wait before running it again"
		w.Header().Set("Retry-After", "60")
		u.render(w, http.StatusTooManyRequests, "diagnostic", p, d)
		return
	}
	u.diag.running, u.diag.started = true, time.Now()
	u.diag.mu.Unlock()
	// Cleared however the run ends, a panic included; the per-minute limit
	// still counts from started.
	defer func() {
		u.diag.mu.Lock()
		u.diag.running = false
		u.diag.mu.Unlock()
	}()

	// The server's write timeout follows the query timeout: extend it for
	// this response (unsupported writers, as in tests, keep their own).
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(diagTimeout + 30*time.Second))
	// The run outlives a closed browser tab, within its own time limit.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), diagTimeout)
	rep := u.d.Doctor(ctx)
	cancel()
	u.log.Info("diagnostic run", "subject", p.Subject, "ok", rep.OK)

	u.diag.mu.Lock()
	u.diag.last, u.diag.ranAt = &rep, time.Now()
	u.diag.mu.Unlock()
	u.render(w, http.StatusOK, "diagnostic", p, u.diagData())
}
