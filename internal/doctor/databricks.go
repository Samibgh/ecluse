package doctor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/Samibgh/ecluse/internal/config"
	"github.com/Samibgh/ecluse/internal/dbxoauth"
	"github.com/Samibgh/ecluse/internal/dbxsql"
	"github.com/Samibgh/ecluse/internal/engine"
)

const (
	docDatabricks = "docs/azure-setup.md#tables-with-row-filters-or-column-masks"
	// maxSensitive bounds the tables looked up per source by sensitiveTablesCheck.
	maxSensitive = 20
)

// databricksCheck (#10): the SQL warehouse answers. The error is
// classified, its text never shown.
func databricksCheck() Check {
	return Check{ID: "databricks", Title: "Databricks SQL warehouse", Needs: []string{"config"}, Run: func(ctx context.Context, s *State) Result {
		cfg := s.Cfg.Databricks
		if cfg == nil {
			return Result{Status: StatusSkip, Message: "no databricks block: no endpoint can run on Databricks"}
		}
		hc := *httpClient(s)
		hc.Timeout = 0 // a statement may last longer; the client has its own limit
		start := time.Now()
		_, err := dbxsql.New(*cfg, s.Cfg.Secret, dbxsql.Options{HTTP: &hc}).Query(ctx, dbxsql.Statement{SQL: "SELECT 1", MaxRows: 1})
		if err == nil {
			return Result{Status: StatusOK, Message: fmt.Sprintf("SELECT 1 answered in %s (this check starts the warehouse, which Databricks bills)",
				time.Since(start).Round(100*time.Millisecond))}
		}
		msg, fix := classifyWarehouse(err, cfg)
		return Result{Status: StatusFail, Message: msg, Fix: fix, Doc: docDatabricks}
	}}
}

func classifyWarehouse(err error, cfg *config.DatabricksConfig) (msg, fix string) {
	var se *dbxoauth.StatusError
	if errors.As(err, &se) {
		msg = fmt.Sprintf("token request refused: HTTP %d", se.Code)
		switch {
		case se.Code == http.StatusForbidden:
			return msg, fmt.Sprintf("the secret is not allowed for scope %q: create the OAuth secret of the service principal with the scope sql:restricted-query", cfg.OAuth.Scope)
		case se.Code >= 500:
			return msg, "retry later; check the workspace status"
		}
		return msg, "the client ID or secret is wrong or expired: generate a new Databricks OAuth secret and update " + cfg.OAuth.ClientSecretEnv
	}
	if errors.Is(err, engine.ErrTimeout) {
		return fmt.Sprintf("no answer within %s", cfg.Timeout), "use a serverless warehouse, which starts in a few seconds, and check that it can start"
	}
	var de *dbxsql.Error
	if !errors.As(err, &de) {
		return "the statement could not be run", "retry later"
	}
	if de.HTTP == 0 {
		return "cannot reach the workspace, or invalid answer", "check databricks.endpoint and that Écluse can reach the workspace (egress, DNS, proxy), then retry"
	}
	msg = fmt.Sprintf("SELECT 1 refused: HTTP %d", de.HTTP)
	if de.Code != "" {
		msg += " (" + de.Code + ")"
	}
	switch {
	case de.HTTP == http.StatusNotFound:
		return msg, "check databricks.warehouse_id: the warehouse does not exist in this workspace"
	case de.Cause == engine.FailureDenied:
		return msg, "give the service principal the workspace-consume entitlement and CAN USE on the warehouse; check the workspace IP access list"
	case de.Cause == engine.FailureUnavailable:
		return msg, "retry later; check that the warehouse can start"
	}
	return msg, "check the databricks block of the configuration"
}

// governedTable is a table and what Unity Catalog applies when it is read.
type governedTable struct {
	TableID   string `json:"table_id"`
	RowFilter *struct {
		Function string `json:"function_name"`
	} `json:"row_filter"`
	// The effective ones include the policies set by tags (ABAC).
	EffectiveRowFilters []json.RawMessage `json:"effective_row_filters"`
	Columns             []struct {
		Mask *struct {
			Function string `json:"function_name"`
		} `json:"mask"`
		EffectiveMasks []json.RawMessage `json:"effective_masks"`
	} `json:"columns"`
}

func (t governedTable) governed() bool {
	if t.RowFilter != nil || len(t.EffectiveRowFilters) > 0 {
		return true
	}
	for _, c := range t.Columns {
		if c.Mask != nil || len(c.EffectiveMasks) > 0 {
			return true
		}
	}
	return false
}

func (c unityClient) table(ctx context.Context, fullName string) (t governedTable, err error) {
	err = c.do(ctx, http.MethodGet, "/api/2.1/unity-catalog/tables/"+url.PathEscape(fullName), nil, nil, &t)
	return t, err
}

// refused reports an answer of Unity Catalog that denies access: the table is
// hidden, not granted, or protected by a row filter or a mask (HTTP 400).
func refused(err error) bool {
	var ae *apiError
	if !errors.As(err, &ae) {
		return false
	}
	switch ae.Status {
	case http.StatusBadRequest, http.StatusForbidden, http.StatusNotFound:
		return true
	}
	return false
}

