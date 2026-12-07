// Package sqlcheck provides a static analysis tool that validates
// compile-time constant SQL queries against a PostgreSQL database.
package sqlcheck

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"go/ast"
	"go/constant"
	"go/types"
	"net/url"
	"os"
	"path/filepath"
	"time"

	"github.com/joho/godotenv"
	_ "github.com/lib/pq"
	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/passes/inspect"
	"golang.org/x/tools/go/ast/inspector"
)

var Analyzer = &analysis.Analyzer{
	Name:     "sqlcheck",
	Doc:      "validates constant SQL strings passed to database/sql calls",
	Requires: []*analysis.Analyzer{inspect.Analyzer},
	Run:      run,
}

// Analyser is an alias for Analyzer for backwards compatibility.
var Analyser = Analyzer

var (
	flagPerformance        bool
	flagPerformanceMinUses int
)

func init() {
	Analyzer.Flags.BoolVar(&flagPerformance, "performance", false, "analyze queries and schema for performance optimizations")
	Analyzer.Flags.IntVar(&flagPerformanceMinUses, "performance-min-uses", 1, "minimum WHERE/JOIN/ORDER BY uses before suggesting a missing index")
}

// method name -> index of the query argument
var queryMethods = map[string]int{
	"Query":           0,
	"QueryRow":        0,
	"Exec":            0,
	"Prepare":         0,
	"QueryContext":    1,
	"QueryRowContext": 1,
	"ExecContext":     1,
	"PrepareContext":  1,
}

func run(pass *analysis.Pass) (any, error) {
	if len(pass.Files) == 0 {
		return nil, nil
	}
	dir := filepath.Dir(pass.Fset.File(pass.Files[0].Pos()).Name())

	// Connect lazily: packages without SQL calls never need a database.
	var db *sql.DB
	var dbErr error
	getDB := func() (*sql.DB, error) {
		if db != nil || dbErr != nil {
			return db, dbErr
		}
		db, dbErr = connect(dir)
		return db, dbErr
	}
	defer func() {
		if db != nil {
			db.Close()
		}
	}()

	var perf *perfAnalyzer
	if flagPerformance {
		perf = newPerfAnalyzer(flagPerformanceMinUses)
	}

	insp := pass.ResultOf[inspect.Analyzer].(*inspector.Inspector)
	insp.Preorder([]ast.Node{(*ast.CallExpr)(nil)}, func(n ast.Node) {
		call := n.(*ast.CallExpr)
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			return
		}
		qIdx, ok := queryMethods[sel.Sel.Name]
		if !ok || len(call.Args) <= qIdx || !isSQLReceiver(pass, sel.X) {
			return
		}

		tv := pass.TypesInfo.Types[call.Args[qIdx]]
		if tv.Value == nil || tv.Value.Kind() != constant.String {
			return // not a compile-time constant
		}
		query := constant.StringVal(tv.Value)

		conn, err := getDB()
		if err != nil {
			pass.Reportf(call.Pos(), "sqlcheck: cannot connect to database: %v", err)
			return
		}

		nParams, err := validate(conn, query)
		if err != nil {
			pass.Reportf(call.Args[qIdx].Pos(), "invalid SQL: %v", err)
			return
		}

		// Prepare/PrepareContext take no arguments, and db.Query(q, args...) is unknowable.
		if !call.Ellipsis.IsValid() && sel.Sel.Name != "Prepare" && sel.Sel.Name != "PrepareContext" {
			if got := len(call.Args) - qIdx - 1; got != nParams {
				pass.Reportf(call.Pos(), "query expects %d arguments, got %d", nParams, got)
			}
		}

		if perf != nil {
			perf.analyzeQuery(pass, conn, call.Args[qIdx].Pos(), sel.Sel.Name, query, nParams)
		}
	})

	if perf != nil {
		perf.reportSummary(pass)
	}

	return nil, nil
}

// isSQLReceiver reports whether x is a *sql.DB, *sql.Tx, *sql.Conn, *sql.Stmt, etc.
func isSQLReceiver(pass *analysis.Pass, x ast.Expr) bool {
	t := pass.TypesInfo.TypeOf(x)
	if t == nil {
		return false
	}
	if p, ok := t.(*types.Pointer); ok {
		t = p.Elem()
	}
	named, ok := t.(*types.Named)
	if !ok {
		return false
	}
	pkg := named.Obj().Pkg()
	return pkg != nil && pkg.Path() == "database/sql"
}

func connect(dir string) (*sql.DB, error) {
	dsn, err := databaseDSN(dir, "DATABASE_URL")
	if err != nil {
		return nil, err
	}
	u, err := url.Parse(dsn)
	if err != nil {
		return nil, errors.New("DATABASE_URL is not a valid URL") // don't leak the DSN
	}
	if u.Scheme != "postgres" && u.Scheme != "postgresql" {
		return nil, fmt.Errorf("database scheme %q not supported (only postgres)", u.Scheme)
	}
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		return nil, err
	}
	if err := db.Ping(); err != nil {
		db.Close()
		return nil, fmt.Errorf("failed to ping %s/%s: %w", u.Host, u.Path, err)
	}
	return db, nil
}

// validate asks Postgres to parse and plan the query (without running it)
// and returns the number of parameters it expects.
func validate(db *sql.DB, query string) (int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	conn, err := db.Conn(ctx)
	if err != nil {
		return 0, err
	}
	defer conn.Close()

	n := 0
	err = conn.Raw(func(dc any) error {
		c, ok := dc.(driver.Conn)
		if !ok {
			return errors.New("unexpected driver connection type")
		}
		st, err := c.Prepare(query)
		if err != nil {
			return err
		}
		defer st.Close()
		n = st.NumInput()
		return nil
	})
	return n, err
}

func databaseDSN(dir, key string) (string, error) {
	if v := os.Getenv(key); v != "" {
		return v, nil
	}
	path, ok := findEnvFile(dir)
	if !ok {
		return "", errors.New(key + " not set and no .env file found")
	}
	vars, err := godotenv.Read(path)
	if err != nil {
		return "", err
	}
	if v := vars[key]; v != "" {
		return v, nil
	}
	return "", errors.New(key + " not found in " + path)
}

func findEnvFile(dir string) (string, bool) {
	for {
		candidate := filepath.Join(dir, ".env")
		if _, err := os.Stat(candidate); err == nil {
			return candidate, true
		}
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return "", false
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", false
		}
		dir = parent
	}
}
