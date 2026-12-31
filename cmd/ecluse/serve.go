package main

import (
	"context"
	"crypto/rand"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/Samibgh/ecluse/internal/api"
	"github.com/Samibgh/ecluse/internal/auth"
	"github.com/Samibgh/ecluse/internal/cache"
	"github.com/Samibgh/ecluse/internal/config"
	"github.com/Samibgh/ecluse/internal/dbxoauth"
	"github.com/Samibgh/ecluse/internal/dbxsql"
	"github.com/Samibgh/ecluse/internal/doctor"
	"github.com/Samibgh/ecluse/internal/endpoints"
	"github.com/Samibgh/ecluse/internal/engine"
	"github.com/Samibgh/ecluse/internal/store"
	"github.com/Samibgh/ecluse/internal/ui"
)

const (
	minSessionKeyBytes = 32
	shutdownTimeout    = 15 * time.Second
	purgeInterval      = time.Hour
	readyPollInterval  = 50 * time.Millisecond
	endpointsRetry     = 30 * time.Second
	// adHocQueueWait is how long an ad hoc query waits for a connection.
	adHocQueueWait = 5 * time.Second
)

func cmdServe(ctx context.Context, args []string, stderr io.Writer, getenv func(string) string, h hooks) int {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgPath := fs.String("config", "ecluse.yaml", "path to the configuration file")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() != 0 {
		_, _ = fmt.Fprintln(stderr, "serve takes no positional arguments")
		return 2
	}
	cfg, err := config.Load(*cfgPath, getenv)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "error:", err)
		return 1
	}
	log := slog.New(newRedactHandler(slog.NewJSONHandler(stderr, nil), cfg.SecretValues()))
	if err := serve(ctx, cfg, log, getenv, h); err != nil {
		if ctx.Err() != nil { // interrupted during start-up: clean exit
			log.Info("interrupted during start-up")
			return 0
		}
		log.Error("ecluse stopped with an error", "err", err)
		return 1
	}
	return 0
}

// sessionKey returns the HMAC key for UI sessions: random in dev mode,
// otherwise read from the configured environment variable (>= 32 bytes).
func sessionKey(cfg *config.Config) ([]byte, error) {
	if cfg.Dev {
		k := make([]byte, minSessionKeyBytes)
		if _, err := rand.Read(k); err != nil {
			return nil, fmt.Errorf("session key: %w", err)
		}
		return k, nil
	}
	v, err := cfg.Secret(cfg.Auth.SessionSecretEnv)
	if err != nil {
		return nil, fmt.Errorf("auth.session_secret_env: %w", err)
	}
	if len(v) < minSessionKeyBytes {
		return nil, fmt.Errorf("environment variable %s must hold at least %d bytes", cfg.Auth.SessionSecretEnv, minSessionKeyBytes)
	}
	return []byte(v), nil
}

// writeTimeout leaves the slowest query the time to answer, and 30 s to send
// the result.
func writeTimeout(cfg *config.Config) time.Duration {
	d := cfg.Engine.MaxQueryTimeout()
	if cfg.Databricks != nil {
		d = max(d, dbxsql.MaxDuration(*cfg.Databricks))
	}
	return d + 30*time.Second
}

