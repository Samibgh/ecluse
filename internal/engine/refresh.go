package engine

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/Samibgh/ecluse/internal/config"
	"github.com/Samibgh/ecluse/internal/dbxoauth"
)

// expiryMargin is how long before its expiry a token stops being trusted.
const expiryMargin = time.Minute

// BeforeDeadline reports whether now is before deadline on both clocks.
// Times from time.Now carry a monotonic reading, which Before uses alone;
// that clock stops while the host is suspended, so a token could look valid
// after a resume. The wall clock is checked too: whichever says "expired"
// wins (fail closed).
func BeforeDeadline(now, deadline time.Time) bool {
	return now.Before(deadline) && now.Round(0).Before(deadline.Round(0))
}

// fetchOAuthToken is the default token source: the client credentials named
// by the source, sent to the workspace's own token endpoint.
func fetchOAuthToken(secret SecretFunc, hc *http.Client, now func() time.Time) func(context.Context, config.SourceConfig) (dbxoauth.Token, error) {
	return func(ctx context.Context, s config.SourceConfig) (dbxoauth.Token, error) {
		id, err := secret(s.OAuth.ClientIDEnv)
		if err != nil {
			return dbxoauth.Token{}, err
		}
		sec, err := secret(s.OAuth.ClientSecretEnv)
		if err != nil {
			return dbxoauth.Token{}, err
		}
		return dbxoauth.Fetch(ctx, hc, s.Endpoint, id, sec, s.OAuth.Scope, now())
	}
}

// resolveToken returns the token to attach s with: the static token for a
// token_env source (zero Token), a freshly fetched one for an OAuth source.
func (e *Embedded) resolveToken(ctx context.Context, s config.SourceConfig) (string, dbxoauth.Token, error) {
	if !s.UsesOAuth() {
		tok, err := e.secret(s.TokenEnv)
		return tok, dbxoauth.Token{}, err
	}
	tok, err := e.opts.fetchToken(ctx, s)
	if err != nil {
		return "", dbxoauth.Token{}, err
	}
	return tok.AccessToken, tok, nil
}

// rememberToken records a token for redaction until it expires: it stays
// valid at Databricks even when its generation is closed or never served.
func (e *Embedded) rememberToken(tok dbxoauth.Token) {
	e.stateMu.Lock()
	defer e.stateMu.Unlock()
	now := e.opts.now()
	for t, end := range e.tokens {
		if !now.Before(end) {
			delete(e.tokens, t)
		}
	}
	if tok.AccessToken != "" {
		e.tokens[tok.AccessToken] = tok.ExpiresAt
	}
}

// knownTokens returns every OAuth token that may still be valid.
func (e *Embedded) knownTokens() []string {
	e.stateMu.Lock()
	defer e.stateMu.Unlock()
	out := make([]string, 0, len(e.tokens))
	for t := range e.tokens {
		out = append(out, t)
	}
	return out
}

// scrubTokens removes the known OAuth tokens from err's text. errors.Is and
// errors.As (*SQLError) keep working; the original error is never exposed.
func (e *Embedded) scrubTokens(err error) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	clean := msg
	for _, t := range e.knownTokens() {
		clean = strings.ReplaceAll(clean, t, "***")
	}
	if clean == msg {
		return err
	}
	var se *SQLError
	if errors.As(err, &se) {
		return &SQLError{Msg: clean, Err: &scrubbedError{msg: clean, orig: se.Err}}
	}
	return &scrubbedError{msg: clean, orig: err}
}

// scrubbedError carries a redacted message; Is consults the original error
// so sentinel checks still work, but there is no Unwrap to reach its text.
type scrubbedError struct {
	msg  string
	orig error
}

func (s *scrubbedError) Error() string        { return s.msg }
func (s *scrubbedError) Is(target error) bool { return errors.Is(s.orig, target) }

// blockedDelay is how long a blocked generation serves before it is replaced,
// n others being still blocked: the source may be silent for long.
func blockedDelay(first time.Duration, n int) time.Duration {
	if n > 10 {
		return maxBlockedDelay
	}
	return min(first<<n, maxBlockedDelay)
}

