// Package contract checks that every field a Kibana dashboard reads
// is actually produced by the collector.
//
// Dashboards are read straight from a checkout of github.com/elastic/integrations
// (packages/*otel*/kibana/dashboard/*.json).
//
// Run (after the collector has shipped fixtures into a local, unsecured Elasticsearch):
//
//	go test -v ./integration_tests/                        # every OTel package
//	PACKAGE=system_otel go test -v ./integration_tests/    # one package
//
// Known, accepted failures are listed in skips/<package>.txt (see skips_test.go).
// ES_URL overrides the default http://localhost:9200.
package contract

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"
)

// ---------- 1. Extract the contract from a dashboard ----------

// Contract is everything a dashboard needs from Elasticsearch.
type Contract struct {
	Fields   map[string]struct{} // fields read by Lens panels and KQL queries
	Patterns map[string]struct{} // index patterns / data view titles
	ESQL     map[string]struct{} // ES|QL queries (deduplicated), executed rather than parsed
}

var (
	quoted   = regexp.MustCompile(`"[^"]*"`)
	kqlField = regexp.MustCompile(`([A-Za-z_@][\w.@]*)\s*:`)
)

// Extract reads a saved-object export (single JSON or ndjson).
func Extract(path string) (*Contract, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	c := &Contract{Fields: map[string]struct{}{}, Patterns: map[string]struct{}{}, ESQL: map[string]struct{}{}}
	dec := json.NewDecoder(f)
	for {
		var obj map[string]any
		if err := dec.Decode(&obj); err == io.EOF {
			break
		} else if err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		// A data view exported alongside the dashboard.
		if obj["type"] == "index-pattern" {
			if attrs, ok := obj["attributes"].(map[string]any); ok {
				if title, ok := attrs["title"].(string); ok {
					c.Patterns[title] = struct{}{}
				}
			}
		}
		// Data views the dashboard points at. In integration packages the
		// reference id is the pattern itself ("metrics-*"); ids without a
		// wildcard are opaque saved-object ids and are skipped.
		if refs, ok := obj["references"].([]any); ok {
			for _, r := range refs {
				m, _ := r.(map[string]any)
				if id, _ := m["id"].(string); m["type"] == "index-pattern" && strings.Contains(id, "*") {
					c.Patterns[id] = struct{}{}
				}
			}
		}
		c.walk("", obj)
	}
	return c, nil
}

// walk visits every node in the JSON tree and picks out the keys we know
// carry field names. Walking generically, instead of modelling the full
// saved-object schema, keeps this working across Kibana versions.
func (c *Contract) walk(key string, v any) {
	switch t := v.(type) {
	case map[string]any:
		if key == "adHocDataViews" { // data views defined inline in a panel
			for _, dv := range t {
				if m, ok := dv.(map[string]any); ok {
					if title, ok := m["title"].(string); ok {
						c.Patterns[title] = struct{}{}
					}
				}
			}
		}
		for k, child := range t {
			c.walk(k, child)
		}
	case []any:
		for _, child := range t {
			c.walk(key, child)
		}
	case string:
		switch {
		case strings.HasSuffix(key, "JSON"):
			// panelsJSON, searchSourceJSON etc. are JSON stored as a string.
			var nested any
			if json.Unmarshal([]byte(t), &nested) == nil {
				c.walk("", nested)
			}
		case key == "sourceField":
			// Lens: the field a column aggregates or breaks down by.
			if t != "___records___" { // "count of records" has no field
				c.Fields[t] = struct{}{}
			}
		case key == "esql":
			c.ESQL[t] = struct{}{}
		case key == "query":
			// KQL filter, e.g. `service.name: "checkout" and http.response.status_code >= 500`.
			// Approximate: strip quoted values, take whatever precedes a colon.
			for _, m := range kqlField.FindAllStringSubmatch(quoted.ReplaceAllString(t, ""), -1) {
				c.Fields[m[1]] = struct{}{}
			}
		}
	}
}

// ---------- 2. Ask Elasticsearch ----------

