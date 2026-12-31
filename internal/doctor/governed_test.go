package doctor

import (
	"encoding/json"
	"testing"
)

// Shapes of GET /unity-catalog/tables recorded on Azure (2026-12-27).
func TestGoverned(t *testing.T) {
	for name, c := range map[string]struct {
		body string
		want bool
	}{
		"plain":                {`{"table_id":"1","columns":[{"name":"id","column_masks":{}}]}`, false},
		"no effective rule":    {`{"effective_row_filters":[],"columns":[{"effective_masks":[]}]}`, false},
		"row filter":           {`{"row_filter":{"function_name":"c.s.f"}}`, true},
		"mask":                 {`{"columns":[{"mask":{"function_name":"c.s.f"}}]}`, true},
		"tag policy on rows":   {`{"effective_row_filters":[{"function_name":"c.s.f","input_column_names":["region"]}]}`, true},
		"tag policy on column": {`{"columns":[{"name":"id"},{"name":"m","effective_masks":[{"function_name":"c.s.f"}]}]}`, true},
	} {
		t.Run(name, func(t *testing.T) {
			var g governedTable
			if err := json.Unmarshal([]byte(c.body), &g); err != nil {
				t.Fatal(err)
			}
			if g.governed() != c.want {
				t.Fatalf("governed = %v, want %v", !c.want, c.want)
			}
		})
	}
}
