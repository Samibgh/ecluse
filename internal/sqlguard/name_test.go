package sqlguard

import (
	"errors"
	"testing"
)

// A table name that is not complete is refused with what to write instead.
func TestRefusedNameSaysWhatToWrite(t *testing.T) {
	for _, c := range []struct {
		catalog, schema, table string
		sources                map[string]bool
		want                   string
	}{
		{"", "ventes", "orders", map[string]bool{"uc": true, "b": true}, `table "ventes.orders": write the full name, <source>.<schema>.<table> (sources: b, uc)`},
		{"", "", "orders", map[string]bool{"uc": true}, `table "orders": write the full name, <source>.<schema>.<table> (sources: uc)`},
		{"other", "s", "t", map[string]bool{"uc": true}, `table "other.s.t": "other" is not a source (sources: uc)`},
		{"", "s", "t", nil, `table "s.t": write the full name, <source>.<schema>.<table> (sources: none)`},
	} {
		node := map[string]any{"type": "BASE_TABLE", "catalog_name": c.catalog, "schema_name": c.schema, "table_name": c.table}
		err := checkNode(node, c.sources, nil)
		if !errors.Is(err, ErrNotReadOnly) || err.Error() != c.want {
			t.Errorf("%s.%s.%s: %v, want %s", c.catalog, c.schema, c.table, err, c.want)
		}
	}
}
