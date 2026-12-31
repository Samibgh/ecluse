package engine

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	duckdb "github.com/duckdb/duckdb-go/v2" // also registers the "duckdb" driver

	"github.com/Samibgh/ecluse/internal/config"
	"github.com/Samibgh/ecluse/internal/dbxoauth"
)

const (
	defaultRetryInterval = 30 * time.Second
	defaultAttachTimeout = 30 * time.Second
	defaultOpenGrace     = 5 * time.Second
	closeTimeout         = 5 * time.Second
	defaultQueryGrace    = 2 * time.Second
	defaultGateRetry     = time.Second
	defaultBlockedRetry  = 30 * time.Second
	maxBlockedDelay      = 15 * time.Minute
	defaultName          = "dashboards"

	// maxAbandoned bounds the attach attempts given up but still blocked
	// inside DuckDB.
	maxAbandoned = 3

	// maxBlocked bounds the databases replaced because a query blocked them;
	// they cannot be closed before it ends.
	maxBlocked = 8
)

// Options tells apart and coordinates the engines of one process.
type Options struct {
	Name      string        // "dashboards" when empty; in logs and spill directory names
	QueueWait time.Duration // longest wait for a connection; 0 waits up to the query timeout
	RenewGate *sync.Mutex   // shared by engines that must not renew at the same time; may be nil
	OnRenewal func(ok bool) // called after each renewal attempt; may be nil
}

// embeddedOpts holds the replaceable hooks; tests set them before any
// attach runs. Zero values select the real implementations.
type embeddedOpts struct {
	Options
	retryInterval  time.Duration
	attachTimeout  time.Duration // per attach attempt and source; default 30s
	attach         func(ctx context.Context, conn *sql.Conn, s config.SourceConfig, token string) error
	loadExtensions func(ctx context.Context, conn *sql.Conn, dir string) error
	fetchToken     func(ctx context.Context, s config.SourceConfig) (dbxoauth.Token, error)
	now            func() time.Time
	openGrace      time.Duration             // added to the attach timeouts before giving an attempt up
	queryGrace     time.Duration             // added to a query's deadline before giving it up
	gateRetry      time.Duration             // between two tries of a busy RenewGate
	blockedRetry   time.Duration             // least age of a blocked generation before it is replaced
	memory         func(g *generation) int64 // bytes used by a generation
	onQuery        func(sql string)          // before DuckDB runs a statement; optional
	onOpen         func(n int)               // a generation exists; optional
	onClose        func(n int)               // a generation is closed; optional
}

// Embedded is an Engine backed by an in-process DuckDB. It answers from its
// current generation and replaces it, without a pause, to renew tokens.
type Embedded struct {
	cfg     config.EngineConfig
	sources []config.SourceConfig
	secret  SecretFunc
	log     *slog.Logger
	opts    embeddedOpts

	cur    atomic.Pointer[generation] // nil until the first one is ready
	slots  chan struct{}              // one per allowed concurrent query; nil when unlimited
	bg     context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	seq       atomic.Int32
	abandoned atomic.Int32 // attach attempts given up, still blocked inside DuckDB

	stateMu     sync.Mutex
	tokens      map[string]time.Time // OAuth tokens that may still be valid, with their expiry
	lastFailure Failure              // of the last attempt; FailureOther after a success
	live        []*generation        // every generation not closed yet
}

var _ Engine = (*Embedded)(nil)

// OpenEmbedded opens the engine. Extensions are loaded only when sources are
// configured, and a failure to load them is returned. A source that fails to
// attach does not abort start-up: Ready stays false and attaching is retried
// every 30 s. A generation serves only once every source is attached and the
// sandbox applied. Secret values are obtained through secret, also to redact
// them from logged attach errors. cfg.TempDir must have been prepared with
// PrepareTempDir when it can hold files of an earlier run.
func OpenEmbedded(ctx context.Context, cfg config.EngineConfig, sources []config.SourceConfig, secret SecretFunc, log *slog.Logger, o Options) (*Embedded, error) {
	return openEmbedded(ctx, cfg, sources, secret, log, embeddedOpts{Options: o})
}

