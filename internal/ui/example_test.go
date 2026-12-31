package ui

import (
	"testing"

	"github.com/Samibgh/ecluse/internal/engine"
)

func TestExampleTableSkipsSystemTables(t *testing.T) {
	system := engine.CatalogEntry{Catalog: "uc", Schema: "information_schema", Table: "tables"}
	if got := exampleTable([]engine.CatalogEntry{system, {Catalog: "uc", Schema: "sales", Table: "orders"}}); got != "uc.sales.orders" {
		t.Errorf("example = %q", got)
	}
	if got := exampleTable([]engine.CatalogEntry{system}); got != "" {
		t.Errorf("example = %q, want none", got)
	}
}
