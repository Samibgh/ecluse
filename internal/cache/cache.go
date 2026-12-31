// Package cache is a size-bounded, TTL-based LRU cache for engine results
// with singleflight deduplication of concurrent computations.
package cache

import (
	"container/list"
	"context"
	"fmt"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/Samibgh/ecluse/internal/engine"
)

const (
	cellOverhead = 16
	wordSize     = 8
	unknownSize  = 16

	// staleRetry is how long a stale result is served without asking a
	// source that was just unavailable.
	staleRetry = 30 * time.Second
)

// Policy says how long a result is served.
type Policy struct {
	TTL      time.Duration // fresh; <= 0: never stored
	MaxStale time.Duration // after the TTL, only while the source is unavailable
	Tables   []string      // what the result is read from
}

// Outcome is a result and where it comes from.
type Outcome struct {
	Res    *engine.Result
	Cached bool          // served from the store, without running the query
	Stale  bool          // older than its TTL, the source being unavailable; implies Cached
	Age    time.Duration // of a stored result, since it was stored
}

// Cache stores query results keyed by endpoint and parameters.
// The *engine.Result values it returns are shared between callers and must
// be treated as read-only.
type Cache struct {
	maxBytes int64
	now      func() time.Time
	flight   singleflight.Group

	mu     sync.Mutex
	lru    *list.List // front = most recently used; values are *entry
	items  map[string]*list.Element
	bytes  int64
	hits   int64
	misses int64
}

type entry struct {
	key     string
	res     *engine.Result
	size    int64
	policy  Policy
	stored  time.Time
	retryAt time.Time // the source was unavailable: do not ask it before
}

// New returns a cache holding at most maxBytes (estimated) of results.
// maxBytes <= 0 disables caching: Do always calls fn and stores nothing.
func New(maxBytes int64, now func() time.Time) *Cache {
	return &Cache{
		maxBytes: maxBytes,
		now:      now,
		lru:      list.New(),
		items:    map[string]*list.Element{},
	}
}

// Key builds a cache key from an endpoint name, the version of its definition
// and its parameters; parameter order does not matter. Endpoint names and
// versions never contain "@" or "?".
func Key(endpoint, version string, q url.Values) string {
	k := endpoint + "@" + version
	if enc := q.Encode(); enc != "" {
		k += "?" + enc
	}
	return k
}

// Do returns the cached result for key, or computes it with fn and stores it
// under p. Concurrent calls for the same key share one computation, which
// runs detached from the cancellation of any single caller (fn is expected to
// enforce its own timeout); each caller still returns early with its own
// ctx.Err() if its context ends first.
//
// When fn fails because the source is unavailable (engine.FailureOf), a result
// past its TTL by less than p.MaxStale is returned instead of the error, and
// directly for the next 30 s. Any other failure is returned, and a refused
// access also forgets the results of the endpoint and of
// those reading the same tables.
//
// Callers that joined an in-flight computation report Cached=false and count
// as misses; so do stale results. Errors are never cached. Entries larger than
// maxBytes/4 are returned but not stored.
func (c *Cache) Do(ctx context.Context, key string, p Policy, fn func(context.Context) (*engine.Result, error)) (Outcome, error) {
	if c.maxBytes <= 0 {
		res, err := fn(ctx)
		return Outcome{Res: res}, err
	}
	if o, ok := c.get(key, p); ok {
		return o, nil
	}

	ch := c.flight.DoChan(key, func() (any, error) {
		// A flight that finished between our lookup and this call may
		// have stored the value already, or found the source unavailable.
		if o, ok := c.peek(key, p); ok {
			if !o.Stale {
				o = Outcome{Res: o.Res}
			}
			return o, nil
		}
		res, err := safeCall(context.WithoutCancel(ctx), fn)
		if err != nil {
			if o, ok := c.fallback(key, p, engine.FailureOf(err)); ok {
				return o, nil
			}
			return nil, err
		}
		c.store(key, res, p)
		return Outcome{Res: res}, nil
	})
	select {
	case <-ctx.Done():
		return Outcome{}, ctx.Err()
	case r := <-ch:
		if r.Err != nil {
			return Outcome{}, r.Err
		}
		return r.Val.(Outcome), nil
	}
}

// safeCall runs fn and turns a panic into an error: singleflight re-panics
// in a fresh goroutine, which would crash the process.
func safeCall(ctx context.Context, fn func(context.Context) (*engine.Result, error)) (res *engine.Result, err error) {
	defer func() {
		if r := recover(); r != nil {
			res, err = nil, fmt.Errorf("cache: computation panicked: %v", r)
		}
	}()
	return fn(ctx)
}

// Stats returns the number of hits (served from the store), misses (all other
// calls, including joined in-flight ones) and the estimated bytes stored.
func (c *Cache) Stats() (hits, misses int64, bytes int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.hits, c.misses, c.bytes
}

// get looks key up, recording a hit or a miss.
func (c *Cache) get(key string, p Policy) (Outcome, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	o, ok := c.lookup(key, p)
	if ok && !o.Stale {
		c.hits++
	} else {
		c.misses++
	}
	return o, ok
}

