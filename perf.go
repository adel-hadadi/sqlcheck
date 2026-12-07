package sqlcheck

import (
	"context"
	"database/sql"
	"go/token"
	"sort"
	"strings"
	"time"

	"golang.org/x/tools/go/analysis"
)

type columnUsageStats struct {
	tableName    string
	columnName   string
	whereCount   int
	joinCount    int
	orderByCount int
	totalCount   int
	firstPos     token.Pos
}

type referencedTable struct {
	info     *TableInfo
	firstPos token.Pos
}

// perfAnalyzer collects per-query and package-wide performance findings.
type perfAnalyzer struct {
	minIndexUses     int
	schema           *SchemaInfo
	schemaLoaded     bool
	columnStats      map[string]*columnUsageStats
	referencedTables map[string]referencedTable
}

func newPerfAnalyzer(minIndexUses int) *perfAnalyzer {
	if minIndexUses < 1 {
		minIndexUses = 1
	}
	return &perfAnalyzer{
		minIndexUses:     minIndexUses,
		columnStats:      make(map[string]*columnUsageStats),
		referencedTables: make(map[string]referencedTable),
	}
}

func (p *perfAnalyzer) ensureSchema(db *sql.DB) {
	if p.schemaLoaded {
		return
	}
	p.schemaLoaded = true
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	schema, err := loadSchemaInfo(ctx, db)
	if err == nil {
		p.schema = schema
	}
}

func (p *perfAnalyzer) analyzeQuery(pass *analysis.Pass, db *sql.DB, pos token.Pos, methodName, query string, nParams int) {
	p.ensureSchema(db)
	pq := parseSQLQuery(query)

	for _, tref := range pq.TableRefs {
		if tbl, ok := p.schema.ResolveTable(tref); ok {
			key := strings.ToLower(tbl.Schema + "." + tbl.Name)
			if _, exists := p.referencedTables[key]; !exists {
				p.referencedTables[key] = referencedTable{info: tbl, firstPos: pos}
			}
		}
	}

	p.reportQueryAntiPatterns(pass, pos, methodName, pq)
	p.recordColumnUsages(pq, pos)

	if isExplainableKind(pq.TopLevelKind) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if plan, err := explainQuery(ctx, db, query, nParams); err == nil {
			for _, msg := range analyzeExplainPlan(plan, p.schema) {
				pass.Reportf(pos, "perf: %s", msg)
			}
		}
	}
}

func (p *perfAnalyzer) reportQueryAntiPatterns(pass *analysis.Pass, pos token.Pos, methodName string, pq ParsedQuery) {
	if pq.HasSelectStar {
		pass.Reportf(pos, "perf: avoid SELECT * — specify required columns explicitly to reduce I/O and enable index-only scans")
	}

	seenLikes := make(map[string]bool)
	for _, pat := range pq.LeadingWildcardLikes {
		if seenLikes[pat] {
			continue
		}
		seenLikes[pat] = true
		pass.Reportf(pos, "perf: leading wildcard pattern %q prevents B-tree index usage; consider pg_trgm (GIN/GiST) or full-text search", pat)
	}

	seenNonSarg := make(map[string]bool)
	for _, u := range pq.NonSargableCols {
		tbl, colName, ok := resolveUsageTarget(pq, p.schema, u)
		label := u.Column
		if ok {
			label = tbl.Name + "." + colName
		}
		if seenNonSarg[label] {
			continue
		}
		seenNonSarg[label] = true
		pass.Reportf(pos, "perf: function or cast on column %s in WHERE prevents standard index usage; consider an expression index or rewriting the predicate", label)
	}

	if (methodName == "Query" || methodName == "QueryContext") &&
		pq.TopLevelKind == "SELECT" &&
		!pq.HasTopLevelLimit &&
		!pq.HasTopLevelAggregate &&
		!hasUniqueWhereEquality(pq, p.schema) {
		pass.Reportf(pos, "perf: SELECT query without LIMIT may return unbounded rows; consider adding LIMIT or keyset pagination")
	}
}

func (p *perfAnalyzer) recordColumnUsages(pq ParsedQuery, pos token.Pos) {
	if p.schema == nil {
		return
	}
	for _, u := range pq.ColumnUsages {
		tbl, colName, ok := resolveUsageTarget(pq, p.schema, u)
		if !ok || tbl.HasLeadingIndex(colName) {
			continue
		}
		key := strings.ToLower(tbl.Schema + "." + tbl.Name + "." + colName)
		stat, exists := p.columnStats[key]
		if !exists {
			stat = &columnUsageStats{
				tableName:  tbl.Name,
				columnName: colName,
				firstPos:   pos,
			}
			p.columnStats[key] = stat
		}
		switch u.Clause {
		case "WHERE":
			stat.whereCount++
		case "JOIN":
			stat.joinCount++
		case "ORDER BY":
			stat.orderByCount++
		}
		stat.totalCount++
	}
}

func (p *perfAnalyzer) reportSummary(pass *analysis.Pass) {
	p.reportMissingIndexes(pass)
	p.reportColumnTypes(pass)
}

