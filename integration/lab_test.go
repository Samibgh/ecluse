//go:build integration

package integration

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

// client has a timeout so a hung lab cannot stall the test run.
var client = &http.Client{Timeout: 30 * time.Second}

func baseURL() string {
	if u := os.Getenv("ECLUSE_URL"); u != "" {
		return u
	}
	return "http://localhost:8080"
}

type apiResp struct {
	Rows [][]any `json:"rows"`
	Meta struct {
		Cached   bool `json:"cached"`
		RowCount int  `json:"row_count"`
	} `json:"meta"`
	Error struct {
		Code string `json:"code"`
	} `json:"error"`
}

func do(t *testing.T, method, path, body string) (int, apiResp, time.Duration) {
	t.Helper()
	var rd io.Reader
	if body != "" {
		rd = bytes.NewBufferString(body)
	}
	req, err := http.NewRequest(method, baseURL()+path, rd)
	if err != nil {
		t.Fatal(err)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	start := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	d := time.Since(start)
	var out apiResp
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("%s %s: non-JSON response (%d): %s", method, path, resp.StatusCode, raw)
	}
	return resp.StatusCode, out, d
}

func query(t *testing.T, sql string) (int, apiResp) {
	t.Helper()
	b, _ := json.Marshal(map[string]string{"sql": sql})
	code, r, _ := do(t, http.MethodPost, "/api/v1/query", string(b))
	return code, r
}

func waitReady(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(120 * time.Second)
	for {
		resp, err := client.Get(baseURL() + "/readyz")
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("ecluse not ready within 120s")
		}
		time.Sleep(time.Second)
	}
}

func TestLabEndToEnd(t *testing.T) {
	waitReady(t)

	t.Run("endpoint and cache", func(t *testing.T) {
		code, r, _ := do(t, http.MethodGet, "/api/v1/endpoints/ventes_par_region?pays=FR", "")
		if code != 200 || r.Meta.RowCount <= 0 {
			t.Fatalf("first call: status %d, row_count %d", code, r.Meta.RowCount)
		}
		code, r, d := do(t, http.MethodGet, "/api/v1/endpoints/ventes_par_region?pays=FR", "")
		if code != 200 || !r.Meta.Cached {
			t.Fatalf("second call: status %d, cached %v", code, r.Meta.Cached)
		}
		if d >= 50*time.Millisecond {
			t.Fatalf("cached call took %v, want < 50ms", d)
		}
	})

	t.Run("other endpoints", func(t *testing.T) {
		for _, p := range []string{"/api/v1/endpoints/top_produits", "/api/v1/endpoints/clients_actifs"} {
			if code, r, _ := do(t, http.MethodGet, p, ""); code != 200 || r.Meta.RowCount <= 0 {
				t.Errorf("%s: status %d, row_count %d", p, code, r.Meta.RowCount)
			}
		}
	})

	t.Run("catalog names", func(t *testing.T) {
		resp, err := client.Get(baseURL() + "/api/v1/catalog")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		var body struct {
			Catalog []struct{ Catalog, Schema, Table string } `json:"catalog"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&body); err != nil || resp.StatusCode != 200 {
			t.Fatalf("status %d, decode: %v", resp.StatusCode, err)
		}
		found := false
		for _, e := range body.Catalog {
			if strings.HasPrefix(e.Catalog, "__unity_catalog_internal_") {
				t.Errorf("internal name exposed: %s.%s.%s", e.Catalog, e.Schema, e.Table)
			}
			if e.Catalog == "demo" && e.Schema == "ventes" && e.Table == "commandes" {
				found = true
			}
		}
		if !found {
			t.Fatalf("demo.ventes.commandes missing from catalog: %+v", body.Catalog)
		}
	})

	t.Run("count", func(t *testing.T) {
		code, r := query(t, "SELECT count(*) FROM demo.ventes.commandes")
		if code != 200 || len(r.Rows) != 1 || len(r.Rows[0]) != 1 {
			t.Fatalf("status %d, rows %v", code, r.Rows)
		}
		if n, _ := r.Rows[0][0].(float64); n != 300000 {
			t.Fatalf("count = %v, want 300000", r.Rows[0][0])
		}
	})

	// The sandbox alone does not block the last four statements: the guard must.
	refused := []string{
		"SELECT * FROM read_csv('/etc/passwd')",
		"SELECT * FROM read_text('http://unitycatalog:8080/api/2.1/unity-catalog/catalogs')",
		"SELECT count(*) FROM '/lab/data/ventes/commandes/*.parquet'",
		"SELECT * FROM delta_scan('/lab/data/ventes/commandes')",
		"COPY (SELECT 1) TO '/lab/data/x.csv'",
		"ATTACH ':memory:' AS m2",
		"DETACH demo",
		"CREATE SECRET s (TYPE unity_catalog, TOKEN 'x')",
	}
	for _, sql := range refused {
		t.Run("refused "+sql, func(t *testing.T) {
			code, r := query(t, sql)
			if code != 400 || r.Error.Code != "not_read_only" {
				t.Fatalf("status %d, error code %q, want 400 not_read_only", code, r.Error.Code)
			}
		})
	}

	t.Run("still works after refused statements", func(t *testing.T) {
		if code, _ := query(t, "SELECT count(*) FROM demo.ventes.produits"); code != 200 {
			t.Fatalf("status %d", code)
		}
	})
}
