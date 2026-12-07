package sqlcheck

import (
	"go/token"
	"strings"
	"testing"

	"golang.org/x/tools/go/analysis"
)

func TestTokenizeSQL(t *testing.T) {
	query := `
		-- line comment with SELECT * FROM fake
		SELECT u.id, "Select", E'it\'s %ok', $$WHERE ignored = 1$$
		/* nested /* comment */ still ignored */
		FROM users u
		WHERE u.email = $1 AND u.name LIKE '%bob'
	`
	toks := tokenizeSQL(query)
	for _, tok := range toks {
		if tok.kind == tokWord && tok.upper == "FAKE" {
			t.Fatalf("expected line comment to be stripped, found token %+v", tok)
		}
		if tok.kind == tokWord && tok.upper == "IGNORED" {
			t.Fatalf("expected block/dollar-quoted text not to emit keyword token, found %+v", tok)
		}
	}

	var foundParam, foundQuotedIdent, foundLikePattern bool
	for _, tok := range toks {
		if tok.kind == tokParam && tok.raw == "$1" {
			foundParam = true
		}
		if tok.kind == tokQuotedIdent && tok.raw == "Select" {
			foundQuotedIdent = true
		}
		if tok.kind == tokString && tok.raw == "%bob" {
			foundLikePattern = true
		}
	}
	if !foundParam || !foundQuotedIdent || !foundLikePattern {
		t.Fatalf("missing expected tokens: param=%v quoted=%v like=%v", foundParam, foundQuotedIdent, foundLikePattern)
	}
}

func TestParseSQLQuery_ClausesAndAntiPatterns(t *testing.T) {
	t.Run("select star and leading wildcard and non-sargable", func(t *testing.T) {
		q := `SELECT * FROM users u WHERE LOWER(u.email) = $1 AND u.name LIKE '%alice'`
		pq := parseSQLQuery(q)

		if !pq.HasSelectStar {
			t.Error("expected HasSelectStar to be true")
		}
		if len(pq.LeadingWildcardLikes) != 1 || pq.LeadingWildcardLikes[0] != "%alice" {
			t.Errorf("expected leading wildcard %%alice, got %v", pq.LeadingWildcardLikes)
		}
		if len(pq.NonSargableCols) != 1 || pq.NonSargableCols[0].Column != "email" {
			t.Errorf("expected non-sargable email column, got %+v", pq.NonSargableCols)
		}
		if pq.Aliases["u"] != "users" {
			t.Errorf("expected alias u -> users, got %v", pq.Aliases)
		}
		if pq.HasTopLevelLimit {
			t.Error("expected HasTopLevelLimit to be false")
		}
	})

	t.Run("count star and exists star are not flagged as select star", func(t *testing.T) {
		q := `SELECT COUNT(*) FROM users WHERE EXISTS (SELECT * FROM orders o WHERE o.user_id = users.id)`
		pq := parseSQLQuery(q)

		if pq.HasSelectStar {
			t.Error("expected COUNT(*) and EXISTS(SELECT * ...) not to trigger HasSelectStar")
		}
		if !pq.HasTopLevelAggregate {
			t.Error("expected HasTopLevelAggregate to be true")
		}
	})

	t.Run("cte excluded from physical table refs and join order by extracted", func(t *testing.T) {
		q := `
			WITH recent_orders AS (
				SELECT id, user_id FROM orders WHERE status = 'paid'
			)
			SELECT u.id, ro.id
			FROM users u
			JOIN recent_orders ro ON ro.user_id = u.id
			WHERE (u.country = $1 OR u.tier = $2)
			ORDER BY u.created_at DESC
			LIMIT 20
		`
		pq := parseSQLQuery(q)

		for _, tbl := range pq.TableRefs {
			if tbl == "recent_orders" {
				t.Errorf("expected CTE name recent_orders not to be in TableRefs: %v", pq.TableRefs)
			}
		}
		if !pq.HasTopLevelLimit {
			t.Error("expected HasTopLevelLimit to be true")
		}

		seen := make(map[string]string)
		for _, u := range pq.ColumnUsages {
			seen[u.Column] = u.Clause
		}
		if seen["status"] != "WHERE" || seen["country"] != "WHERE" || seen["tier"] != "WHERE" {
			t.Errorf("expected WHERE columns status/country/tier, got %v", seen)
		}
		if seen["created_at"] != "ORDER BY" {
			t.Errorf("expected ORDER BY column created_at, got %v", seen)
		}
	})

	t.Run("extract from does not pollute table refs", func(t *testing.T) {
		q := `SELECT id FROM events WHERE EXTRACT(YEAR FROM created_at) = 2026`
		pq := parseSQLQuery(q)

		if len(pq.TableRefs) != 1 || pq.TableRefs[0] != "events" {
			t.Errorf("expected only [events] in TableRefs, got %v", pq.TableRefs)
		}
		if len(pq.NonSargableCols) != 1 || pq.NonSargableCols[0].Column != "created_at" {
			t.Errorf("expected created_at to be flagged non-sargable, got %+v", pq.NonSargableCols)
		}
	})
}

