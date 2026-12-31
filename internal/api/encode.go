package api

import (
	"bytes"
	"encoding/base64"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"math"
	"math/big"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/ipc"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/google/uuid"

	"github.com/Samibgh/ecluse/internal/engine"
)

// Meta describes how a result was produced. In JSON it is part of the body;
// for CSV and Arrow it is sent as X-Ecluse-Cached, X-Ecluse-Duration-Ms,
// X-Ecluse-Row-Count, X-Ecluse-Stale and X-Ecluse-Age-Seconds response headers.
type Meta struct {
	Cached     bool  `json:"cached"`
	DurationMs int64 `json:"duration_ms"`
	RowCount   int   `json:"row_count"`
	// Stale marks a result past its TTL, served because the source is
	// unavailable; AgeSeconds is the age of a cached result.
	Stale      bool  `json:"stale"`
	AgeSeconds int64 `json:"age_seconds"`
}

const (
	mimeJSON  = "application/json"
	mimeCSV   = "text/csv"
	mimeArrow = "application/vnd.apache.arrow.stream"
)

// negotiate picks the output format from the Accept header: CSV and Arrow
// when listed, JSON for anything else.
func negotiate(r *http.Request) string {
	for _, v := range r.Header.Values("Accept") {
		for _, part := range strings.Split(v, ",") {
			mt, _, _ := strings.Cut(strings.TrimSpace(part), ";")
			switch strings.ToLower(strings.TrimSpace(mt)) {
			case mimeCSV:
				return mimeCSV
			case mimeArrow:
				return mimeArrow
			}
		}
	}
	return mimeJSON
}

// WriteResult writes res in the format requested by the Accept header. res is
// never modified: it may be shared with the cache.
func WriteResult(w http.ResponseWriter, r *http.Request, res *engine.Result, m Meta) {
	_ = writeResult(w, r, res, m)
}

// writeResult is WriteResult reporting encoding failures: on error a generic
// 500 has been written and the error is returned for logging and history.
func writeResult(w http.ResponseWriter, r *http.Request, res *engine.Result, m Meta) error {
	var (
		body []byte
		err  error
	)
	format := negotiate(r)
	switch format {
	case mimeCSV:
		body, err = encodeCSV(res)
	case mimeArrow:
		body, err = encodeArrow(res)
	default:
		body, err = encodeJSON(res, m)
	}
	if err != nil {
		WriteError(w, http.StatusInternalServerError, "internal", "internal error")
		return err
	}
	h := w.Header()
	h.Set("Content-Type", format)
	if format != mimeJSON {
		h.Set("X-Ecluse-Cached", strconv.FormatBool(m.Cached))
		h.Set("X-Ecluse-Duration-Ms", strconv.FormatInt(m.DurationMs, 10))
		h.Set("X-Ecluse-Row-Count", strconv.Itoa(m.RowCount))
		h.Set("X-Ecluse-Stale", strconv.FormatBool(m.Stale))
		h.Set("X-Ecluse-Age-Seconds", strconv.FormatInt(m.AgeSeconds, 10))
	}
	_, _ = w.Write(body)
	return nil
}

type jsonColumn struct {
	Name string `json:"name"`
	Type string `json:"type"`
}

func jsonColumns(cols []engine.Column) []jsonColumn {
	out := make([]jsonColumn, len(cols))
	for i, c := range cols {
		out[i] = jsonColumn{c.Name, c.Type}
	}
	return out
}

func encodeJSON(res *engine.Result, m Meta) ([]byte, error) {
	rows := make([][]any, len(res.Rows))
	for i, row := range res.Rows {
		out := make([]any, len(row))
		for j, v := range row {
			typ := ""
			if j < len(res.Columns) {
				typ = res.Columns[j].Type
			}
			out[j] = jsonValue(v, typ)
		}
		rows[i] = out
	}
	return json.Marshal(struct {
		Columns []jsonColumn `json:"columns"`
		Rows    [][]any      `json:"rows"`
		Meta    Meta         `json:"meta"`
	}{jsonColumns(res.Columns), rows, m})
}

// jsonValue converts a driver value into something encoding/json always
// accepts. Unusual types fall back to their fmt representation.
func jsonValue(v any, colType string) any {
	switch x := v.(type) {
	case nil, string, bool, int, int8, int16, int32, int64, uint, uint8, uint16, uint32:
		return x
	case float32:
		if f := float64(x); math.IsNaN(f) || math.IsInf(f, 0) {
			return strconv.FormatFloat(f, 'g', -1, 32)
		}
		return x
	case uint64:
		if x > math.MaxInt64 {
			return strconv.FormatUint(x, 10)
		}
		return x
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return strconv.FormatFloat(x, 'g', -1, 64)
		}
		return x
	case time.Time:
		if colType == "DATE" {
			return x.Format("2006-01-02")
		}
		return x.Format(time.RFC3339Nano)
	case []byte:
		if colType == "UUID" && len(x) == 16 {
			if u, err := uuid.FromBytes(x); err == nil {
				return u.String()
			}
		}
		return base64.StdEncoding.EncodeToString(x)
	case *big.Int:
		if x.IsInt64() {
			return x.Int64()
		}
		return x.String()
	case fmt.Stringer: // decimals, UUIDs, intervals
		return x.String()
	}
	out := composite(v)
	if _, err := json.Marshal(out); err != nil {
		return fmt.Sprint(v) // never fail a whole response on one cell
	}
	return out
}

