package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Samibgh/ecluse/internal/config"
)

const (
	dbxTestSecret = "dbx-client-secret-value"
	dbxTestToken  = "dbx-access-token-value"
)

func TestServeDatabricksEndpoint(t *testing.T) {
	var calls atomic.Int32
	var refuse atomic.Bool
	ws := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if strings.HasPrefix(r.URL.Path, "/oidc/") {
			_, _ = io.WriteString(w, `{"access_token":"`+dbxTestToken+`","token_type":"Bearer","expires_in":3600}`)
			return
		}
		if refuse.Load() {
			_, _ = io.WriteString(w, `{"statement_id":"st-1","status":{"state":"FAILED","sql_state":"42501","error":{"error_code":"BAD_REQUEST","message":"`+r.Header.Get("Authorization")+`"}}}`)
			return
		}
		_, _ = io.WriteString(w, `{"status":{"state":"SUCCEEDED"},"manifest":{"schema":{"columns":[{"name":"team","type_name":"STRING"}]},"total_chunk_count":1,"total_row_count":1},"result":{"data_array":[["from-warehouse"]]}}`)
	}))
	defer ws.Close()

	cfg, dir := writeCfg(t, "dev: true\ndatabricks:\n  endpoint: "+ws.URL+"\n  warehouse_id: abc123\n  oauth: { client_id_env: DBX_ID, client_secret_env: DBX_SECRET }\n")
	if err := os.WriteFile(filepath.Join(dir, "endpoints", "staff.sql"),
		[]byte("-- name: staff\n-- engine: databricks\nSELECT * EXCEPT (salary) FROM prod.hr.staff"), 0o600); err != nil {
		t.Fatal(err)
	}
	s := startServe(t, cfg, map[string]string{"DBX_ID": "client-id", "DBX_SECRET": dbxTestSecret})
	base := "http://" + s.addr
	waitEndpoints(t, base, "")
	if code, _ := get(t, base+"/readyz", ""); code != 200 || calls.Load() != 0 {
		t.Errorf("readyz = %d, %d calls to Databricks before the first query", code, calls.Load())
	}
	if code, b := get(t, base+"/api/v1/endpoints/staff", ""); code != 200 || !strings.Contains(string(b), "from-warehouse") {
		t.Errorf("%d %s", code, b)
	}
	refuse.Store(true)
	code, b := get(t, base+"/api/v1/endpoints/staff", "")
	if code != 503 {
		t.Errorf("refused: %d %s", code, b)
	}
	if _, m := get(t, base+"/metrics", ""); !strings.Contains(string(m), `ecluse_databricks_queries_total{result="denied"} 1`) {
		t.Error("the refusal is not counted")
	}
	out := s.stderr.String() + string(b)
	if !strings.Contains(out, "42501") {
		t.Errorf("the refusal is not logged: %s", out)
	}
	for _, secret := range []string{dbxTestSecret, dbxTestToken} {
		if strings.Contains(out, secret) {
			t.Error("a secret is in the logs or in the answer")
		}
	}
}

func TestWriteTimeoutCoversDatabricks(t *testing.T) {
	off := false
	cfg := &config.Config{Engine: config.EngineConfig{QueryTimeout: 5 * time.Second}}
	cfg.Engine.AdHoc.Enabled = &off
	if got := writeTimeout(cfg); got != 35*time.Second {
		t.Errorf("without databricks: %v, want 35s", got)
	}
	cfg.Databricks = &config.DatabricksConfig{Timeout: 50 * time.Second}
	if got := writeTimeout(cfg); got != 100*time.Second {
		t.Errorf("with databricks: %v, want 100s", got)
	}
	cfg.Engine.QueryTimeout = 5 * time.Minute
	if got := writeTimeout(cfg); got != 330*time.Second {
		t.Errorf("slow DuckDB queries: %v, want 5m30s", got)
	}
}