func esDo(t *testing.T, method, path string, body any) map[string]any {
	t.Helper()
	out, err := esTry(method, path, body)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// esTry is esDo without the fatal, for calls where an error is the finding.
func esTry(method, path string, body any) (map[string]any, error) {
	var rdr io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rdr = bytes.NewReader(b)
	}
	base := os.Getenv("ES_URL")
	if base == "" {
		base = "http://localhost:9200"
	}
	req, err := http.NewRequest(method, base+path, rdr)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 300 {
		return nil, fmt.Errorf("%s %s: %s: %s", method, path, resp.Status, raw)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// fieldCaps returns field -> set of types across all matching indices.
func fieldCaps(t *testing.T, pattern string, fields []string) map[string][]string {
	path := "/" + pattern + "/_field_caps?fields=" + url.QueryEscape(strings.Join(fields, ","))
	res := esDo(t, http.MethodGet, path, nil)
	out := map[string][]string{}
	if fs, ok := res["fields"].(map[string]any); ok {
		for name, byType := range fs {
			for typ := range byType.(map[string]any) {
				out[name] = append(out[name], typ)
			}
		}
	}
	return out
}

// docCount returns how many documents actually contain the field.
func docCount(t *testing.T, pattern, field string) int {
	res := esDo(t, http.MethodPost, "/"+pattern+"/_count", map[string]any{
		"query": map[string]any{"exists": map[string]any{"field": field}},
	})
	n, _ := res["count"].(float64)
	return int(n)
}

// ---------- 3. ES|QL panels ----------

var esqlParam = regexp.MustCompile(`\?\??[A-Za-z_]\w*`)

// lookback is the time range handed to the dashboards' ?_tstart / ?_tend.
// It has to cover the timestamps of the fixtures the collector shipped.
const lookback = 24 * time.Hour

// checkESQL runs one panel query the way Kibana would and reports what is wrong
// with the result, or "" if the panel would render data.
//
// "No error" is not enough: many of these dashboards start with
// `SET unmapped_fields = "nullify"`, which turns a missing field into nulls
// instead of an error. So a column that is null in every row is a failure too.
func checkESQL(q string) (problem string, skipped bool) {
	now := time.Now().UTC()
	var params []any
	seen := map[string]bool{}
	for _, p := range esqlParam.FindAllString(q, -1) {
		if seen[p] {
			continue
		}
		seen[p] = true
		switch p {
		case "?_tstart":
			params = append(params, map[string]any{"_tstart": now.Add(-lookback).Format(time.RFC3339)})
		case "?_tend":
			params = append(params, map[string]any{"_tend": now.Format(time.RFC3339)})
		default:
			// Bound to a dashboard control (?instance, ?service_name, ...).
			// Needs a value chosen per dashboard; not handled here.
			return "", true
		}
	}
	body := map[string]any{"query": q + "\n| LIMIT 100"}
	if params != nil {
		body["params"] = params
	}
	res, err := esTry(http.MethodPost, "/_query", body)
	if err != nil {
		return err.Error(), false
	}
	cols, _ := res["columns"].([]any)
	rows, _ := res["values"].([]any)
	if len(rows) == 0 {
		return "returned no rows", false
	}
	for i, col := range cols {
		allNull := true
		for _, r := range rows {
			if row, _ := r.([]any); i < len(row) && row[i] != nil {
				allNull = false
				break
			}
		}
		if allNull {
			m, _ := col.(map[string]any)
			name, _ := m["name"].(string)
			return fmt.Sprintf("column %q is null in every row (source field missing?)", name), false
		}
	}
	return "", false
}

// ---------- 4. The test ----------

func TestDashboardContract(t *testing.T) {
	root := os.Getenv("INTEGRATIONS_DIR")
	if root == "" {
		root = ".." // this file lives in <repo>/integration_tests/
	}
	pkg := os.Getenv("PACKAGE")
	if pkg == "" {
		pkg = "*otel*"
	}
	files, _ := filepath.Glob(filepath.Join(root, "packages", pkg, "kibana", "dashboard", "*.json"))
	if len(files) == 0 {
		t.Fatalf("no dashboards found for package %q under %s", pkg, root)
	}
	allSkips := map[string][]*skip{} // package name -> its skip list
	for _, file := range files {
		pkgName := filepath.Base(filepath.Dir(filepath.Dir(filepath.Dir(file))))
		if _, ok := allSkips[pkgName]; !ok {
			allSkips[pkgName] = loadSkips(t, pkgName)
		}
		skips := allSkips[pkgName]

		name := pkgName + "/" + filepath.Base(file)
		t.Run(name, func(t *testing.T) {
			c, err := Extract(file)
			if err != nil {
				t.Fatal(err)
			}

			pattern := "logs-*,metrics-*,traces-*" // fallback if the export has no data view
			if len(c.Patterns) > 0 {
				pattern = strings.Join(keys(c.Patterns), ",")
			}
			fields := keys(c.Fields)
			var caps map[string][]string
			if len(fields) > 0 { // ES|QL-only dashboards have no Lens fields
				caps = fieldCaps(t, pattern, fields)
			}

			for _, field := range fields {
				types, mapped := caps[field]
				switch {
				case !mapped:
					fail(t, skips, "%s: not mapped in %s (renamed or dropped?)", field, pattern)
				case len(types) > 1:
					fail(t, skips, "%s: type conflict %v", field, types)
				case docCount(t, pattern, field) == 0:
					fail(t, skips, "%s: mapped as %s but no documents contain it", field, types[0])
				}
			}

			skipped := 0
			for _, q := range keys(c.ESQL) {
				problem, skip := checkESQL(q)
				if skip {
					skipped++
				} else if problem != "" {
					fail(t, skips, "ES|QL panel: %s\n%s", problem, q)
				}
			}
			if skipped > 0 {
				t.Logf("%d ES|QL queries skipped: they use dashboard control variables", skipped)
			}
		})
	}
	// A skip that matched nothing is stale and has to be removed.
	for pkgName, skips := range allSkips {
		checkStale(t, pkgName, skips)
	}
}

func keys(m map[string]struct{}) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