// peek looks key up without touching the statistics.
func (c *Cache) peek(key string, p Policy) (Outcome, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lookup(key, p)
}

// lookup returns what can be served without asking the source: a fresh
// result, or a stale one shortly after a failure. It must be called with c.mu
// held.
func (c *Cache) lookup(key string, p Policy) (Outcome, bool) {
	el, age := c.usable(key, p)
	if el == nil {
		return Outcome{}, false
	}
	e := el.Value.(*entry)
	stale := age >= e.policy.TTL
	if stale && !c.now().Before(e.retryAt) {
		return Outcome{}, false
	}
	c.lru.MoveToFront(el)
	return Outcome{Res: e.res, Cached: true, Stale: stale, Age: age}, true
}

// fallback handles a failure of the source: it returns the stale result when
// the source is unavailable. When access was refused it forgets every result of
// the endpoint and of those reading one of its tables.
func (c *Cache) fallback(key string, p Policy, f engine.Failure) (Outcome, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch f {
	case engine.FailureUnavailable:
		el, age := c.usable(key, p)
		if el == nil {
			return Outcome{}, false
		}
		e := el.Value.(*entry)
		e.retryAt = c.now().Add(staleRetry)
		c.lru.MoveToFront(el)
		return Outcome{Res: e.res, Cached: true, Stale: true, Age: age}, true
	case engine.FailureDenied:
		endpoint, _, _ := strings.Cut(key, "@")
		for k, el := range c.items {
			if name, _, _ := strings.Cut(k, "@"); name == endpoint {
				c.remove(el)
			}
		}
		c.forget(p.Tables)
	}
	return Outcome{}, false
}

// Forget drops every result read from one of the tables, access to one of
// them having been refused.
func (c *Cache) Forget(tables []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.forget(tables)
}

// forget must be called with c.mu held.
func (c *Cache) forget(tables []string) {
	for _, el := range c.items {
		if slices.ContainsFunc(el.Value.(*entry).policy.Tables, func(t string) bool { return slices.Contains(tables, t) }) {
			c.remove(el)
		}
	}
}

// usable returns the entry of key and its age, nil when there is none. It
// drops an entry that can no longer be served, even stale: the shorter of the
// stale periods it was stored with and of p applies. It must be called with
// c.mu held.
func (c *Cache) usable(key string, p Policy) (*list.Element, time.Duration) {
	el, ok := c.items[key]
	if !ok {
		return nil, 0
	}
	e := el.Value.(*entry)
	// The monotonic clock stops while the host is suspended and the wall
	// clock can be set back: believe the one that says older.
	now := c.now()
	age := max(now.Sub(e.stored), now.Round(0).Sub(e.stored.Round(0)))
	if age >= e.policy.TTL+min(e.policy.MaxStale, p.MaxStale) {
		c.remove(el)
		return nil, 0
	}
	return el, age
}

func (c *Cache) store(key string, res *engine.Result, p Policy) {
	size := entrySize(res)
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.items[key]; ok {
		c.remove(el) // even when the new result is not stored
	}
	if p.TTL <= 0 || size > c.maxBytes/4 {
		return
	}
	c.items[key] = c.lru.PushFront(&entry{key: key, res: res, size: size, policy: p, stored: c.now()})
	c.bytes += size
	for c.bytes > c.maxBytes {
		c.remove(c.lru.Back())
	}
}

// remove must be called with c.mu held.
func (c *Cache) remove(el *list.Element) {
	e := c.lru.Remove(el).(*entry)
	delete(c.items, e.key)
	c.bytes -= e.size
}

// entrySize estimates the memory held by a result.
func entrySize(r *engine.Result) int64 {
	var n int64
	for _, col := range r.Columns {
		n += int64(len(col.Name) + len(col.Type))
	}
	for _, row := range r.Rows {
		for _, v := range row {
			n += cellOverhead + valueSize(v)
		}
	}
	return n
}

func valueSize(v any) int64 {
	switch x := v.(type) {
	case nil:
		return 0
	case string:
		return int64(len(x))
	case []byte:
		return int64(len(x))
	case bool, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64,
		float32, float64, time.Time:
		return wordSize
	case []any:
		n := int64(unknownSize)
		for _, e := range x {
			n += cellOverhead + valueSize(e)
		}
		return n
	case map[string]any:
		n := int64(unknownSize)
		for k, e := range x {
			n += cellOverhead + int64(len(k)) + valueSize(e)
		}
		return n
	}
	return reflectSize(reflect.ValueOf(v))
}

// reflectSize handles the remaining driver types (typed slices, maps, ...).
func reflectSize(rv reflect.Value) int64 {
	switch rv.Kind() {
	case reflect.Slice, reflect.Array:
		n := int64(unknownSize)
		for i := 0; i < rv.Len(); i++ {
			n += cellOverhead + valueSize(rv.Index(i).Interface())
		}
		return n
	case reflect.Map:
		n := int64(unknownSize)
		it := rv.MapRange()
		for it.Next() {
			n += cellOverhead + valueSize(it.Key().Interface()) + valueSize(it.Value().Interface())
		}
		return n
	}
	return unknownSize
}