func openEmbedded(ctx context.Context, cfg config.EngineConfig, sources []config.SourceConfig, secret SecretFunc, log *slog.Logger, opts embeddedOpts) (*Embedded, error) {
	if opts.retryInterval == 0 {
		opts.retryInterval = defaultRetryInterval
	}
	if opts.attachTimeout == 0 {
		opts.attachTimeout = defaultAttachTimeout
	}
	if opts.attach == nil {
		opts.attach = attachSource(secret)
	}
	if opts.now == nil {
		opts.now = time.Now
	}
	if opts.fetchToken == nil {
		opts.fetchToken = fetchOAuthToken(secret, dbxoauth.NewHTTPClient(), opts.now)
	}
	if opts.loadExtensions == nil {
		opts.loadExtensions = loadExtensions
	}
	if opts.openGrace == 0 {
		opts.openGrace = defaultOpenGrace
	}
	if opts.queryGrace == 0 {
		opts.queryGrace = defaultQueryGrace
	}
	if opts.gateRetry == 0 {
		opts.gateRetry = defaultGateRetry
	}
	if opts.blockedRetry == 0 {
		opts.blockedRetry = defaultBlockedRetry
	}
	if opts.memory == nil {
		opts.memory = memoryUsed
	}
	if opts.Name == "" {
		opts.Name = defaultName
	}
	if err := prepareTempDir(cfg.TempDir); err != nil {
		return nil, err
	}
	bg, cancel := context.WithCancel(context.Background())
	e := &Embedded{cfg: cfg, sources: sources, secret: secret, log: log, opts: opts, bg: bg, cancel: cancel,
		tokens: map[string]time.Time{}}
	if cfg.MaxConnections > 0 {
		e.slots = make(chan struct{}, cfg.MaxConnections)
	}
	base, err := e.newBase(ctx)
	if err != nil {
		cancel()
		return nil, err
	}
	if len(sources) > 0 {
		// Never block start-up on the catalogs: the first attach attempt runs
		// in the background at once, and Ready stays false until it succeeds.
		e.wg.Add(1)
		go e.maintain(bg, base)
		return e, nil
	}
	g, err := e.open(ctx, base)
	if err != nil {
		cancel()
		return nil, err
	}
	e.cur.Store(g)
	return e, nil
}

// newBase opens an empty database with the extensions loaded.
func (e *Embedded) newBase(ctx context.Context) (*generation, error) {
	n := int(e.seq.Add(1))
	dir, err := makeGenDir(e.cfg.TempDir, e.opts.Name, n)
	if err != nil {
		return nil, err
	}
	db, err := sql.Open("duckdb", "")
	if err != nil {
		if dir != "" {
			_ = os.RemoveAll(dir)
		}
		return nil, fmt.Errorf("engine: open: %w", err)
	}
	if e.cfg.MaxConnections > 0 {
		// As many again for queries given up but still blocked (see run), and
		// one for internal queries.
		db.SetMaxOpenConns(2*e.cfg.MaxConnections + 1)
	}
	g := &generation{n: n, db: db, dir: dir, onClose: e.opts.onClose, closed: make(chan struct{}), ctx: e.bg}
	e.track(g)
	if e.opts.onOpen != nil {
		e.opts.onOpen(n)
	}
	if len(e.sources) > 0 {
		if err := withConn(ctx, db, func(conn *sql.Conn) error {
			return e.opts.loadExtensions(ctx, conn, e.cfg.ExtensionDir)
		}); err != nil {
			g.close()
			return nil, fmt.Errorf("engine: load extensions: %w", err)
		}
	}
	return g, nil
}

// track remembers g until it is closed, for Close.
func (e *Embedded) track(g *generation) {
	e.stateMu.Lock()
	defer e.stateMu.Unlock()
	e.live = slices.DeleteFunc(e.live, func(g *generation) bool {
		select {
		case <-g.closed:
			return true
		default:
			return false
		}
	})
	e.live = append(e.live, g)
}

