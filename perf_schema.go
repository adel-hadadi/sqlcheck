package sqlcheck

import (
	"context"
	"database/sql"
	"slices"
	"strings"

	"github.com/lib/pq"
)

// ColumnInfo describes a column on a PostgreSQL table.
type ColumnInfo struct {
	Name         string
	DataType     string
	TypeName     string
	IsPrimaryKey bool
	IsUnique     bool
	IsNotNull    bool
}

// IndexInfo describes an index on a PostgreSQL table.
type IndexInfo struct {
	Name         string
	Columns      []string
	AccessMethod string
	IsUnique     bool
	IsPrimary    bool
	IsPartial    bool
}

// TableInfo holds column, index, and row-count metadata for a PostgreSQL table.
type TableInfo struct {
	Schema        string
	Name          string
	EstimatedRows int64
	Columns       map[string]ColumnInfo
	ColumnOrder   []string
	Indexes       []IndexInfo
}

// SchemaInfo caches table and index metadata loaded from PostgreSQL catalogs.
type SchemaInfo struct {
	Tables        map[string]*TableInfo
	byUnqualified map[string]*TableInfo
}

const schemaColumnsQuery = `
SELECT
	n.nspname,
	c.relname,
	GREATEST(c.reltuples, 0)::bigint,
	a.attname,
	pg_catalog.format_type(a.atttypid, a.atttypmod),
	t.typname,
	a.attnotnull
FROM pg_catalog.pg_attribute a
JOIN pg_catalog.pg_class c ON c.oid = a.attrelid
JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
JOIN pg_catalog.pg_type t ON t.oid = a.atttypid
WHERE c.relkind IN ('r', 'p')
  AND n.nspname NOT IN ('pg_catalog', 'information_schema')
  AND n.nspname NOT LIKE 'pg_toast%'
  AND a.attnum > 0
  AND NOT a.attisdropped
ORDER BY n.nspname, c.relname, a.attnum`

const schemaIndexesQuery = `
SELECT
	n.nspname,
	tbl.relname,
	idx.relname,
	am.amname,
	i.indisunique,
	i.indisprimary,
	i.indpred IS NOT NULL,
	COALESCE(
		ARRAY(
			SELECT a.attname
			FROM unnest(i.indkey::int2[]) WITH ORDINALITY AS k(attnum, ord)
			JOIN pg_catalog.pg_attribute a
			  ON a.attrelid = i.indrelid AND a.attnum = k.attnum
			WHERE k.attnum > 0
			ORDER BY k.ord
		),
		ARRAY[]::text[]
	)
FROM pg_catalog.pg_index i
JOIN pg_catalog.pg_class tbl ON tbl.oid = i.indrelid
JOIN pg_catalog.pg_namespace n ON n.oid = tbl.relnamespace
JOIN pg_catalog.pg_class idx ON idx.oid = i.indexrelid
JOIN pg_catalog.pg_am am ON am.oid = idx.relam
WHERE tbl.relkind IN ('r', 'p')
  AND n.nspname NOT IN ('pg_catalog', 'information_schema')
  AND n.nspname NOT LIKE 'pg_toast%'
  AND i.indisvalid`

// loadSchemaInfo queries PostgreSQL system catalogs for user table columns and indexes.
func loadSchemaInfo(ctx context.Context, db *sql.DB) (*SchemaInfo, error) {
	info := &SchemaInfo{
		Tables:        make(map[string]*TableInfo),
		byUnqualified: make(map[string]*TableInfo),
	}

	if err := info.loadColumns(ctx, db); err != nil {
		return nil, err
	}
	if err := info.loadIndexes(ctx, db); err != nil {
		return nil, err
	}
	return info, nil
}

func (s *SchemaInfo) getOrCreateTable(schema, table string, estRows int64) *TableInfo {
	key := strings.ToLower(schema + "." + table)
	if tbl, ok := s.Tables[key]; ok {
		return tbl
	}
	tbl := &TableInfo{
		Schema:        schema,
		Name:          table,
		EstimatedRows: estRows,
		Columns:       make(map[string]ColumnInfo),
	}
	s.Tables[key] = tbl

	unq := strings.ToLower(table)
	if existing, exists := s.byUnqualified[unq]; !exists || (strings.EqualFold(schema, "public") && !strings.EqualFold(existing.Schema, "public")) {
		s.byUnqualified[unq] = tbl
	}
	return tbl
}

