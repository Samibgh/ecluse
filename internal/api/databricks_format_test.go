package api

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/apache/arrow-go/v18/arrow/ipc"

	"github.com/Samibgh/ecluse/internal/config"
	"github.com/Samibgh/ecluse/internal/dbxsql"
	"github.com/Samibgh/ecluse/internal/engine"
)

// The same values, read by DuckDB or received from Databricks, give the same
// answer in every format.
func TestDatabricksFormatsMatchDuckDB(t *testing.T) {
	e := newEnv(t, opts{})
	duck, err := e.eng.Query(context.Background(), engine.Query{SQL: `SELECT 5::INTEGER i, 9223372036854775807::BIGINT l, 0.1::DOUBLE d,
		true b, DATE '2026-01-02' AS "day", TIMESTAMP '2026-03-29 02:30:00.123' ntz, TIMESTAMPTZ '2026-03-29 00:30:00.123+00' ts,
		12345678901234567890.120000000::DECIMAL(38,9) dec, '\x00\xFF\x10'::BLOB bin, 'é"' s, NULL::INTEGER n,
		3::TINYINT ti, 4::SMALLINT si, 1.1::FLOAT f, 'NaN'::DOUBLE nan,
		100::DECIMAL(5,2) d1, 0::DECIMAL(38,9) d2, -0.5::DECIMAL(5,2) d3, 100::DECIMAL(5,0) d4`})
	if err != nil {
		t.Fatal(err)
	}
	ws := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/oidc/") {
			_, _ = io.WriteString(w, `{"access_token":"t","token_type":"Bearer","expires_in":3600}`)
			return
		}
		col := func(n, typ, text string) string {
			return `{"name":"` + n + `","type_name":"` + typ + `","type_text":"` + text + `"}`
		}
		_, _ = io.WriteString(w, `{"status":{"state":"SUCCEEDED"},"manifest":{"total_chunk_count":1,"total_row_count":1,"schema":{"columns":[`+strings.Join([]string{
			col("i", "INT", "INT"), col("l", "LONG", "BIGINT"), col("d", "DOUBLE", "DOUBLE"), col("b", "BOOLEAN", "BOOLEAN"), col("day", "DATE", "DATE"),
			col("ntz", "TIMESTAMP_NTZ", "TIMESTAMP_NTZ"), col("ts", "TIMESTAMP", "TIMESTAMP"), col("dec", "DECIMAL", "DECIMAL(38,9)"),
			col("bin", "BINARY", "BINARY"), col("s", "STRING", "STRING"), col("n", "INT", "INT"),
			col("ti", "BYTE", "TINYINT"), col("si", "SHORT", "SMALLINT"), col("f", "FLOAT", "FLOAT"), col("nan", "DOUBLE", "DOUBLE"),
			col("d1", "DECIMAL", "DECIMAL(5,2)"), col("d2", "DECIMAL", "DECIMAL(38,9)"), col("d3", "DECIMAL", "DECIMAL(5,2)"), col("d4", "DECIMAL", "DECIMAL(5,0)")}, ",")+
			`]}},"result":{"data_array":[["5","9223372036854775807","0.1","true","2026-01-02","2026-03-29T02:30:00.123","2026-03-29T00:30:00.123Z",`+
			`"12345678901234567890.120000000","AP8Q","é\"",null,"3","4","1.1","NaN","100.00","0E-9","-0.50","100"]]}}`)
	}))
	defer ws.Close()
	c := dbxsql.New(config.DatabricksConfig{Endpoint: ws.URL, WarehouseID: "w", Timeout: 5 * time.Second, MaxConcurrent: 1,
		OAuth: config.OAuthConfig{ClientIDEnv: "I", ClientSecretEnv: "S", Scope: "s"}}, func(string) (string, error) { return "x", nil }, dbxsql.Options{})
	dbx, err := c.Query(context.Background(), dbxsql.Statement{SQL: "x", MaxRows: 10})
	if err != nil {
		t.Fatal(err)
	}
	if a, b := mustEncode(t, duck, encodeCSV), mustEncode(t, dbx, encodeCSV); a != b {
		t.Errorf("CSV\nduckdb     %s\ndatabricks %s", a, b)
	}
	toJSON := func(r *engine.Result) ([]byte, error) { return encodeJSON(r, Meta{}) }
	if a, b := mustEncode(t, duck, toJSON), mustEncode(t, dbx, toJSON); a != b {
		t.Errorf("JSON\nduckdb     %s\ndatabricks %s", a, b)
	}
	// Compared as values: the bytes of a null cell are not defined.
	if a, b := arrowText(t, mustEncode(t, duck, encodeArrow)), arrowText(t, mustEncode(t, dbx, encodeArrow)); a != b {
		t.Errorf("Arrow\nduckdb     %s\ndatabricks %s", a, b)
	}
}

func mustEncode(t *testing.T, r *engine.Result, f func(*engine.Result) ([]byte, error)) string {
	t.Helper()
	b, err := f(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func arrowText(t *testing.T, s string) string {
	t.Helper()
	r, err := ipc.NewReader(bytes.NewReader([]byte(s)))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Release()
	out := r.Schema().String()
	for r.Next() {
		for _, c := range r.RecordBatch().Columns() {
			out += "\n" + c.String()
		}
	}
	return out
}