func withConn(ctx context.Context, db *sql.DB, f func(*sql.Conn) error) error {
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	return f(conn)
}

// redactAll is redact for every source.
func (e *Embedded) redactAll(msg string) string {
	for _, s := range e.sources {
		msg = e.redact(msg, s)
	}
	return msg
}

// redact masks every secret value of the source in msg, OAuth access
// tokens included.
func (e *Embedded) redact(msg string, s config.SourceConfig) string {
	for _, tok := range e.knownTokens() {
		msg = strings.ReplaceAll(msg, tok, "***")
	}
	for _, env := range secretEnvNames(s) {
		if env == "" {
			continue
		}
		if v, err := e.secret(env); err == nil && v != "" {
			msg = strings.ReplaceAll(msg, v, "***")
		}
	}
	return msg
}

// Ready reports whether a generation is serving and all its tokens are
// outside their expiry margin.
func (e *Embedded) Ready() bool {
	g := e.cur.Load()
	return g != nil && e.bg.Err() == nil && g.valid(e.opts.now())
}

// Health is Ready with the cause: the class of the last failed attempt, or
// FailureOther when none failed (the host was suspended, for instance). A
// refusal is not replaced by a later outage: only a success ends it. The
// cause is also given while ready: a renewal may be failing.
func (e *Embedded) Health() Health {
	g := e.cur.Load()
	ready := e.Ready()
	e.stateMu.Lock()
	defer e.stateMu.Unlock()
	h := Health{Ready: ready, EverReady: g != nil, Cause: e.lastFailure}
	if g != nil && !ready {
		h.Since = g.validUntil()
	}
	return h
}

// Close cancels the running queries and closes every generation. It does not
// wait for an attach attempt blocked inside DuckDB, but removes its directory.
func (e *Embedded) Close() error {
	e.cancel()
	e.wg.Wait()
	defer e.removeDirs()
	if g := e.cur.Load(); g != nil {
		g.retire()
	}
	e.stateMu.Lock()
	open := slices.Clone(e.live)
	e.stateMu.Unlock()
	if e.abandoned.Load() > 0 {
		open = slices.DeleteFunc(open, func(g *generation) bool { return !g.isRetired() })
	}
	limit := time.After(closeTimeout)
	for _, g := range open {
		select {
		case <-g.closed:
		case <-limit:
			return errors.New("engine: queries still running at close")
		}
	}
	return nil
}

// admission is what a running query holds: a connection slot and a reference
// on its generation.
type admission struct {
	e      *Embedded
	g      *generation
	ctx    context.Context // query timeout; also ends when the engine closes
	cancel context.CancelFunc
	free   func() // returns the connection slot; only the first call counts
	end    func() // gives everything back; called once, when DuckDB is done
}

func (e *Embedded) removeDirs() {
	e.stateMu.Lock()
	defer e.stateMu.Unlock()
	for _, g := range e.live {
		if g.dir != "" {
			_ = os.RemoveAll(g.dir)
		}
	}
}

// begin admits a query: it takes a connection slot, then a reference on the
// current generation.
func (e *Embedded) begin(ctx context.Context, internal bool) (*admission, error) {
	if !e.Ready() {
		return nil, e.notReady()
	}
	a := &admission{e: e, free: func() {}}
	if e.cfg.QueryTimeout > 0 {
		a.ctx, a.cancel = context.WithTimeout(ctx, e.cfg.QueryTimeout)
	} else {
		a.ctx, a.cancel = context.WithCancel(ctx)
	}
	if e.slots != nil && !internal {
		if err := e.takeSlot(a.ctx); err != nil {
			a.cancel()
			return nil, err
		}
		a.free = sync.OnceFunc(func() { <-e.slots })
	}
	for {
		if !e.Ready() { // checked again: the wait may have been long
			a.free()
			a.cancel()
			return nil, e.notReady()
		}
		if a.g = e.cur.Load(); a.g.acquire() {
			break
		}
	}
	stop := context.AfterFunc(a.g.ctx, a.cancel)
	a.end = func() {
		stop()
		a.cancel()
		a.g.release()
		a.free()
	}
	return a, nil
}