func (p *perfAnalyzer) reportMissingIndexes(pass *analysis.Pass) {
	stats := make([]*columnUsageStats, 0, len(p.columnStats))
	for _, st := range p.columnStats {
		if st.totalCount >= p.minIndexUses {
			stats = append(stats, st)
		}
	}
	sort.Slice(stats, func(i, j int) bool {
		if stats[i].totalCount != stats[j].totalCount {
			return stats[i].totalCount > stats[j].totalCount
		}
		if stats[i].tableName != stats[j].tableName {
			return stats[i].tableName < stats[j].tableName
		}
		return stats[i].columnName < stats[j].columnName
	})

	for _, st := range stats {
		idxName := sanitizeIndexIdent("idx_" + st.tableName + "_" + st.columnName)
		pass.Reportf(
			st.firstPos,
			"perf: column %s.%s is used %d time(s) without an index (WHERE: %d, JOIN: %d, ORDER BY: %d); consider: CREATE INDEX %s ON %s (%s)",
			st.tableName, st.columnName, st.totalCount,
			st.whereCount, st.joinCount, st.orderByCount,
			idxName, st.tableName, st.columnName,
		)
	}
}

func (p *perfAnalyzer) reportColumnTypes(pass *analysis.Pass) {
	keys := make([]string, 0, len(p.referencedTables))
	for k := range p.referencedTables {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	for _, k := range keys {
		ref := p.referencedTables[k]
		for _, colKey := range ref.info.ColumnOrder {
			col := ref.info.Columns[colKey]
			if hint := checkColumnType(col); hint != "" {
				pass.Reportf(
					ref.firstPos,
					"perf: column %s.%s uses type %s; %s",
					ref.info.Name, col.Name, col.DataType, hint,
				)
			}
		}
	}
}

func resolveUsageTarget(pq ParsedQuery, schema *SchemaInfo, u ColumnUsage) (*TableInfo, string, bool) {
	if schema == nil {
		return nil, "", false
	}
	colKey := normalizeIdent(u.Column)
	if u.TableOrAlias != "" {
		target := u.TableOrAlias
		if mapped, ok := pq.Aliases[target]; ok {
			target = mapped
		}
		tbl, ok := schema.ResolveTable(target)
		if !ok {
			return nil, "", false
		}
		if col, exists := tbl.Columns[colKey]; exists {
			return tbl, col.Name, true
		}
		return nil, "", false
	}

	var matched *TableInfo
	var matchedCol string
	for _, tref := range pq.TableRefs {
		tbl, ok := schema.ResolveTable(tref)
		if !ok {
			continue
		}
		if col, exists := tbl.Columns[colKey]; exists {
			if matched != nil && matched != tbl {
				return nil, "", false // ambiguous across multiple joined tables
			}
			matched = tbl
			matchedCol = col.Name
		}
	}
	if matched != nil {
		return matched, matchedCol, true
	}
	return nil, "", false
}

func hasUniqueWhereEquality(pq ParsedQuery, schema *SchemaInfo) bool {
	if schema == nil {
		return false
	}
	for _, u := range pq.TopWhereEqCols {
		tbl, colName, ok := resolveUsageTarget(pq, schema, u)
		if ok && tbl.IsUniqueColumn(colName) {
			return true
		}
	}
	return false
}

var monetaryNameHints = []string{
	"price", "amount", "balance", "cost", "total", "fee", "salary", "tax", "revenue", "subtotal", "discount",
}

func isMonetaryColumnName(name string) bool {
	lc := strings.ToLower(name)
	for _, hint := range monetaryNameHints {
		if lc == hint || strings.HasPrefix(lc, hint+"_") || strings.HasSuffix(lc, "_"+hint) {
			return true
		}
	}
	return false
}

// checkColumnType returns an optimization suggestion for suboptimal PostgreSQL column types.
func checkColumnType(col ColumnInfo) string {
	dt := strings.ToLower(col.DataType)
	switch strings.ToLower(col.TypeName) {
	case "bpchar":
		return "consider TEXT instead of " + col.DataType + " to avoid fixed-length space padding"
	case "varchar":
		if strings.HasPrefix(dt, "character varying(") {
			return "consider TEXT instead of " + col.DataType + " (identical storage in PostgreSQL without ALTER TABLE rewrite overhead; add a CHECK constraint if a length limit is required)"
		}
	case "timestamp":
		return "consider TIMESTAMPTZ instead of " + col.DataType + " to avoid timezone ambiguity"
	case "json":
		return "consider JSONB instead of json for faster operations and GIN indexing support"
	case "money":
		return "consider NUMERIC(p, s) instead of money to avoid locale-dependent precision issues"
	case "float4", "float8":
		if isMonetaryColumnName(col.Name) {
			return "consider NUMERIC instead of " + col.DataType + " for monetary values to avoid floating-point rounding errors"
		}
	case "int4":
		if col.IsPrimaryKey && strings.EqualFold(col.Name, "id") {
			return "consider BIGINT (int8) instead of " + col.DataType + " for primary key id to prevent 32-bit sequence exhaustion"
		}
	}
	return ""
}

func sanitizeIndexIdent(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	return b.String()
}
