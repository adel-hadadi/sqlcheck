package sqlcheck

import (
	"strings"
	"unicode"
)

type tokenKind int

const (
	tokWord tokenKind = iota
	tokQuotedIdent
	tokString
	tokParam
	tokNumber
	tokPunct
)

type sqlToken struct {
	kind  tokenKind
	raw   string
	upper string
}

type sqlClause int

const (
	clauseNone sqlClause = iota
	clauseSelect
	clauseFrom
	clauseWhere
	clauseJoinOn
	clauseGroupBy
	clauseHaving
	clauseOrderBy
	clauseSet
	clauseLimit
	clauseOther
)

// ColumnUsage records a column reference within a specific SQL clause.
type ColumnUsage struct {
	TableOrAlias string
	Column       string
	Clause       string // "WHERE", "JOIN", "ORDER BY"
	IsEquality   bool   // true when compared with '=' (used for unique-lookup detection)
}

// ParsedQuery holds structural metadata and anti-pattern findings for one SQL query.
type ParsedQuery struct {
	TopLevelKind         string
	TableRefs            []string
	Aliases              map[string]string // alias (lowercase) -> table name (lowercase)
	ColumnUsages         []ColumnUsage
	TopWhereEqCols       []ColumnUsage
	NonSargableCols      []ColumnUsage
	HasSelectStar        bool
	LeadingWildcardLikes []string
	HasTopLevelLimit     bool
	HasTopLevelAggregate bool
}

var sqlClauseKeywords = map[string]bool{
	"SELECT": true, "FROM": true, "WHERE": true, "JOIN": true,
	"INNER": true, "LEFT": true, "RIGHT": true, "FULL": true, "CROSS": true, "NATURAL": true,
	"ON": true, "USING": true, "GROUP": true, "HAVING": true, "ORDER": true,
	"LIMIT": true, "OFFSET": true, "FETCH": true, "FOR": true,
	"UNION": true, "INTERSECT": true, "EXCEPT": true,
	"SET": true, "VALUES": true, "RETURNING": true, "WINDOW": true,
	"INTO": true, "AS": true,
}

var sqlNonColumnKeywords = map[string]bool{
	"AND": true, "OR": true, "NOT": true, "IS": true, "NULL": true,
	"TRUE": true, "FALSE": true, "IN": true, "BETWEEN": true,
	"LIKE": true, "ILIKE": true, "SIMILAR": true, "TO": true, "ESCAPE": true,
	"ASC": true, "DESC": true, "NULLS": true, "FIRST": true, "LAST": true,
	"CASE": true, "WHEN": true, "THEN": true, "ELSE": true, "END": true,
	"EXISTS": true, "ANY": true, "ALL": true, "SOME": true, "CAST": true,
	"AS": true, "ON": true, "USING": true, "DEFAULT": true, "DISTINCT": true,
	"FROM": true, "CURRENT_TIMESTAMP": true, "CURRENT_DATE": true, "CURRENT_TIME": true,
	"LOCALTIME": true, "LOCALTIMESTAMP": true, "INTERVAL": true, "ONLY": true,
	"UNKNOWN": true, "OVERLAPS": true, "AT": true, "TIME": true, "ZONE": true,
}

var aggregateFunctions = map[string]bool{
	"COUNT": true, "SUM": true, "AVG": true, "MIN": true, "MAX": true,
	"ARRAY_AGG": true, "STRING_AGG": true, "JSON_AGG": true, "JSONB_AGG": true,
}

var fromArgFunctions = map[string]bool{
	"EXTRACT": true, "TRIM": true, "SUBSTRING": true, "OVERLAY": true, "POSITION": true,
}

