package sqlcheck

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
)

const (
	explainSeqScanRowThreshold = 1000
	explainSortRowThreshold    = 500
	explainSortCostThreshold   = 100
)

type explainEnvelope struct {
	Plan explainNode `json:"Plan"`
}

type explainNode struct {
	NodeType     string        `json:"Node Type"`
	RelationName string        `json:"Relation Name"`
	Alias        string        `json:"Alias"`
	Filter       string        `json:"Filter"`
	JoinFilter   string        `json:"Join Filter"`
	IndexName    string        `json:"Index Name"`
	SortKey      []string      `json:"Sort Key"`
	StartupCost  float64       `json:"Startup Cost"`
	TotalCost    float64       `json:"Total Cost"`
	PlanRows     float64       `json:"Plan Rows"`
	Plans        []explainNode `json:"Plans"`
}

func isExplainableKind(kind string) bool {
	switch kind {
	case "SELECT", "WITH", "INSERT", "UPDATE", "DELETE", "VALUES", "TABLE":
		return true
	default:
		return false
	}
}

// explainQuery obtains PostgreSQL's planner JSON output without executing the query.
func explainQuery(ctx context.Context, db *sql.DB, query string, nParams int) (*explainNode, error) {
	conn, err := db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	defer conn.Close()

	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	var rawJSON []byte
	if nParams > 0 {
		// Best-effort for PostgreSQL 12+: force a generic plan so NULL placeholders
		// do not collapse NOT NULL equality filters into Result one-time filters.
		_, _ = tx.ExecContext(ctx, "SET LOCAL plan_cache_mode = force_generic_plan")

		if _, err := tx.ExecContext(ctx, "PREPARE _sqlcheck_perf AS "+query); err != nil {
			return nil, err
		}
		nulls := strings.Repeat("NULL, ", nParams)
		nulls = strings.TrimSuffix(nulls, ", ")
		execSQL := fmt.Sprintf("EXPLAIN (FORMAT JSON) EXECUTE _sqlcheck_perf(%s)", nulls)
		if err := tx.QueryRowContext(ctx, execSQL).Scan(&rawJSON); err != nil {
			return nil, err
		}
	} else {
		if err := tx.QueryRowContext(ctx, "EXPLAIN (FORMAT JSON) "+query).Scan(&rawJSON); err != nil {
			return nil, err
		}
	}

	return parseExplainJSON(rawJSON)
}

func parseExplainJSON(raw []byte) (*explainNode, error) {
	var envelopes []explainEnvelope
	if err := json.Unmarshal(raw, &envelopes); err != nil {
		return nil, err
	}
	if len(envelopes) == 0 {
		return nil, fmt.Errorf("empty EXPLAIN JSON output")
	}
	return &envelopes[0].Plan, nil
}

// analyzeExplainPlan inspects a PostgreSQL plan tree for sequential scans and costly sorts.
func analyzeExplainPlan(root *explainNode, schema *SchemaInfo) []string {
	if root == nil {
		return nil
	}
	var findings []string
	seen := make(map[string]bool)
	add := func(msg string) {
		if !seen[msg] {
			seen[msg] = true
			findings = append(findings, msg)
		}
	}

	var walk func(n *explainNode)
	walk = func(n *explainNode) {
		switch n.NodeType {
		case "Seq Scan":
			analyzeSeqScan(n, schema, add)
		case "Sort":
			if len(n.SortKey) > 0 && (n.PlanRows >= explainSortRowThreshold || n.TotalCost >= explainSortCostThreshold) {
				add(fmt.Sprintf(
					"EXPLAIN Sort on (%s) (estimated rows: %.0f, cost: %.1f) — consider an index matching the sort order",
					strings.Join(n.SortKey, ", "), n.PlanRows, n.TotalCost,
				))
			}
		}
		for i := range n.Plans {
			walk(&n.Plans[i])
		}
	}
	walk(root)
	return findings
}

func analyzeSeqScan(n *explainNode, schema *SchemaInfo, add func(string)) {
	tbl, hasSchema := schema.ResolveTable(n.RelationName)
	estRows := n.PlanRows
	if hasSchema && float64(tbl.EstimatedRows) > estRows {
		estRows = float64(tbl.EstimatedRows)
	}

	if n.Filter != "" {
		if hasSchema && !filterHasLeadingIndex(n.Filter, tbl) {
			add(fmt.Sprintf("EXPLAIN Seq Scan on %s with filter %s (no supporting index)", n.RelationName, n.Filter))
			return
		}
		if estRows >= explainSeqScanRowThreshold {
			add(fmt.Sprintf("EXPLAIN Seq Scan on %s (estimated rows: %.0f, filter: %s)", n.RelationName, estRows, n.Filter))
		}
		return
	}

	if estRows >= explainSeqScanRowThreshold {
		add(fmt.Sprintf("EXPLAIN full Seq Scan on %s without filter (estimated rows: %.0f)", n.RelationName, estRows))
	}
}

// filterHasLeadingIndex reports whether any column referenced in an EXPLAIN Filter
// string is covered by a usable leading index on tbl.
func filterHasLeadingIndex(filter string, tbl *TableInfo) bool {
	if tbl == nil {
		return false
	}
	for _, tok := range tokenizeSQL(filter) {
		if tok.kind != tokWord && tok.kind != tokQuotedIdent {
			continue
		}
		col := strings.ToLower(tok.raw)
		if _, isCol := tbl.Columns[col]; isCol && tbl.HasLeadingIndex(col) {
			return true
		}
	}
	return false
}