// run calls f, which talks to DuckDB, and returns at the latest shortly after
// the query's deadline: DuckDB was seen to ignore it for minutes when the
// catalog or the storage accepts a connection then goes silent. A query given
// up keeps its generation open until it ends; maintain replaces that generation,
// because DuckDB may hold locks the other queries need.
func run[T any](a *admission, f func(context.Context) (T, error)) (T, error) {
	type result struct {
		v   T
		err error
	}
	var (
		e       = a.e
		ch      = make(chan result, 1)
		mu      sync.Mutex // guards the two below
		ended   bool
		givenUp bool
	)
	go func() {
		var r result
		defer func() {
			if p := recover(); p != nil { // here it would stop the process
				r = result{err: fmt.Errorf("engine: query panicked: %v", p)}
			}
			mu.Lock()
			ended = true
			if givenUp {
				a.g.unblocked()
			}
			a.end()
			mu.Unlock()
			ch <- r
		}()
		r.v, r.err = f(a.ctx)
	}()
	select {
	case r := <-ch:
		return r.v, r.err
	case <-a.ctx.Done():
	}
	grace := time.NewTimer(e.opts.queryGrace)
	defer grace.Stop()
	select {
	case r := <-ch:
		return r.v, r.err
	case <-grace.C:
	}
	mu.Lock()
	if !ended {
		givenUp = true
		a.g.giveUp(a.free, cap(e.slots))
	}
	mu.Unlock()
	var none T
	return none, mapErr(a.ctx, a.ctx.Err())
}

func (e *Embedded) notReady() error { return &NotReadyError{Cause: e.Health().Cause} }

type queueStart struct{}

// ShareQueueWait makes the statements run with the returned context share one
// QueueWait, counted from now, instead of waiting that long each.
func ShareQueueWait(ctx context.Context) context.Context {
	return context.WithValue(ctx, queueStart{}, time.Now())
}

func (e *Embedded) takeSlot(ctx context.Context) error {
	select {
	case e.slots <- struct{}{}:
		return nil
	default:
	}
	var expired <-chan time.Time
	if wait := e.opts.QueueWait; wait > 0 {
		if start, ok := ctx.Value(queueStart{}).(time.Time); ok {
			wait -= time.Since(start)
		}
		t := time.NewTimer(wait)
		defer t.Stop()
		expired = t.C
	}
	select {
	case e.slots <- struct{}{}:
		return nil
	case <-expired:
		return ErrBusy
	case <-e.bg.Done():
		return e.notReady()
	case <-ctx.Done():
		return mapErr(ctx, ctx.Err())
	}
}

// mapErr turns a deadline expiry into ErrTimeout.
func mapErr(ctx context.Context, err error) error {
	if err != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return fmt.Errorf("%w: %v", ErrTimeout, err)
	}
	return classify(err)
}

// userErrorTypes are the DuckDB error classes caused by the statement itself.
var userErrorTypes = map[duckdb.ErrorType]bool{
	duckdb.ErrorTypeParser:               true,
	duckdb.ErrorTypeSyntax:               true,
	duckdb.ErrorTypeBinder:               true,
	duckdb.ErrorTypeCatalog:              true,
	duckdb.ErrorTypeConversion:           true,
	duckdb.ErrorTypeInvalidInput:         true,
	duckdb.ErrorTypeOutOfRange:           true,
	duckdb.ErrorTypeDivideByZero:         true,
	duckdb.ErrorTypeMismatchType:         true,
	duckdb.ErrorTypeInvalidType:          true,
	duckdb.ErrorTypeParameterNotResolved: true,
	duckdb.ErrorTypeParameterNotAllowed:  true,
}

// classify wraps statement mistakes in a *SQLError and leaves every other
// error untouched.
func classify(err error) error {
	var de *duckdb.Error
	if errors.As(err, &de) && userErrorTypes[de.Type] {
		return &SQLError{Msg: de.Error(), Err: err}
	}
	return err
}