// tokenizeSQL splits a PostgreSQL query into lexical tokens, stripping comments.
func tokenizeSQL(query string) []sqlToken {
	var tokens []sqlToken
	n := len(query)
	i := 0

	for i < n {
		ch := query[i]

		if unicode.IsSpace(rune(ch)) {
			i++
			continue
		}

		// Line comment: -- ...
		if ch == '-' && i+1 < n && query[i+1] == '-' {
			i += 2
			for i < n && query[i] != '\n' {
				i++
			}
			continue
		}

		// Nested block comment: /* ... */
		if ch == '/' && i+1 < n && query[i+1] == '*' {
			i += 2
			depth := 1
			for i < n && depth > 0 {
				if query[i] == '/' && i+1 < n && query[i+1] == '*' {
					depth++
					i += 2
					continue
				}
				if query[i] == '*' && i+1 < n && query[i+1] == '/' {
					depth--
					i += 2
					continue
				}
				i++
			}
			continue
		}

		// Dollar-quoted string: $$...$$ or $tag$...$tag$
		if ch == '$' {
			if tag, endIdx, ok := matchDollarTag(query, i); ok {
				closeIdx := strings.Index(query[endIdx:], tag)
				if closeIdx >= 0 {
					content := query[endIdx : endIdx+closeIdx]
					tokens = append(tokens, sqlToken{kind: tokString, raw: content})
					i = endIdx + closeIdx + len(tag)
					continue
				}
			}
		}

		// Parameter placeholder: $1, $2, ...
		if ch == '$' && i+1 < n && query[i+1] >= '0' && query[i+1] <= '9' {
			j := i + 1
			for j < n && query[j] >= '0' && query[j] <= '9' {
				j++
			}
			raw := query[i:j]
			tokens = append(tokens, sqlToken{kind: tokParam, raw: raw, upper: raw})
			i = j
			continue
		}

		// E'...' or '...' string literal
		if (ch == 'E' || ch == 'e') && i+1 < n && query[i+1] == '\'' {
			str, next := readSingleQuoted(query, i+1, true)
			tokens = append(tokens, sqlToken{kind: tokString, raw: str})
			i = next
			continue
		}
		if ch == '\'' {
			str, next := readSingleQuoted(query, i, false)
			tokens = append(tokens, sqlToken{kind: tokString, raw: str})
			i = next
			continue
		}

		// Double-quoted identifier: "col"
		if ch == '"' {
			ident, next := readDoubleQuoted(query, i)
			tokens = append(tokens, sqlToken{kind: tokQuotedIdent, raw: ident, upper: strings.ToUpper(ident)})
			i = next
			continue
		}

		// Numbers
		if ch >= '0' && ch <= '9' {
			j := i + 1
			for j < n && ((query[j] >= '0' && query[j] <= '9') || query[j] == '.') {
				j++
			}
			raw := query[i:j]
			tokens = append(tokens, sqlToken{kind: tokNumber, raw: raw, upper: raw})
			i = j
			continue
		}

		// Unquoted words / identifiers
		if isIdentStart(ch) {
			j := i + 1
			for j < n && isIdentPart(query[j]) {
				j++
			}
			raw := query[i:j]
			tokens = append(tokens, sqlToken{kind: tokWord, raw: raw, upper: strings.ToUpper(raw)})
			i = j
			continue
		}

		// Multi-char operators
		if i+1 < n {
			two := query[i : i+2]
			if two == "::" || two == "<=" || two == ">=" || two == "<>" || two == "!=" || two == "||" {
				tokens = append(tokens, sqlToken{kind: tokPunct, raw: two, upper: two})
				i += 2
				continue
			}
		}

		raw := query[i : i+1]
		tokens = append(tokens, sqlToken{kind: tokPunct, raw: raw, upper: raw})
		i++
	}

	return tokens
}

func matchDollarTag(s string, start int) (tag string, endIdx int, ok bool) {
	if start+1 >= len(s) {
		return "", 0, false
	}
	if s[start+1] == '$' {
		return "$$", start + 2, true
	}
	if !isIdentStart(s[start+1]) {
		return "", 0, false
	}
	j := start + 2
	for j < len(s) && isIdentPart(s[j]) {
		j++
	}
	if j < len(s) && s[j] == '$' {
		return s[start : j+1], j + 1, true
	}
	return "", 0, false
}