func serve(ctx context.Context, cfg *config.Config, log *slog.Logger, getenv func(string) string, h hooks) error {
	key, err := sessionKey(cfg)
	if err != nil {
		return err
	}
	var (
		verifier  auth.TokenVerifier
		oidcLogin *ui.OIDCLogin
	)
	if cfg.Dev {
		origin := "the YAML configuration (dev: true)"
		if getenv("ECLUSE_DEV") != "" {
			origin = "the ECLUSE_DEV environment variable"
		}
		log.Warn("dev mode enabled by " + origin + ": authentication is disabled, every caller is admin and any OIDC configuration is ignored; never use dev mode outside the lab")
	} else {
		dctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		verifier, err = auth.NewOIDCVerifier(dctx, cfg.Auth.OIDC.Issuer, cfg.Auth.OIDC.Audience)
		if err == nil {
			var secret string
			secret, err = cfg.Secret(cfg.Auth.OIDC.ClientSecretEnv)
			if err != nil {
				err = fmt.Errorf("auth.oidc.client_secret_env: %w", err)
			} else {
				oidcLogin, err = ui.NewOIDCLogin(dctx, cfg.Auth.OIDC, secret, cfg.Server.PublicURL)
			}
		}
		cancel()
		if err != nil {
			return err
		}
	}

	st, err := store.OpenSQLite(cfg.Store.Path)
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()

	memoryLimit, _ := engine.ContainerMemoryLimit(engine.CgroupMemoryMax)
	if h.memoryLimit != nil {
		memoryLimit, _ = h.memoryLimit()
	}
	if w := cfg.MemoryWarning(memoryLimit); w != "" {
		log.Warn(w)
	}

	metrics := api.NewMetrics(prometheus.NewRegistry())
	renewal := func(engineName string) func(bool) {
		return func(ok bool) { metrics.Renewal(engineName, ok) }
	}
	if err := engine.PrepareTempDir(cfg.Engine.TempDir, log); err != nil {
		return err
	}
	// The engines share a gate so that they never renew their tokens, and so
	// never exist twice, at the same time.
	var renewGate sync.Mutex
	eng, err := engine.OpenEmbedded(ctx, cfg.Engine.Dashboards(), cfg.Sources, cfg.Secret, log,
		engine.Options{Name: api.EngineDashboards, RenewGate: &renewGate, OnRenewal: renewal(api.EngineDashboards)})
	if err != nil {
		return err
	}
	defer func() { _ = eng.Close() }()
	var adHoc engine.Engine // stays a nil interface when turned off
	if cfg.Engine.AdHocEnabled() {
		e, err := engine.OpenEmbedded(ctx, cfg.Engine.ForAdHoc(), cfg.Sources, cfg.Secret, log,
			engine.Options{Name: api.EngineAdHoc, QueueWait: adHocQueueWait, RenewGate: &renewGate, OnRenewal: renewal(api.EngineAdHoc)})
		if err != nil {
			return fmt.Errorf("ad hoc: %w", err)
		}
		defer func() { _ = e.Close() }()
		adHoc = e
	}

	names := make([]string, len(cfg.Sources))
	for i, s := range cfg.Sources {
		names[i] = s.Name
	}
	reg := endpoints.NewRegistry(cfg.Endpoints.Dir, cfg.Endpoints.DefaultCacheTTL, names)
	reg.SetRules(endpoints.Rules{Databricks: cfg.Databricks != nil, DatabricksOnly: cfg.DatabricksOnly})
	if _, err := os.Stat(cfg.Endpoints.Dir); errors.Is(err, os.ErrNotExist) {
		log.Warn("endpoints directory does not exist; starting with no endpoints", "dir", cfg.Endpoints.Dir)
	}

	deps := api.Deps{
		Cfg: cfg, Engine: eng, AdHoc: adHoc, Registry: reg,
		Cache: cache.New(cfg.Cache.MaxBytes, time.Now),
		Store: st, Auth: auth.NewAuthenticator(cfg.Auth, st, verifier, key, cfg.Dev),
		Log: log, Metrics: metrics,
		Doctor: func(ctx context.Context) doctor.Report {
			return doctor.Run(ctx, &doctor.State{Cfg: cfg, HTTP: dbxoauth.NewHTTPClient(), Reader: doctor.EngineReader{E: eng}, ContainerMemory: memoryLimit,
				EndpointTables: reg.DuckDBTables, RefusedEndpoints: reg.Refused}, doctor.Default())
		},
	}
	if cfg.Databricks != nil { // a nil interface otherwise
		deps.Databricks = dbxsql.New(*cfg.Databricks, cfg.Secret, dbxsql.Options{Observe: metrics.Databricks})
	}
	srv := api.NewServer(deps)
	srv.Mount("/", ui.New(deps, oidcLogin))
	httpSrv := &http.Server{
		Handler:           ui.Protect(srv, cfg.Server.PublicURL),             // CSRF protection for the whole server
		ErrorLog:          slog.NewLogLogger(log.Handler(), slog.LevelError), // redacted, JSON
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second, // bounds slow request bodies (max 1 MiB)
		MaxHeaderBytes:    1 << 20,
		IdleTimeout:       120 * time.Second,
		WriteTimeout:      writeTimeout(cfg),
	}
	ln, err := net.Listen("tcp", cfg.Server.Addr)
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	log.Info("ecluse starting", "addr", ln.Addr().String(), "dev", cfg.Dev, "sources", len(cfg.Sources), "version", version)

	bg, stopBG := context.WithCancel(ctx)
	var wg sync.WaitGroup
	defer func() { stopBG(); wg.Wait() }()

	var loadMu sync.Mutex
	load := func(what string, read func(context.Context, engine.Engine) error) {
		loadMu.Lock()
		defer loadMu.Unlock()
		if !eng.Ready() {
			log.Warn("endpoints reload skipped: data sources are not attached yet")
			return
		}
		err := read(bg, eng)
		var refused *endpoints.RefusedError
		switch {
		case errors.As(err, &refused):
			log.Error("endpoint files refused; the others are served", "during", what, "refused", reg.Refused(), "count", len(reg.List()), "err", err)
		case err != nil:
			log.Error("endpoints reload failed; keeping the previous set", "err", err)
		default:
			log.Info("endpoints loaded", "count", len(reg.List()))
		}
	}
	reload := func() { load("load", reg.Load) }

	wg.Add(1)
	go func() { // first load as soon as the sources are attached, then the refused files again
		defer wg.Done()
		t := time.NewTicker(readyPollInterval)
		defer t.Stop()
		for !eng.Ready() {
			select {
			case <-bg.Done():
				return
			case <-t.C:
			}
		}
		retry := h.loadRetry
		if retry == 0 {
			retry = endpointsRetry
		}
		reload()
		wait := retry
		for {
			select {
			case <-bg.Done():
				return
			case <-time.After(wait):
			}
			switch {
			case !reg.Loaded():
				reload()
			case len(reg.Refused()) > 0: // a grant can come back, a file be corrected
				load("retry", reg.Retry)
				wait = min(2*wait, 20*retry)
			default:
				wait = retry
			}
		}
	}()

	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	defer signal.Stop(hup)
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-bg.Done():
				return
			case <-hup:
				reload()
			}
		}
	}()

	wg.Add(1)
	go func() { // history retention
		defer wg.Done()
		t := time.NewTicker(purgeInterval)
		defer t.Stop()
		for {
			select {
			case <-bg.Done():
				return
			case <-t.C:
				if n, err := st.Purge(bg, time.Now().Add(-cfg.Store.HistoryRetention)); err != nil {
					log.Error("history purge failed", "err", err)
				} else if n > 0 {
					log.Info("history purged", "rows", n)
				}
			}
		}
	}()

	if h.onReload != nil {
		h.onReload(reload)
	}
	errCh := make(chan error, 1)
	go func() { errCh <- httpSrv.Serve(ln) }()
	if h.onListen != nil {
		h.onListen(ln.Addr().String())
	}

	select {
	case err := <-errCh:
		return fmt.Errorf("http server: %w", err)
	case <-ctx.Done():
	}
	log.Info("shutting down")
	sctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	if err := httpSrv.Shutdown(sctx); err != nil {
		_ = httpSrv.Close()
		return fmt.Errorf("shutdown: %w", err)
	}
	return nil
}