func TestSchemaInfo_HasLeadingIndex(t *testing.T) {
	tbl := &TableInfo{
		Schema: "public",
		Name:   "orders",
		Columns: map[string]ColumnInfo{
			"id":         {Name: "id", IsPrimaryKey: true},
			"user_id":    {Name: "user_id"},
			"status":     {Name: "status"},
			"deleted_at": {Name: "deleted_at"},
			"tags":       {Name: "tags"},
		},
		Indexes: []IndexInfo{
			{Name: "orders_pkey", Columns: []string{"id"}, AccessMethod: "btree", IsPrimary: true, IsUnique: true},
			{Name: "idx_user_status", Columns: []string{"user_id", "status"}, AccessMethod: "btree"},
			{Name: "idx_partial_deleted", Columns: []string{"deleted_at"}, AccessMethod: "btree", IsPartial: true},
			{Name: "idx_tags_gin", Columns: []string{"tags"}, AccessMethod: "gin"},
		},
	}

	if !tbl.HasLeadingIndex("id") {
		t.Error("expected primary key id to have leading index")
	}
	if !tbl.HasLeadingIndex("user_id") {
		t.Error("expected leading composite column user_id to have leading index")
	}
	if tbl.HasLeadingIndex("status") {
		t.Error("expected non-leading composite column status NOT to satisfy HasLeadingIndex")
	}
	if tbl.HasLeadingIndex("deleted_at") {
		t.Error("expected partial index NOT to satisfy general HasLeadingIndex")
	}
	if !tbl.HasLeadingIndex("tags") {
		t.Error("expected GIN index on tags to satisfy HasLeadingIndex")
	}
}

func TestCheckColumnType(t *testing.T) {
	cases := []struct {
		name     string
		col      ColumnInfo
		wantHint bool
		contains string
	}{
		{"char(n)", ColumnInfo{Name: "code", DataType: "character(10)", TypeName: "bpchar"}, true, "TEXT"},
		{"varchar(n)", ColumnInfo{Name: "email", DataType: "character varying(255)", TypeName: "varchar"}, true, "TEXT"},
		{"unbounded varchar", ColumnInfo{Name: "notes", DataType: "character varying", TypeName: "varchar"}, false, ""},
		{"timestamp", ColumnInfo{Name: "created_at", DataType: "timestamp without time zone", TypeName: "timestamp"}, true, "TIMESTAMPTZ"},
		{"timestamptz", ColumnInfo{Name: "created_at", DataType: "timestamp with time zone", TypeName: "timestamptz"}, false, ""},
		{"json", ColumnInfo{Name: "payload", DataType: "json", TypeName: "json"}, true, "JSONB"},
		{"jsonb", ColumnInfo{Name: "payload", DataType: "jsonb", TypeName: "jsonb"}, false, ""},
		{"money", ColumnInfo{Name: "fee", DataType: "money", TypeName: "money"}, true, "NUMERIC"},
		{"monetary float", ColumnInfo{Name: "unit_price", DataType: "double precision", TypeName: "float8"}, true, "NUMERIC"},
		{"spatial float", ColumnInfo{Name: "latitude", DataType: "double precision", TypeName: "float8"}, false, ""},
		{"int4 pk id", ColumnInfo{Name: "id", DataType: "integer", TypeName: "int4", IsPrimaryKey: true}, true, "BIGINT"},
		{"regular int4", ColumnInfo{Name: "age", DataType: "integer", TypeName: "int4"}, false, ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := checkColumnType(tc.col)
			if tc.wantHint && got == "" {
				t.Fatalf("expected type hint for %+v, got empty", tc.col)
			}
			if !tc.wantHint && got != "" {
				t.Fatalf("expected no hint for %+v, got %q", tc.col, got)
			}
			if tc.contains != "" && !strings.Contains(got, tc.contains) {
				t.Errorf("expected hint %q to contain %q", got, tc.contains)
			}
		})
	}
}

func TestAnalyzeExplainPlan(t *testing.T) {
	schema := &SchemaInfo{
		Tables: map[string]*TableInfo{
			"public.users": {
				Schema:        "public",
				Name:          "users",
				EstimatedRows: 50,
				Columns: map[string]ColumnInfo{
					"id":    {Name: "id", IsPrimaryKey: true},
					"email": {Name: "email"},
				},
				Indexes: []IndexInfo{
					{Name: "users_pkey", Columns: []string{"id"}, AccessMethod: "btree", IsPrimary: true},
				},
			},
		},
	}
	schema.byUnqualified = map[string]*TableInfo{"users": schema.Tables["public.users"]}

	t.Run("seq scan on indexed column in tiny table is suppressed", func(t *testing.T) {
		raw := []byte(`[{
			"Plan": {
				"Node Type": "Seq Scan",
				"Relation Name": "users",
				"Filter": "(id = 1)",
				"Plan Rows": 1
			}
		}]`)
		node, err := parseExplainJSON(raw)
		if err != nil {
			t.Fatalf("parseExplainJSON failed: %v", err)
		}
		if findings := analyzeExplainPlan(node, schema); len(findings) != 0 {
			t.Errorf("expected 0 findings for indexed column on tiny table, got %v", findings)
		}
	})

	t.Run("seq scan on unindexed column and costly sort are flagged", func(t *testing.T) {
		raw := []byte(`[{
			"Plan": {
				"Node Type": "Sort",
				"Sort Key": ["users.email"],
				"Total Cost": 250.5,
				"Plan Rows": 1200,
				"Plans": [{
					"Node Type": "Seq Scan",
					"Relation Name": "users",
					"Filter": "(email = 'a@b.com'::text)",
					"Plan Rows": 1200
				}]
			}
		}]`)
		node, err := parseExplainJSON(raw)
		if err != nil {
			t.Fatalf("parseExplainJSON failed: %v", err)
		}
		findings := analyzeExplainPlan(node, schema)
		if len(findings) != 2 {
			t.Fatalf("expected 2 findings (Sort + Seq Scan), got %v", findings)
		}
	})
}