func readSingleQuoted(s string, start int, escapeBackslash bool) (string, int) {
	var b strings.Builder
	i := start + 1
	for i < len(s) {
		if escapeBackslash && s[i] == '\\' && i+1 < len(s) {
			b.WriteByte(s[i+1])
			i += 2
			continue
		}
		if s[i] == '\'' {
			if i+1 < len(s) && s[i+1] == '\'' {
				b.WriteByte('\'')
				i += 2
				continue
			}
			return b.String(), i + 1
		}
		b.WriteByte(s[i])
		i++
	}
	return b.String(), i
}

func readDoubleQuoted(s string, start int) (string, int) {
	var b strings.Builder
	i := start + 1
	for i < len(s) {
		if s[i] == '"' {
			if i+1 < len(s) && s[i+1] == '"' {
				b.WriteByte('"')
				i += 2
				continue
			}
			return b.String(), i + 1
		}
		b.WriteByte(s[i])
		i++
	}
	return b.String(), i
}

func isIdentStart(ch byte) bool {
	return (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || ch == '_'
}

func isIdentPart(ch byte) bool {
	return isIdentStart(ch) || (ch >= '0' && ch <= '9') || ch == '$'
}

type parenFrame struct {
	clause       sqlClause
	funcName     string
	isExistsBody bool
	isTypeCast   bool
}

// parseSQLQuery extracts tables, aliases, column usages, and anti-patterns from query.
func parseSQLQuery(query string) ParsedQuery {
	tokens := tokenizeSQL(query)
	pq := ParsedQuery{
		Aliases: make(map[string]string),
	}
	if len(tokens) == 0 {
		return pq
	}

	cteNames, mainIdx := extractCTENames(tokens)
	if mainIdx < len(tokens) && tokens[mainIdx].kind == tokWord {
		pq.TopLevelKind = tokens[mainIdx].upper
	}

	var stack []parenFrame
	clause := clauseNone

	for i := 0; i < len(tokens); i++ {
		tok := tokens[i]

		// Handle parentheses stack for subqueries vs function calls.
		if tok.raw == "(" {
			fnName := ""
			isExists := false
			isCast := false
			if i > 0 && tokens[i-1].kind == tokWord {
				prevUp := tokens[i-1].upper
				if prevUp == "EXISTS" {
					isExists = true
				} else if !sqlClauseKeywords[prevUp] && !sqlNonColumnKeywords[prevUp] {
					fnName = prevUp
					isCast = prevUp == "CAST"
				}
			}
			stack = append(stack, parenFrame{
				clause:       clause,
				funcName:     fnName,
				isExistsBody: isExists,
				isTypeCast:   isCast,
			})
			if i+1 < len(tokens) && tokens[i+1].kind == tokWord && tokens[i+1].upper == "WITH" {
				clause = clauseNone
			}
			continue
		}
		if tok.raw == ")" {
			if len(stack) > 0 {
				top := stack[len(stack)-1]
				stack = stack[:len(stack)-1]
				clause = top.clause
			}
			continue
		}

		// Transition top-level / subquery clauses on unquoted keywords.
		if tok.kind == tokWord {
			switch tok.upper {
			case "SELECT":
				clause = clauseSelect
				continue
			case "FROM":
				if isFromClauseKeyword(tokens, i, stack) {
					clause = clauseFrom
					i = consumeTableList(tokens, i+1, cteNames, &pq)
					continue
				}
			case "JOIN":
				clause = clauseFrom
				i = consumeSingleTable(tokens, i+1, cteNames, &pq)
				continue
			case "ON":
				if clause == clauseFrom {
					clause = clauseJoinOn
					continue
				}
			case "USING":
				if clause == clauseFrom {
					clause = clauseJoinOn
					continue
				}
			case "WHERE":
				clause = clauseWhere
				continue
			case "GROUP":
				if i+1 < len(tokens) && tokens[i+1].upper == "BY" {
					clause = clauseGroupBy
					i++
					continue
				}
			case "HAVING":
				clause = clauseHaving
				continue
			case "ORDER":
				if i+1 < len(tokens) && tokens[i+1].upper == "BY" {
					clause = clauseOrderBy
					i++
					continue
				}
			case "LIMIT", "FETCH":
				if len(stack) == 0 {
					pq.HasTopLevelLimit = true
				}
				clause = clauseLimit
				continue
			case "SET":
				clause = clauseSet
				continue
			case "UPDATE":
				clause = clauseOther
				i = consumeSingleTable(tokens, i+1, cteNames, &pq)
				continue
			case "INTO":
				if i > 0 && tokens[i-1].upper == "INSERT" {
					clause = clauseOther
					i = consumeSingleTable(tokens, i+1, cteNames, &pq)
					continue
				}
			case "RETURNING", "VALUES", "UNION", "INTERSECT", "EXCEPT", "FOR":
				clause = clauseOther
				continue
			}
		}

		// Inspect SELECT projections: SELECT * and aggregate calls.
		if clause == clauseSelect {
			if tok.raw == "*" && !isCountStar(tokens, i) && !inExistsSubquery(stack) {
				pq.HasSelectStar = true
			}
			if len(stack) == 0 && tok.kind == tokWord && aggregateFunctions[tok.upper] &&
				i+1 < len(tokens) && tokens[i+1].raw == "(" {
				pq.HasTopLevelAggregate = true
			}
			continue
		}

		// Inspect WHERE, JOIN ON, and ORDER BY clauses.
		if clause == clauseWhere || clause == clauseJoinOn || clause == clauseOrderBy {
			// Leading-wildcard LIKE / ILIKE check
			if (clause == clauseWhere || clause == clauseJoinOn) &&
				tok.kind == tokWord && (tok.upper == "LIKE" || tok.upper == "ILIKE") {
				if i+1 < len(tokens) && tokens[i+1].kind == tokString {
					pat := tokens[i+1].raw
					if strings.HasPrefix(pat, "%") || strings.HasPrefix(pat, "_") {
						pq.LeadingWildcardLikes = append(pq.LeadingWildcardLikes, pat)
					}
				}
				continue
			}

			// Try parsing column reference: col, alias.col, or schema.table.col
			usage, consumed, matched := tryParseColumnRef(tokens, i, clauseName(clause))
			if matched {
				nextIdx := i + consumed
				// Mark equality comparison (`col = ...` or `... = col`)
				if isEqualityNeighbor(tokens, i, nextIdx) {
					usage.IsEquality = true
				}
				pq.ColumnUsages = append(pq.ColumnUsages, usage)

				if len(stack) == 0 && clause == clauseWhere && usage.IsEquality {
					pq.TopWhereEqCols = append(pq.TopWhereEqCols, usage)
				}

				if clause == clauseWhere && isNonSargableUsage(tokens, nextIdx, stack) {
					pq.NonSargableCols = append(pq.NonSargableCols, usage)
				}
			}
			if consumed > 1 {
				i += consumed - 1
			}
		}
	}

	return pq
}

func extractCTENames(tokens []sqlToken) (map[string]bool, int) {
	cteNames := make(map[string]bool)
	if len(tokens) == 0 || tokens[0].kind != tokWord || tokens[0].upper != "WITH" {
		return cteNames, 0
	}
	i := 1
	if i < len(tokens) && tokens[i].kind == tokWord && tokens[i].upper == "RECURSIVE" {
		i++
	}
	for i < len(tokens) {
		if tokens[i].kind != tokWord && tokens[i].kind != tokQuotedIdent {
			break
		}
		cteNames[strings.ToLower(tokens[i].raw)] = true
		i++
		// Optional column list: cte(a, b)
		if i < len(tokens) && tokens[i].raw == "(" {
			i = skipBalancedParens(tokens, i)
		}
		if i < len(tokens) && tokens[i].kind == tokWord && tokens[i].upper == "AS" {
			i++
		}
		// Optional MATERIALIZED / NOT MATERIALIZED
		if i < len(tokens) && tokens[i].kind == tokWord && tokens[i].upper == "NOT" {
			i++
		}
		if i < len(tokens) && tokens[i].kind == tokWord && tokens[i].upper == "MATERIALIZED" {
			i++
		}
		if i < len(tokens) && tokens[i].raw == "(" {
			i = skipBalancedParens(tokens, i)
		}
		if i < len(tokens) && tokens[i].raw == "," {
			i++
			continue
		}
		break
	}
	return cteNames, i
}

func skipBalancedParens(tokens []sqlToken, start int) int {
	if start >= len(tokens) || tokens[start].raw != "(" {
		return start
	}
	depth := 0
	for i := start; i < len(tokens); i++ {
		if tokens[i].raw == "(" {
			depth++
		} else if tokens[i].raw == ")" {
			depth--
			if depth == 0 {
				return i + 1
			}
		}
	}
	return len(tokens)
}

func isFromClauseKeyword(tokens []sqlToken, idx int, stack []parenFrame) bool {
	if idx > 0 && tokens[idx-1].kind == tokWord && tokens[idx-1].upper == "DISTINCT" {
		return false
	}
	if len(stack) > 0 && fromArgFunctions[stack[len(stack)-1].funcName] {
		return false
	}
	return true
}

func consumeTableList(tokens []sqlToken, start int, cteNames map[string]bool, pq *ParsedQuery) int {
	i := start
	for i < len(tokens) {
		next := consumeSingleTable(tokens, i, cteNames, pq)
		if next+1 < len(tokens) && tokens[next+1].raw == "," {
			i = next + 2
			continue
		}
		return next
	}
	return start - 1
}

func consumeSingleTable(tokens []sqlToken, start int, cteNames map[string]bool, pq *ParsedQuery) int {
	if start >= len(tokens) {
		return start - 1
	}
	// Skip ONLY keyword in FROM ONLY table
	i := start
	if tokens[i].kind == tokWord && tokens[i].upper == "ONLY" {
		i++
	}
	if i >= len(tokens) {
		return i - 1
	}
	// Subquery or table function: FROM (...) alias
	if tokens[i].raw == "(" {
		return i - 1
	}
	if tokens[i].kind != tokWord && tokens[i].kind != tokQuotedIdent {
		return i - 1
	}

	tableName := strings.ToLower(tokens[i].raw)
	i++
	// Qualified table: schema.table
	if i+1 < len(tokens) && tokens[i].raw == "." && (tokens[i+1].kind == tokWord || tokens[i+1].kind == tokQuotedIdent) {
		tableName = tableName + "." + strings.ToLower(tokens[i+1].raw)
		i += 2
	}
	// Table-valued function call: unnest(...)
	if i < len(tokens) && tokens[i].raw == "(" {
		return i - 1
	}

	shortName := tableName
	if dot := strings.LastIndex(tableName, "."); dot >= 0 {
		shortName = tableName[dot+1:]
	}
	isCTE := cteNames[shortName] && !strings.Contains(tableName, ".")
	if !isCTE {
		addUniqueString(&pq.TableRefs, tableName)
	}

	// Optional alias: AS alias or bare alias
	if i < len(tokens) && tokens[i].kind == tokWord && tokens[i].upper == "AS" {
		if i+1 < len(tokens) && (tokens[i+1].kind == tokWord || tokens[i+1].kind == tokQuotedIdent) {
			alias := strings.ToLower(tokens[i+1].raw)
			if !isCTE {
				pq.Aliases[alias] = tableName
			}
			i += 2
		}
	} else if i < len(tokens) && isBareAlias(tokens[i]) {
		alias := strings.ToLower(tokens[i].raw)
		if !isCTE {
			pq.Aliases[alias] = tableName
		}
		i++
	}

	return i - 1
}

func isBareAlias(tok sqlToken) bool {
	if tok.kind == tokQuotedIdent {
		return true
	}
	if tok.kind != tokWord {
		return false
	}
	return !sqlClauseKeywords[tok.upper] && !sqlNonColumnKeywords[tok.upper]
}

func addUniqueString(dst *[]string, val string) {
	for _, existing := range *dst {
		if existing == val {
			return
		}
	}
	*dst = append(*dst, val)
}

func isCountStar(tokens []sqlToken, starIdx int) bool {
	return starIdx >= 2 &&
		tokens[starIdx-1].raw == "(" &&
		tokens[starIdx-2].kind == tokWord &&
		tokens[starIdx-2].upper == "COUNT"
}

func inExistsSubquery(stack []parenFrame) bool {
	for i := len(stack) - 1; i >= 0; i-- {
		if stack[i].isExistsBody {
			return true
		}
	}
	return false
}

func clauseName(c sqlClause) string {
	switch c {
	case clauseWhere:
		return "WHERE"
	case clauseJoinOn:
		return "JOIN"
	case clauseOrderBy:
		return "ORDER BY"
	default:
		return ""
	}
}

func tryParseColumnRef(tokens []sqlToken, idx int, clause string) (usage ColumnUsage, consumed int, ok bool) {
	tok := tokens[idx]
	if tok.kind != tokWord && tok.kind != tokQuotedIdent {
		return ColumnUsage{}, 0, false
	}
	if tok.kind == tokWord && sqlNonColumnKeywords[tok.upper] {
		return ColumnUsage{}, 0, false
	}

	// 3-part qualified column: schema.table.column
	if idx+4 < len(tokens) && tokens[idx+1].raw == "." && tokens[idx+3].raw == "." &&
		(tokens[idx+2].kind == tokWord || tokens[idx+2].kind == tokQuotedIdent) &&
		(tokens[idx+4].kind == tokWord || tokens[idx+4].kind == tokQuotedIdent) {
		if idx+5 < len(tokens) && tokens[idx+5].raw == "(" {
			return ColumnUsage{}, 5, false
		}
		return ColumnUsage{
			TableOrAlias: strings.ToLower(tok.raw + "." + tokens[idx+2].raw),
			Column:       strings.ToLower(tokens[idx+4].raw),
			Clause:       clause,
		}, 5, true
	}

	// Qualified column: alias.column (or table.column)
	if idx+2 < len(tokens) && tokens[idx+1].raw == "." &&
		(tokens[idx+2].kind == tokWord || tokens[idx+2].kind == tokQuotedIdent) {
		if idx+3 < len(tokens) && tokens[idx+3].raw == "(" {
			return ColumnUsage{}, 3, false // schema.func(...)
		}
		return ColumnUsage{
			TableOrAlias: strings.ToLower(tok.raw),
			Column:       strings.ToLower(tokens[idx+2].raw),
			Clause:       clause,
		}, 3, true
	}

	// Function call: func(...)
	if idx+1 < len(tokens) && tokens[idx+1].raw == "(" {
		return ColumnUsage{}, 1, false
	}

	// Skip type names right after "::" or "AS" inside CAST(... AS type)
	if idx > 0 && (tokens[idx-1].raw == "::" || (tokens[idx-1].kind == tokWord && tokens[idx-1].upper == "AS")) {
		return ColumnUsage{}, 1, false
	}

	// Skip unit keywords in EXTRACT(YEAR FROM col)
	if idx+1 < len(tokens) && tokens[idx+1].kind == tokWord && tokens[idx+1].upper == "FROM" {
		return ColumnUsage{}, 1, false
	}

	return ColumnUsage{
		Column: strings.ToLower(tok.raw),
		Clause: clause,
	}, 1, true
}

func isEqualityNeighbor(tokens []sqlToken, startIdx, endIdx int) bool {
	if endIdx < len(tokens) && tokens[endIdx].raw == "=" {
		return true
	}
	if startIdx > 0 && tokens[startIdx-1].raw == "=" {
		return true
	}
	return false
}

func isNonSargableUsage(tokens []sqlToken, nextIdx int, stack []parenFrame) bool {
	// Case 1: Explicit PostgreSQL type cast on column (`col::text`) followed by comparison
	if nextIdx < len(tokens) && tokens[nextIdx].raw == "::" {
		return true
	}
	// Case 2: Wrapped inside a function call or CAST(...)
	for i := len(stack) - 1; i >= 0; i-- {
		if stack[i].funcName != "" || stack[i].isTypeCast {
			return true
		}
	}
	return false
}