// memoryUsed asks DuckDB, spill files included; -1 when it does not answer.
func memoryUsed(g *generation) int64 {
	ch := make(chan int64, 1)
	go func() {
		n := int64(-1)
		ctx, cancel := context.WithTimeout(g.ctx, time.Second)
		defer cancel()
		if !g.acquire() {
			ch <- n
			return
		}
		defer g.release()
		if err := g.db.QueryRowContext(ctx, "SELECT coalesce(sum(memory_usage_bytes + temporary_storage_bytes), 0)::BIGINT FROM duckdb_memory()").Scan(&n); err != nil {
			n = -1
		}
		ch <- n
	}()
	select {
	case n := <-ch:
		return n
	case <-time.After(2 * time.Second):
		return -1
	}
}

// blocked reports whether g must be replaced because queries given up are
// still inside it. Such databases stay open: besides their number, the memory
// they use together is bounded by memory_limit, one of them being always
// accepted.
func (e *Embedded) blocked(g *generation) bool {
	if !g.isBlocked() {
		return false
	}
	var n int
	var used int64
	e.stateMu.Lock()
	for _, o := range e.live {
		if o != g && o.isRetired() && o.isBlocked() {
			n++
			used += o.used
		}
	}
	e.stateMu.Unlock()
	if n >= maxBlocked || time.Since(g.since) < blockedDelay(e.opts.blockedRetry, n) {
		return false
	}
	limit, err := config.ParseSize(e.cfg.MemoryLimit)
	if g.used = e.opts.memory(g); g.used < 0 {
		g.used = limit
	}
	return n == 0 || err == nil && used+g.used <= limit
}