func (s *SchemaInfo) loadColumns(ctx context.Context, db *sql.DB) error {
	rows, err := db.QueryContext(ctx, schemaColumnsQuery)
	if err != nil {
		return err
	}
	defer rows.Close()

	for rows.Next() {
		var schema, table, colName, dataType, typeName string
		var estRows int64
		var notNull bool
		if err := rows.Scan(&schema, &table, &estRows, &colName, &dataType, &typeName, &notNull); err != nil {
			return err
		}
		tbl := s.getOrCreateTable(schema, table, estRows)
		lcCol := strings.ToLower(colName)
		tbl.Columns[lcCol] = ColumnInfo{
			Name:      colName,
			DataType:  dataType,
			TypeName:  typeName,
			IsNotNull: notNull,
		}
		tbl.ColumnOrder = append(tbl.ColumnOrder, lcCol)
	}
	return rows.Err()
}

func (s *SchemaInfo) loadIndexes(ctx context.Context, db *sql.DB) error {
	rows, err := db.QueryContext(ctx, schemaIndexesQuery)
	if err != nil {
		return err
	}
	defer rows.Close()

	for rows.Next() {
		var schema, table, idxName, am string
		var isUnique, isPrimary, isPartial bool
		var cols []string
		if err := rows.Scan(&schema, &table, &idxName, &am, &isUnique, &isPrimary, &isPartial, pq.Array(&cols)); err != nil {
			return err
		}
		key := strings.ToLower(schema + "." + table)
		tbl, ok := s.Tables[key]
		if !ok {
			continue
		}
		lcCols := make([]string, len(cols))
		for i, c := range cols {
			lcCols[i] = strings.ToLower(c)
		}
		tbl.Indexes = append(tbl.Indexes, IndexInfo{
			Name:         idxName,
			Columns:      lcCols,
			AccessMethod: strings.ToLower(am),
			IsUnique:     isUnique,
			IsPrimary:    isPrimary,
			IsPartial:    isPartial,
		})

		if !isPartial && len(lcCols) == 1 {
			if col, ok := tbl.Columns[lcCols[0]]; ok {
				if isPrimary {
					col.IsPrimaryKey = true
				}
				if isUnique {
					col.IsUnique = true
				}
				tbl.Columns[lcCols[0]] = col
			}
		} else if isPrimary {
			for _, c := range lcCols {
				if col, ok := tbl.Columns[c]; ok {
					col.IsPrimaryKey = true
					tbl.Columns[c] = col
				}
			}
		}
	}
	return rows.Err()
}

// ResolveTable looks up a table by qualified ("schema.table") or unqualified ("table") name.
func (s *SchemaInfo) ResolveTable(name string) (*TableInfo, bool) {
	if s == nil {
		return nil, false
	}
	clean := normalizeIdent(name)
	if strings.Contains(clean, ".") {
		tbl, ok := s.Tables[clean]
		return tbl, ok
	}
	tbl, ok := s.byUnqualified[clean]
	return tbl, ok
}

// HasLeadingIndex reports whether col is covered as a usable index key on t.
func (t *TableInfo) HasLeadingIndex(col string) bool {
	if t == nil {
		return false
	}
	target := normalizeIdent(col)
	for _, idx := range t.Indexes {
		if idx.IsPartial || len(idx.Columns) == 0 {
			continue
		}
		if idx.AccessMethod == "gin" || idx.AccessMethod == "gist" {
			if slices.Contains(idx.Columns, target) {
				return true
			}
			continue
		}
		if idx.Columns[0] == target {
			return true
		}
	}
	return false
}

// IsUniqueColumn reports whether col has a single-column unique or primary key index.
func (t *TableInfo) IsUniqueColumn(col string) bool {
	if t == nil {
		return false
	}
	c, ok := t.Columns[normalizeIdent(col)]
	return ok && (c.IsPrimaryKey || c.IsUnique)
}

func normalizeIdent(s string) string {
	s = strings.TrimSpace(s)
	s = strings.ReplaceAll(s, `"`, "")
	return strings.ToLower(s)
}
