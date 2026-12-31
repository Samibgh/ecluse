package engine

import (
	"context"
	"database/sql"
	"os"
	"sync"
	"time"
)

// generation is one DuckDB database with every source attached and the
// sandbox locked. It is never changed afterwards: a new token means a new
// generation, and the old one closes when its last query ends.
type generation struct {
	n       int
	db      *sql.DB
	dir     string          // private spill directory, "" when none
	tokens  []tokenSpan     // OAuth sources only
	onClose func(n int)     // optional
	closed  chan struct{}   // closed once the database is
	ctx     context.Context // ends every query of the generation when the engine closes
	once    sync.Once

	mu      sync.Mutex
	refs    int
	retired bool
	blocked int      // queries given up, still inside DuckDB
	held    []func() // returns the connection slots some of them keep

	since time.Time // when it became the current one; for maintain only
	used  int64     // memory, read when it was replaced while blocked; likewise
}

// tokenSpan is the lifetime of the token a source is attached with.
type tokenSpan struct{ issued, expires time.Time }

// acquire registers a running query; false when the generation is retired.
func (g *generation) acquire() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.retired {
		return false
	}
	g.refs++
	return true
}

func (g *generation) release() {
	g.mu.Lock()
	g.refs--
	last := g.retired && g.refs == 0
	g.mu.Unlock()
	if last {
		go g.close() // not at the expense of the caller's answer
	}
}

// retire refuses new queries and closes the database once the running ones
// are done.
func (g *generation) retire() {
	g.mu.Lock()
	g.retired = true
	idle := g.refs == 0
	held := g.held
	g.held = nil
	g.mu.Unlock()
	for _, free := range held { // the next generation needs them
		free()
	}
	if idle {
		go g.close()
	}
}

// giveUp records a query still inside DuckDB after its deadline. Its slot is
// returned at once, for up to limit queries; beyond that it is kept until the
// query ends or the generation is replaced, so that they cannot pile up.
func (g *generation) giveUp(free func(), limit int) {
	g.mu.Lock()
	g.blocked++
	keep := !g.retired && g.blocked > limit
	if keep {
		g.held = append(g.held, free)
	}
	g.mu.Unlock()
	if !keep {
		free()
	}
}

// unblocked records the end of a query given up.
func (g *generation) unblocked() {
	g.mu.Lock()
	g.blocked--
	g.mu.Unlock()
}

func (g *generation) isBlocked() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.blocked > 0
}

func (g *generation) isRetired() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.retired
}

func (g *generation) close() {
	g.once.Do(func() {
		_ = g.db.Close()
		if g.dir != "" {
			_ = os.RemoveAll(g.dir)
		}
		if g.onClose != nil {
			g.onClose(g.n)
		}
		close(g.closed)
	})
}

// validUntil is when the first token enters its expiry margin; zero when the
// generation uses no expiring token.
func (g *generation) validUntil() time.Time {
	var first time.Time
	for _, t := range g.tokens {
		if end := t.expires.Add(-expiryMargin); first.IsZero() || end.Before(first) {
			first = end
		}
	}
	return first
}

func (g *generation) valid(now time.Time) bool {
	for _, t := range g.tokens {
		if !BeforeDeadline(now, t.expires.Add(-expiryMargin)) {
			return false
		}
	}
	return true
}

// due reports whether 75 % of the lifetime of one of its tokens has elapsed,
// or the generation can no longer serve (a token of less than four minutes).
func (g *generation) due(now time.Time) bool {
	if !g.valid(now) {
		return true
	}
	for _, t := range g.tokens {
		if !BeforeDeadline(now, t.issued.Add(t.expires.Sub(t.issued)*3/4)) {
			return true
		}
	}
	return false
}