// sensitiveTablesCheck (#11): the files of the databricks_only tables are out
// of reach for the DuckDB service principal, and no table read by a DuckDB
// endpoint has a row filter or a column mask.
func sensitiveTablesCheck() Check {
	return Check{ID: "sensitive-tables", Title: "Tables left to Databricks", Needs: []string{"config"}, Run: func(ctx context.Context, s *State) Result {
		used := s.Cfg.Databricks != nil
		for _, src := range s.Cfg.Sources {
			used = used || len(src.DatabricksOnly) > 0
		}
		if !used {
			return Result{Status: StatusSkip, Message: "no databricks block and no databricks_only table"}
		}
		return perSource(s, "", func(src config.SourceConfig) outcome {
			if isLab(src) {
				return outcome{status: StatusSkip, msg: "not Databricks"}
			}
			c, ok := client(s, src)
			if !ok {
				return outcome{status: StatusSkip, msg: "skipped: no token"}
			}
			return sensitiveTables(ctx, s, src, c)
		})
	}}
}

func sensitiveTables(ctx context.Context, s *State, src config.SourceConfig, c unityClient) outcome {
	var exposed, governed, unknown, missing, notes []string
	limit := func(list []string, what string) []string {
		if len(list) <= maxSensitive {
			return list
		}
		notes = append(notes, fmt.Sprintf("first %d of %d %s checked", maxSensitive, len(list), what))
		return list[:maxSensitive]
	}
	patterns := slices.Clone(s.Cfg.DatabricksOnlyPatterns(src.Name))
	// Named tables first: the schemas share what is left of the limit.
	slices.SortStableFunc(patterns, func(a, b string) int {
		return strings.Compare(wholeSchema(a), wholeSchema(b))
	})
	patterns = limit(patterns, "databricks_only entries")
	left, denied := maxSensitive, 0
	for i, p := range patterns {
		name := src.Catalog + "." + p
		ts, more, err := c.protected(ctx, src.Catalog, p, max(1, left/(len(patterns)-i)))
		var ae *apiError
		switch {
		case errors.As(err, &ae) && ae.Status == http.StatusNotFound, err == nil && len(ts) == 0 && !more:
			missing = append(missing, name)
			continue
		case err != nil && refused(err):
			denied++
			continue
		case err != nil || len(ts) == 0:
			unknown = append(unknown, name)
			continue
		case more:
			notes = append(notes, fmt.Sprintf("only the first %d tables of %s", len(ts), name))
		}
		left -= len(ts)
		for _, t := range ts {
			full := src.Catalog + "." + t.Schema + "." + t.Name
			switch err := creds(ctx, s, src, t); {
			case err == nil:
				exposed = append(exposed, full)
			case refused(err):
				denied++
			default:
				unknown = append(unknown, full)
			}
		}
	}
	if len(missing) > 0 {
		notes = append(notes, "not found, or hidden from the source, check the spelling: "+strings.Join(missing, ", "))
	}
	if s.EndpointTables == nil {
		notes = append(notes, "row filters and column masks of the published tables are checked on the Diagnostic page")
	} else {
		var tables []string
		for _, t := range s.EndpointTables() {
			if rest, ok := strings.CutPrefix(t, src.Name+"."); ok {
				tables = append(tables, src.Catalog+"."+rest)
			}
		}
		for _, name := range limit(tables, "published tables") {
			t, err := c.table(ctx, name)
			switch {
			case err != nil:
				unknown = append(unknown, name)
			case t.governed():
				governed = append(governed, name)
			}
		}
	}

	o := outcome{status: StatusOK, doc: docDatabricks}
	switch {
	case len(patterns) == 0:
		o.msg = "no databricks_only table"
	case denied == 0:
		o.msg = "no databricks_only table to check"
	case denied == 1:
		o.msg = "DuckDB was refused the one databricks_only table checked"
	default:
		o.msg = fmt.Sprintf("DuckDB was refused the %d tables of databricks_only checked", denied)
	}
	var msgs []string
	if len(exposed) > 0 {
		msgs = append(msgs, "DuckDB can read the files of "+strings.Join(exposed, ", "))
		o.fix = "revoke SELECT on these tables from the service principal of the source, and keep it for the one of the databricks block"
	}
	if len(governed) > 0 {
		msgs = append(msgs, "endpoints run by DuckDB read tables with a row filter or a column mask: "+strings.Join(governed, ", "))
		if o.fix == "" {
			o.fix = "add these tables to databricks_only and publish them with engine: databricks"
		}
	}
	if len(unknown) > 0 {
		msgs = append(msgs, "not verified: "+strings.Join(unknown, ", "))
		if o.fix == "" {
			o.fix = "retry later; see the unity-access check"
		}
	}
	if len(msgs) > 0 {
		o.status, o.msg = StatusWarn, strings.Join(msgs, "; ")
	}
	if len(notes) > 0 {
		o.msg += " (" + strings.Join(notes, "; ") + ")"
	}
	return o
}

// wholeSchema returns "1" for a schema.* pattern and "0" for a table.
func wholeSchema(pattern string) string {
	if strings.HasSuffix(pattern, ".*") {
		return "1"
	}
	return "0"
}

// protected returns the tables of a databricks_only pattern: the named one,
// or at most want tables with storage of the schema; more reports that the
// schema holds others.
func (c unityClient) protected(ctx context.Context, catalog, pattern string, want int) (ts []tableInfo, more bool, err error) {
	if schema, ok := strings.CutSuffix(pattern, ".*"); ok {
		ts, more, err = c.tables(ctx, catalog, schema, want, func(string) bool { return false })
		if len(ts) > want {
			ts, more = ts[:want], true
		}
		return ts, more, err
	}
	schema, name, _ := strings.Cut(pattern, ".")
	t, err := c.table(ctx, catalog+"."+pattern)
	if err != nil {
		return nil, false, err
	}
	return []tableInfo{{Schema: schema, Name: name, TableID: t.TableID}}, false, nil
}