// maintain opens the first generation, then replaces it when a token is due
// or when it is blocked, trying again every retryInterval. base is the
// database whose extensions are already loaded.
func (e *Embedded) maintain(ctx context.Context, base *generation) {
	defer e.wg.Done()
	t := time.NewTicker(e.opts.retryInterval)
	defer t.Stop()
	for {
		if cur := e.cur.Load(); cur == nil || cur.due(e.opts.now()) || e.blocked(cur) {
			if !e.renew(ctx, cur, base) { // the other engine is renewing
				select {
				case <-ctx.Done():
					return
				case <-time.After(e.opts.gateRetry):
				}
				continue
			}
			base = nil
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// renew opens a generation and makes it the current one; on failure the
// previous one keeps serving until its tokens expire. With a RenewGate, only
// one engine has two generations at a time: the gate is held until the old
// one is closed, and renew returns false when it is busy. An engine that can
// no longer answer does not wait for it.
func (e *Embedded) renew(ctx context.Context, old, base *generation) bool {
	gate := e.opts.RenewGate
	if old == nil || !e.Ready() {
		gate = nil
	}
	if gate != nil && !gate.TryLock() {
		return false
	}
	start := time.Now()
	next, err := e.openBounded(ctx, base)
	if err == nil && !next.valid(e.opts.now()) {
		next.retire()
		err = errors.New("a token expired while the sources were attaching")
	}
	if ctx.Err() != nil {
		if next != nil {
			next.retire()
		}
		if gate != nil {
			gate.Unlock()
		}
		return true
	}
	if old != nil && e.opts.OnRenewal != nil {
		e.opts.OnRenewal(err == nil)
	}
	if err != nil {
		if gate != nil {
			gate.Unlock()
		}
		e.stateMu.Lock()
		if e.lastFailure != FailureDenied { // a refusal stands until a success
			e.lastFailure = FailureOf(err)
		}
		e.stateMu.Unlock()
		e.log.Error("attaching the sources failed, will retry", "engine", e.opts.Name, "serving", e.Ready(),
			"error", e.redactAll(err.Error()))
		return true
	}
	e.stateMu.Lock()
	e.lastFailure = FailureOther
	e.stateMu.Unlock()
	next.since = time.Now()
	e.cur.Store(next)
	if old == nil {
		e.log.Info("sources attached", "engine", e.opts.Name, "duration", time.Since(start).String())
		return true
	}
	blocked := old.isBlocked()
	old.retire()
	if blocked {
		e.log.Warn("a query is still blocked on a silent source, its database was replaced", "engine", e.opts.Name)
	} else {
		e.log.Info("token renewed", "engine", e.opts.Name, "duration", time.Since(start).String())
	}
	if gate != nil {
		go func() {
			defer gate.Unlock()
			if e.cfg.QueryTimeout <= 0 {
				<-old.closed
				return
			}
			// Past this, only queries blocked inside DuckDB are left.
			select {
			case <-old.closed:
			case <-time.After(e.cfg.QueryTimeout + e.opts.queryGrace):
			}
		}()
	}
	return true
}

// openBounded is open with a deadline that holds even when DuckDB ignores
// its context: an ATTACH on an unreachable endpoint was seen to block for two
// minutes. Such an attempt is given up and cleans up after itself whenever it
// ends; at most maxAbandoned of them exist at a time.
func (e *Embedded) openBounded(ctx context.Context, base *generation) (*generation, error) {
	if e.abandoned.Load() >= maxAbandoned {
		return nil, fmt.Errorf("%w: earlier attempts are still blocked", ErrTimeout)
	}
	type result struct {
		g   *generation
		err error
	}
	ch := make(chan result, 1)
	go func() {
		g, err := e.open(ctx, base)
		ch <- result{g, err}
	}()
	limit := time.NewTimer(e.opts.attachTimeout*time.Duration(max(1, len(e.sources))) + e.opts.openGrace)
	defer limit.Stop()
	var err error
	select {
	case r := <-ch:
		return r.g, r.err
	case <-limit.C:
		err = fmt.Errorf("%w: attaching the sources did not return", ErrTimeout)
	case <-ctx.Done():
		err = ctx.Err()
	}
	e.abandoned.Add(1)
	go func() {
		if r := <-ch; r.g != nil {
			r.g.retire()
		}
		e.abandoned.Add(-1)
	}()
	return nil, err
}

// open builds a complete generation: fresh tokens, every source attached
// (the attach runs a control query), then the sandbox. It is all or nothing.
func (e *Embedded) open(ctx context.Context, base *generation) (*generation, error) {
	g := base
	if g == nil {
		var err error
		if g, err = e.newBase(ctx); err != nil {
			return nil, err
		}
	}
	err := withConn(ctx, g.db, func(conn *sql.Conn) error {
		for _, s := range e.sources {
			if err := e.attachOne(ctx, conn, g, s); err != nil {
				return fmt.Errorf("source %s: %w", s.Name, err)
			}
		}
		cfg := e.cfg
		cfg.TempDir = g.dir
		if err := lockdown(ctx, conn, cfg, e.sources); err != nil {
			return fmt.Errorf("engine: lockdown: %w", err)
		}
		return nil
	})
	if err != nil {
		g.retire()
		return nil, err
	}
	return g, nil
}

// attachOne resolves the source's token and attaches it, within the attach
// timeout.
func (e *Embedded) attachOne(ctx context.Context, conn *sql.Conn, g *generation, s config.SourceConfig) error {
	actx, cancel := context.WithTimeout(ctx, e.opts.attachTimeout)
	defer cancel()
	issued := e.opts.now()
	token, tok, err := e.resolveToken(actx, s)
	if err != nil {
		return err
	}
	if s.UsesOAuth() {
		e.rememberToken(tok) // redact it even if the attach fails
		g.tokens = append(g.tokens, tokenSpan{issued: issued, expires: tok.ExpiresAt})
	}
	if err := e.opts.attach(actx, conn, s, token); err != nil {
		if errors.Is(actx.Err(), context.DeadlineExceeded) {
			return fmt.Errorf("%w: %v", ErrTimeout, err)
		}
		return err
	}
	return nil
}