// composite converts slices and maps recursively; other kinds are printed.
func composite(v any) any {
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Slice, reflect.Array:
		out := make([]any, rv.Len())
		for i := range out {
			out[i] = jsonValue(rv.Index(i).Interface(), "")
		}
		return out
	case reflect.Map:
		out := make(map[string]any, rv.Len())
		for it := rv.MapRange(); it.Next(); {
			out[fmt.Sprint(it.Key().Interface())] = jsonValue(it.Value().Interface(), "")
		}
		return out
	}
	return fmt.Sprint(v)
}

func encodeCSV(res *engine.Result) ([]byte, error) {
	var buf bytes.Buffer
	cw := csv.NewWriter(&buf)
	head := make([]string, len(res.Columns))
	for i, c := range res.Columns {
		head[i] = c.Name
	}
	if err := cw.Write(head); err != nil {
		return nil, err
	}
	rec := make([]string, len(res.Columns))
	for _, row := range res.Rows {
		for j := range rec {
			rec[j] = ""
			if j < len(row) {
				rec[j] = csvValue(row[j], res.Columns[j].Type)
			}
		}
		if err := cw.Write(rec); err != nil {
			return nil, err
		}
	}
	cw.Flush()
	return buf.Bytes(), cw.Error()
}

// csvValue renders a cell as text; NULL is the empty string.
func csvValue(v any, colType string) string {
	switch x := jsonValue(v, colType).(type) {
	case nil:
		return ""
	case string:
		return x
	case []any, map[string]any:
		b, err := json.Marshal(x)
		if err != nil {
			return fmt.Sprint(x)
		}
		return string(b)
	default:
		return fmt.Sprint(x)
	}
}

func arrowType(duckType string) arrow.DataType {
	switch duckType {
	case "INTEGER":
		return arrow.PrimitiveTypes.Int32
	case "BIGINT":
		return arrow.PrimitiveTypes.Int64
	case "DOUBLE":
		return arrow.PrimitiveTypes.Float64
	case "BOOLEAN":
		return arrow.FixedWidthTypes.Boolean
	case "DATE":
		return arrow.FixedWidthTypes.Date32
	case "TIMESTAMP":
		return &arrow.TimestampType{Unit: arrow.Microsecond}
	}
	return arrow.BinaryTypes.String // VARCHAR and everything else
}

func encodeArrow(res *engine.Result) ([]byte, error) {
	fields := make([]arrow.Field, len(res.Columns))
	for i, c := range res.Columns {
		fields[i] = arrow.Field{Name: c.Name, Type: arrowType(c.Type), Nullable: true}
	}
	schema := arrow.NewSchema(fields, nil)
	bldr := array.NewRecordBuilder(memory.DefaultAllocator, schema)
	defer bldr.Release()
	for _, row := range res.Rows {
		for j, fb := range bldr.Fields() {
			var v any
			if j < len(row) {
				v = row[j]
			}
			appendArrow(fb, v, res.Columns[j].Type)
		}
	}
	rec := bldr.NewRecordBatch()
	defer rec.Release()

	var buf bytes.Buffer
	wr := ipc.NewWriter(&buf, ipc.WithSchema(schema))
	if err := wr.Write(rec); err != nil {
		return nil, err
	}
	if err := wr.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// appendArrow appends v to b; a NULL or a value that does not match the
// column's Arrow type becomes a null cell.
func appendArrow(b array.Builder, v any, colType string) {
	if v == nil {
		b.AppendNull()
		return
	}
	switch bb := b.(type) {
	case *array.Int32Builder:
		if x, ok := v.(int32); ok {
			bb.Append(x)
			return
		}
	case *array.Int64Builder:
		if x, ok := v.(int64); ok {
			bb.Append(x)
			return
		}
	case *array.Float64Builder:
		if x, ok := v.(float64); ok {
			bb.Append(x)
			return
		}
	case *array.BooleanBuilder:
		if x, ok := v.(bool); ok {
			bb.Append(x)
			return
		}
	case *array.Date32Builder:
		if x, ok := v.(time.Time); ok {
			bb.Append(arrow.Date32FromTime(x))
			return
		}
	case *array.TimestampBuilder:
		if x, ok := v.(time.Time); ok {
			if ts, err := arrow.TimestampFromTime(x, arrow.Microsecond); err == nil {
				bb.Append(ts)
				return
			}
		}
	case *array.StringBuilder:
		bb.Append(csvValue(v, colType))
		return
	}
	b.AppendNull()
}
