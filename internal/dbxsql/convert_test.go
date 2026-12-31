package dbxsql

import (
	"context"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestConvert(t *testing.T) {
	utc := func(y int, m time.Month, d, h, mi, s, ns int) time.Time {
		return time.Date(y, m, d, h, mi, s, ns, time.UTC)
	}
	for _, tc := range []struct {
		typ, text, in, colType string
		want                   any
	}{
		{"BYTE", "TINYINT", "-128", "TINYINT", int8(-128)},
		{"SHORT", "SMALLINT", "32767", "SMALLINT", int16(32767)},
		{"INT", "INT", "-5", "INTEGER", int32(-5)},
		{"LONG", "BIGINT", "9223372036854775807", "BIGINT", int64(9223372036854775807)},
		{"FLOAT", "FLOAT", "1.1", "FLOAT", float32(1.1)},
		{"DOUBLE", "DOUBLE", "0.1", "DOUBLE", 0.1},
		{"BOOLEAN", "BOOLEAN", "true", "BOOLEAN", true},
		{"BOOLEAN", "BOOLEAN", "false", "BOOLEAN", false},
		{"DECIMAL", "DECIMAL(38,9)", "12345678901234567890.123456789", "DECIMAL(38,9)", "12345678901234567890.123456789"},
		{"DATE", "DATE", "0001-01-01", "DATE", utc(1, 1, 1, 0, 0, 0, 0)},
		{"TIMESTAMP", "TIMESTAMP", "2026-03-29T00:30:00.123Z", "TIMESTAMPTZ", utc(2026, 3, 29, 0, 30, 0, 123e6)},
		{"TIMESTAMP_NTZ", "TIMESTAMP_NTZ", "2026-03-29T02:30:00.123", "TIMESTAMP", utc(2026, 3, 29, 2, 30, 0, 123e6)},
		{"BINARY", "BINARY", "AP8Q", "BLOB", []byte{0, 0xff, 0x10}},
		{"STRING", "STRING", "é\"\n", "VARCHAR", "é\"\n"},
		{"ARRAY", "ARRAY<INT>", `["1","2"]`, "VARCHAR", `["1","2"]`},
		{"SOMETHING_NEW", "SOMETHING_NEW", "x", "VARCHAR", "x"},
	} {
		if got := columnType(tc.typ, tc.text); got != tc.colType {
			t.Errorf("%s: column type %s, want %s", tc.typ, got, tc.colType)
		}
		got, err := convert(tc.typ, tc.in)
		if err != nil || !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s %q = %#v, %v; want %#v", tc.typ, tc.in, got, err, tc.want)
		}
	}
	for in, want := range map[string]string{"NaN": "NaN", "Infinity": "+Inf", "-Infinity": "-Inf"} {
		v, err := convert("DOUBLE", in)
		if err != nil || strconv.FormatFloat(v.(float64), 'g', -1, 64) != want {
			t.Errorf("DOUBLE %s = %v, %v", in, v, err)
		}
	}
}

func TestConvertInvalid(t *testing.T) {
	for typ, v := range map[string]string{"INT": "SECRET", "BYTE": "300", "BOOLEAN": "maybe", "DATE": "10000-99-01",
		"TIMESTAMP": "yesterday", "BINARY": "%%%", "DOUBLE": "1,5", "DECIMAL": "1/3"} {
		w := newWorkspace(t)
		w.statement = reply(200, strings.NewReplacer(`"type_name":"STRING"`, `"type_name":"`+typ+`"`, `["v"]`, `["`+v+`"]`, `"name":"c"`, `"name":"DUPONT"`).Replace(okBody))
		_, err := newClient(w, Options{}).Query(context.Background(), simple)
		if err == nil {
			t.Errorf("%s accepts %q", typ, v)
			continue
		}
		if !strings.Contains(err.Error(), "column 1") || strings.Contains(err.Error(), v) || strings.Contains(err.Error(), "DUPONT") {
			t.Errorf("%s: err = %v, want the position of the column and no data", typ, err)
		}
	}
}

func TestQueryNullOfEveryType(t *testing.T) {
	for _, typ := range []string{"BYTE", "INT", "LONG", "DOUBLE", "BOOLEAN", "DECIMAL", "DATE", "TIMESTAMP", "BINARY", "STRING", "VOID"} {
		w := newWorkspace(t)
		w.statement = reply(200, strings.NewReplacer(`"type_name":"STRING"`, `"type_name":"`+typ+`"`, `["v"]`, `[null]`).Replace(okBody))
		res, err := newClient(w, Options{}).Query(context.Background(), simple)
		if err != nil || res.Rows[0][0] != nil {
			t.Errorf("%s: %+v, %v", typ, res, err)
		}
	}
}
