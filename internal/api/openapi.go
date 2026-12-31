package api

import (
	"net/http"
	"strconv"

	"github.com/Samibgh/ecluse/internal/auth"
	"github.com/Samibgh/ecluse/internal/endpoints"
)

// apiVersion is the version announced in the OpenAPI info block.
const apiVersion = "v0"

// openAPI serves the OpenAPI document of the endpoints the caller may execute.
func (s *Server) openAPI(w http.ResponseWriter, _ *http.Request, p auth.Principal) {
	var eps []*endpoints.Endpoint
	for _, ep := range s.d.Registry.List() {
		if MayExecute(p, ep) {
			eps = append(eps, ep)
		}
	}
	writeJSON(w, BuildOpenAPI(eps, s.d.Cfg.Server.PublicURL))
}

// BuildOpenAPI describes eps as an OpenAPI 3.1 document. publicURL, when not
// empty, is announced as the server URL.
func BuildOpenAPI(eps []*endpoints.Endpoint, publicURL string) map[string]any {
	errRef := map[string]any{"$ref": "#/components/schemas/Error"}
	errResp := func(desc string) map[string]any {
		return map[string]any{
			"description": desc,
			"content":     map[string]any{mimeJSON: map[string]any{"schema": errRef}},
		}
	}
	paths := map[string]any{}
	for _, ep := range eps {
		params := []any{}
		for _, pr := range ep.Params {
			params = append(params, openAPIParam(pr))
		}
		responses := map[string]any{
			"200": map[string]any{
				"description": "Query result",
				"content":     map[string]any{mimeJSON: map[string]any{"schema": map[string]any{"$ref": "#/components/schemas/Result"}}},
			},
			"400": errResp("Invalid parameter"),
			"401": errResp("Authentication required"),
			"403": errResp("Insufficient role"),
			"404": errResp("Unknown endpoint"),
			"422": errResp("Result exceeds the row limit"),
			"503": errResp("Data sources are not attached yet"),
			"504": errResp("Query timed out"),
		}
		if ep.Engine == endpoints.EngineDatabricks {
			responses["429"] = errResp("Too many queries on the SQL warehouse, retry later")
			responses["503"] = errResp("Databricks is not available")
		}
		paths["/api/v1/endpoints/"+ep.Name] = map[string]any{"get": map[string]any{
			"operationId": ep.Name,
			"summary":     ep.Name,
			"description": ep.Description,
			"security":    []any{map[string]any{"bearerAuth": []any{}}},
			"parameters":  params,
			"responses":   responses,
		}}
	}
	doc := map[string]any{
		"openapi": "3.1.0",
		"info":    map[string]any{"title": "Écluse", "version": apiVersion},
		"paths":   paths,
		"components": map[string]any{
			"securitySchemes": map[string]any{"bearerAuth": map[string]any{"type": "http", "scheme": "bearer"}},
			"schemas": map[string]any{
				"Error": map[string]any{
					"type": "object",
					"properties": map[string]any{"error": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"code":    map[string]any{"type": "string"},
							"message": map[string]any{"type": "string"},
						},
					}},
				},
				"Result": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"columns": map[string]any{"type": "array", "items": map[string]any{
							"type": "object",
							"properties": map[string]any{
								"name": map[string]any{"type": "string"},
								"type": map[string]any{"type": "string"},
							},
						}},
						"rows": map[string]any{"type": "array", "items": map[string]any{"type": "array"}},
						"meta": map[string]any{"type": "object", "properties": map[string]any{
							"cached":      map[string]any{"type": "boolean"},
							"duration_ms": map[string]any{"type": "integer"},
							"row_count":   map[string]any{"type": "integer"},
							"stale": map[string]any{"type": "boolean",
								"description": "The source is unavailable: this is a cached result past its lifetime."},
							"age_seconds": map[string]any{"type": "integer",
								"description": "Age of a cached result; 0 when the query just ran."},
						}},
					},
				},
			},
		},
	}
	if publicURL != "" {
		doc["servers"] = []any{map[string]any{"url": publicURL}}
	}
	return doc
}

func openAPIParam(pr endpoints.Param) map[string]any {
	schema := map[string]any{}
	switch pr.Type {
	case endpoints.TypeInteger, endpoints.TypeBigint:
		schema["type"] = "integer"
	case endpoints.TypeDouble:
		schema["type"] = "number"
	case endpoints.TypeBoolean:
		schema["type"] = "boolean"
	case endpoints.TypeDate:
		schema["type"], schema["format"] = "string", "date"
	case endpoints.TypeTimestamp:
		schema["type"], schema["format"] = "string", "date-time"
	default:
		schema["type"] = "string"
	}
	if pr.Default != nil {
		schema["default"] = typedDefault(schema["type"].(string), *pr.Default)
	}
	out := map[string]any{"name": pr.Name, "in": "query", "required": pr.Required, "schema": schema}
	if pr.Description != "" {
		out["description"] = pr.Description
	}
	return out
}

// typedDefault converts a default to the JSON type of its schema, falling
// back to the raw string when it does not parse.
func typedDefault(typ, v string) any {
	switch typ {
	case "integer":
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			return n
		}
	case "number":
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			return f
		}
	case "boolean":
		if b, err := strconv.ParseBool(v); err == nil {
			return b
		}
	}
	return v
}