func (e *Embedded) Query(ctx context.Context, q Query) (*Result, error) {
	a, err := e.begin(ctx, q.Internal)
	if err != nil {
		return nil, err
	}
	return run(a, func(ctx context.Context) (*Result, error) { return e.query(ctx, a.g, q) })
}

func (e *Embedded) query(ctx context.Context, g *generation, q Query) (*Result, error) {
	if e.opts.onQuery != nil {
		e.opts.onQuery(q.SQL)
	}
	rows, err := g.db.QueryContext(ctx, q.SQL, q.Args...)
	if err != nil {
		return nil, e.scrubTokens(mapErr(ctx, err))
	}
	defer func() { _ = rows.Close() }()

	types, err := rows.ColumnTypes()
	if err != nil {
		return nil, e.scrubTokens(mapErr(ctx, err))
	}
	res := &Result{Columns: make([]Column, len(types))}
	for i, ct := range types {
		res.Columns[i] = Column{Name: ct.Name(), Type: ct.DatabaseTypeName()}
	}
	for rows.Next() {
		if q.MaxRows > 0 && len(res.Rows) >= q.MaxRows {
			return nil, ErrTooManyRows
		}
		vals := make([]any, len(types))
		ptrs := make([]any, len(types))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, e.scrubTokens(mapErr(ctx, err))
		}
		res.Rows = append(res.Rows, vals)
	}
	if err := rows.Err(); err != nil {
		return nil, e.scrubTokens(mapErr(ctx, err))
	}
	return res, nil
}

func (e *Embedded) Prepare(ctx context.Context, query string) error {
	a, err := e.begin(ctx, false)
	if err != nil {
		return err
	}
	_, err = run(a, func(ctx context.Context) (struct{}, error) {
		if e.opts.onQuery != nil {
			e.opts.onQuery(query)
		}
		stmt, err := a.g.db.PrepareContext(ctx, query)
		if err != nil {
			return struct{}{}, e.scrubTokens(mapErr(ctx, err))
		}
		return struct{}{}, stmt.Close()
	})
	return err
}

// Catalog lists the tables of the configured sources only, under the names
// an analyst can query (<source>.<schema>.<table>). The Unity Catalog
// extension also registers internal databases (__unity_catalog_internal_*)
// that the guard refuses and that must not be exposed.
func (e *Embedded) Catalog(ctx context.Context) ([]CatalogEntry, error) {
	if len(e.sources) == 0 {
		return nil, nil
	}
	names := make([]string, len(e.sources))
	for i, s := range e.sources {
		names[i] = quoteLit(s.Name)
	}
	res, err := e.Query(ctx, Query{SQL: `SELECT database_name, schema_name, table_name, column_name, data_type
FROM duckdb_columns()
WHERE NOT internal AND database_name IN (` + strings.Join(names, ", ") + `)
ORDER BY database_name, schema_name, table_name, column_index`})
	if err != nil {
		return nil, err
	}
	return buildCatalog(res.Rows), nil
}

// buildCatalog groups (database, schema, table, column, type) rows, which
// arrive ordered, into entries. A malformed row (NULL or non-string cell) is
// skipped rather than trusted.
func buildCatalog(rows [][]any) []CatalogEntry {
	var out []CatalogEntry
	for _, r := range rows {
		if len(r) < 5 {
			continue
		}
		c, ok1 := r[0].(string)
		s, ok2 := r[1].(string)
		t, ok3 := r[2].(string)
		cn, ok4 := r[3].(string)
		ct, ok5 := r[4].(string)
		if !ok1 || !ok2 || !ok3 || !ok4 || !ok5 {
			continue
		}
		col := Column{Name: cn, Type: ct}
		if n := len(out); n > 0 && out[n-1].Catalog == c && out[n-1].Schema == s && out[n-1].Table == t {
			out[n-1].Columns = append(out[n-1].Columns, col)
			continue
		}
		out = append(out, CatalogEntry{Catalog: c, Schema: s, Table: t, Columns: []Column{col}})
	}
	return out
}
