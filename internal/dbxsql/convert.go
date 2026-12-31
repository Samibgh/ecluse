package dbxsql

import (
	"encoding/base64"
	"errors"
	"math/big"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// columnType returns the DuckDB name of a Databricks type, so that a result
// is encoded the same way whichever engine ran the query. Types without an
// equivalent, nested ones included, stay text.
func columnType(typeName, typeText string) string {
	switch typeName {
	case "BYTE":
		return "TINYINT"
	case "SHORT":
		return "SMALLINT"
	case "INT":
		return "INTEGER"
	case "LONG":
		return "BIGINT"
	case "FLOAT", "DOUBLE", "BOOLEAN", "DATE":
		return typeName
	case "DECIMAL":
		return typeText
	case "TIMESTAMP":
		return "TIMESTAMPTZ"
	case "TIMESTAMP_NTZ":
		return "TIMESTAMP"
	case "BINARY":
		return "BLOB"
	}
	return "VARCHAR"
}

// ntzLayout is a timestamp without a time zone; a fraction of a second is
// accepted after the seconds.
const ntzLayout = "2006-01-02T15:04:05"

// convert reads a value of the JSON_ARRAY format, where every value is text,
// into the type the DuckDB driver gives for columnType.
func convert(typeName, v string) (any, error) {
	switch typeName {
	case "BYTE":
		n, err := strconv.ParseInt(v, 10, 8)
		return int8(n), err
	case "SHORT":
		n, err := strconv.ParseInt(v, 10, 16)
		return int16(n), err
	case "INT":
		n, err := strconv.ParseInt(v, 10, 32)
		return int32(n), err
	case "LONG":
		return strconv.ParseInt(v, 10, 64)
	case "FLOAT":
		f, err := strconv.ParseFloat(v, 32)
		return float32(f), err
	case "DOUBLE":
		return strconv.ParseFloat(v, 64)
	case "DECIMAL":
		return decimal(v)
	case "BOOLEAN":
		switch v {
		case "true":
			return true, nil
		case "false":
			return false, nil
		}
		return nil, errors.New("not a boolean")
	case "DATE":
		return time.Parse(time.DateOnly, v)
	case "TIMESTAMP":
		t, err := time.Parse(time.RFC3339, v)
		return t.UTC(), err
	case "TIMESTAMP_NTZ":
		return time.Parse(ntzLayout, v)
	case "BINARY":
		return base64.StdEncoding.DecodeString(v)
	}
	return v, nil
}

var decimalRE = regexp.MustCompile(`^[+-]?[0-9]+(\.[0-9]+)?([eE][+-]?[0-9]{1,3})?$`)

// maxScale is the largest number of decimals of a Databricks DECIMAL.
const maxScale = 38

// decimal returns v as the DuckDB driver writes decimals: every digit, as a
// float would lose some, without exponent nor trailing zeros.
func decimal(v string) (string, error) {
	r, ok := new(big.Rat).SetString(v)
	if !ok || !decimalRE.MatchString(v) {
		return "", errors.New("not a decimal")
	}
	return strings.TrimSuffix(strings.TrimRight(r.FloatString(maxScale), "0"), "."), nil
}