func TestPerfAggregator_FrequencyAndTypeSummary(t *testing.T) {
	schema := &SchemaInfo{
		Tables:        map[string]*TableInfo{},
		byUnqualified: map[string]*TableInfo{},
	}
	tbl := &TableInfo{
		Schema: "public",
		Name:   "users",
		Columns: map[string]ColumnInfo{
			"id":    {Name: "id", DataType: "integer", TypeName: "int4", IsPrimaryKey: true},
			"email": {Name: "email", DataType: "character varying(255)", TypeName: "varchar"},
			"age":   {Name: "age", DataType: "integer", TypeName: "int4"},
		},
		ColumnOrder: []string{"id", "email", "age"},
		Indexes: []IndexInfo{
			{Name: "users_pkey", Columns: []string{"id"}, AccessMethod: "btree", IsPrimary: true, IsUnique: true},
		},
	}
	schema.Tables["public.users"] = tbl
	schema.byUnqualified["users"] = tbl

	perf := newPerfAnalyzer(1)
	perf.schema = schema
	perf.schemaLoaded = true

	var reports []string
	pass := &analysis.Pass{
		Report: func(d analysis.Diagnostic) {
			reports = append(reports, d.Message)
		},
	}

	pos := token.Pos(1)
	// Query 1: uses email in WHERE and id in WHERE (id is unique, so no LIMIT warning!)
	pq1 := parseSQLQuery("SELECT name FROM users WHERE id = $1 AND email = $2")
	perf.referencedTables["public.users"] = referencedTable{info: tbl, firstPos: pos}
	perf.reportQueryAntiPatterns(pass, pos, "QueryContext", pq1)
	perf.recordColumnUsages(pq1, pos)

	// Query 2: uses email in WHERE again, and age once
	pq2 := parseSQLQuery("SELECT name FROM users WHERE email = $1 AND age > $2")
	perf.reportQueryAntiPatterns(pass, pos, "QueryContext", pq2)
	perf.recordColumnUsages(pq2, pos)

	perf.reportSummary(pass)

	// Expect:
	// - Query 1: no LIMIT warning (id is PK equality)
	// - Query 2: 1 missing LIMIT warning
	// - Summary missing indexes: email (2 times), age (1 time), in descending frequency order
	// - Summary column types: id (int4 PK -> BIGINT), email (varchar(255) -> TEXT)
	var limitCount, emailIdxCount, ageIdxCount, typeHintCount int
	var emailIdxOrder, ageIdxOrder int
	for idx, msg := range reports {
		switch {
		case strings.Contains(msg, "without LIMIT"):
			limitCount++
		case strings.Contains(msg, "CREATE INDEX idx_users_email ON users (email)"):
			emailIdxCount++
			emailIdxOrder = idx
		case strings.Contains(msg, "CREATE INDEX idx_users_age ON users (age)"):
			ageIdxCount++
			ageIdxOrder = idx
		case strings.Contains(msg, "uses type"):
			typeHintCount++
		}
	}

	if limitCount != 1 {
		t.Errorf("expected 1 missing LIMIT diagnostic, got %d; all=%v", limitCount, reports)
	}
	if emailIdxCount != 1 || ageIdxCount != 1 {
		t.Errorf("expected 1 email index and 1 age index suggestion, got email=%d age=%d; all=%v", emailIdxCount, ageIdxCount, reports)
	}
	if emailIdxOrder > ageIdxOrder {
		t.Errorf("expected more frequent column (email) to be reported before age: %v", reports)
	}
	if typeHintCount != 2 {
		t.Errorf("expected 2 deduplicated column type suggestions (id, email), got %d; all=%v", typeHintCount, reports)
	}
}

func TestAnalyzerFlagsRegistered(t *testing.T) {
	if Analyzer.Flags.Lookup("performance") == nil {
		t.Error("expected -performance flag to be registered on Analyzer.Flags")
	}
	if Analyzer.Flags.Lookup("performance-min-uses") == nil {
		t.Error("expected -performance-min-uses flag to be registered on Analyzer.Flags")
	}
}
