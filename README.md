# sqlcheck

`sqlcheck` is a static analysis tool (linter) for Go that validates SQL queries in your code at compile time by preparing them against a real PostgreSQL database.

It catches syntax errors, non-existent tables or columns, type mismatches, and incorrect parameter counts before your code ever hits production.

---

## Features

- **Schema & Syntax Validation**: Validates compile-time constant queries directly against your PostgreSQL schema using PostgreSQL's query preparation engine (`PREPARE`).
- **Parameter Count Verification**: Ensures the number of arguments passed in Go matches the number of parameters (`$1`, `$2`, ...) expected by the query.
- **Lazy Database Connection**: Only connects to the database if the package being analyzed actually contains SQL queries.
- **Seamless `database/sql` Support**: Recognizes calls on `*sql.DB`, `*sql.Tx`, `*sql.Conn`, and `*sql.Stmt`.
- **Standard Go Analysis Framework**: Built on `golang.org/x/tools/go/analysis`, compatible with `go vet`, standalone runners, and custom multicheckers.
- **Flexible Environment Configuration**: Automatically discovers `DATABASE_URL` from environment variables or walks up parent directories looking for a `.env` file.
- **Performance Optimization (`--performance`)**: Opt-in mode that inspects queries, execution plans (`EXPLAIN`), indexes, and column types to suggest actionable optimizations.

---

## Supported Methods

`sqlcheck` inspects constant query strings passed to:

| Method | Context Variant | Query Parameter Position |
| :--- | :--- | :--- |
| `db.Query(query, ...)` | `db.QueryContext(ctx, query, ...)` | Argument 0 / 1 |
| `db.QueryRow(query, ...)` | `db.QueryRowContext(ctx, query, ...)` | Argument 0 / 1 |
| `db.Exec(query, ...)` | `db.ExecContext(ctx, query, ...)` | Argument 0 / 1 |
| `db.Prepare(query)` | `db.PrepareContext(ctx, query)` | Argument 0 / 1 |

*Note: Dynamically concatenated or non-constant query strings are ignored, as are calls using slice unpacking (e.g., `db.Query(q, args...)`).*

---

## Installation

Install the CLI binary:

```bash
go install github.com/adel-hadadi/sqlcheck/cmd/sqlcheck@latest
```

Or build directly from source:

```bash
git clone https://github.com/adel-hadadi/sqlcheck.git
cd sqlcheck
go build -o sqlcheck ./cmd/sqlcheck
```

---

## Configuration

`sqlcheck` requires access to a PostgreSQL instance (such as a local database, Docker container, or CI test database) with your schema applied.

Provide the connection string via the `DATABASE_URL` environment variable or in a `.env` file located in your project root:

```env
DATABASE_URL="postgres://postgres:postgres@localhost:5432/mydb?sslmode=disable"
```

If `DATABASE_URL` is not set in the environment, `sqlcheck` searches up parent directories for a `.env` file until it reaches your `go.mod` or the filesystem root.

---

## Usage

### 1. Standalone CLI

Run `sqlcheck` against your Go packages:

```bash
DATABASE_URL="postgres://user:password@localhost:5432/mydb?sslmode=disable" sqlcheck ./...
```

### 2. With `go vet`

You can run `sqlcheck` as an external vet tool:

```bash
go vet -vettool=$(which sqlcheck) ./...
```

### 3. Performance Optimization Mode (`--performance`)

Pass `--performance` (or `-performance`) to enable query and schema optimization checks alongside normal validation:

```bash
DATABASE_URL="postgres://user:password@localhost:5432/mydb?sslmode=disable" sqlcheck --performance ./...
```

You can also set `-performance-min-uses` (default `1`) to require a minimum number of `WHERE`/`JOIN`/`ORDER BY` occurrences in a package before suggesting a `CREATE INDEX`:

```bash
sqlcheck --performance --performance-min-uses=2 ./...
```

With `go vet`:

```bash
go vet -vettool=$(which sqlcheck) -sqlcheck.performance ./...
```

Performance checks include:
- **Missing Index Suggestions**: Tracks columns used in `WHERE`, `JOIN ... ON`, and `ORDER BY`, checks `pg_index` (respecting composite B-tree leftmost-prefix and partial-index rules), and suggests `CREATE INDEX` statements ranked by usage frequency.
- **Column Type Recommendations**: Flags suboptimal PostgreSQL types on referenced tables (e.g., `char(n)`/`varchar(n)` -> `TEXT`, `timestamp` -> `TIMESTAMPTZ`, `json` -> `JSONB`, `money`/monetary `float` -> `NUMERIC`, `int4` primary key `id` -> `BIGINT`).
- **Query Anti-Patterns**: Flags `SELECT *`, leading-wildcard `LIKE '%...'`/`ILIKE '%...'`, non-sargable functions/casts on columns in `WHERE` (e.g., `LOWER(email)`), and unbounded `SELECT` queries missing `LIMIT`.
- **`EXPLAIN (FORMAT JSON)` Plan Analysis**: Inspects PostgreSQL's query plan (without executing the query) to catch `Seq Scan` filters on unindexed columns and costly `Sort` operations.

### 4. As a Go Analysis Library

You can integrate `sqlcheck` into your own custom analyzer or multichecker:

```go
package main

import (
	"github.com/adel-hadadi/sqlcheck"
	"golang.org/x/tools/go/analysis/singlechecker"
)

func main() {
	singlechecker.Main(sqlcheck.Analyzer)
}
```

---

## Examples

Given the following table in PostgreSQL:

```sql
CREATE TABLE users (
    id SERIAL PRIMARY KEY,
    name TEXT NOT NULL,
    email TEXT UNIQUE NOT NULL,
    age INT
);
```

### Example 1: Syntax / Schema Errors

```go
// Typo in table name 'usrs'
rows, err := db.Query("SELECT * FROM usrs")
```

**Output:**
```
main.go:24:23: invalid SQL: pq: relation "usrs" does not exist
```

### Example 2: Parameter Count Mismatch

```go
// 3 placeholders expected ($1, $2, $3), but only 2 arguments provided
_, err := db.Exec("INSERT INTO users (name, email, age) VALUES ($1, $2, $3)", "Alice", "alice@example.com")
```

**Output:**
```
main.go:31:12: query expects 3 arguments, got 2
```

### Example 3: Performance & Schema Analysis (`--performance`)

```go
rows, err := db.QueryContext(ctx,
	"SELECT * FROM products WHERE LOWER(sku) = LOWER($1)", sku)
```

**Output:**
```
catalog.go:99:35: perf: avoid SELECT * — specify required columns explicitly to reduce I/O and enable index-only scans
catalog.go:99:35: perf: function or cast on column products.sku in WHERE prevents standard index usage; consider an expression index or rewriting the predicate
catalog.go:99:35: perf: column products.sku is used 1 time(s) without an index (WHERE: 1, JOIN: 0, ORDER BY: 0); consider: CREATE INDEX idx_products_sku ON products (sku)
catalog.go:24:38: perf: column products.price uses type double precision; consider NUMERIC instead of double precision for monetary values to avoid floating-point rounding errors
```

---

## Performance Benchmark (E-Commerce Catalog Case Study)

To measure the real-world impact of fixing issues flagged by `sqlcheck --performance`, we built a standalone PostgreSQL e-commerce catalog benchmark (`100,000` products, `200,000` reviews, `200,000` order items, `40` categories, `100` brands) comparing a naive baseline implementation against an implementation with every `sqlcheck --performance` finding resolved.

![sqlcheck --performance PostgreSQL Time-Series Impact](docs/performance-impact.png)

### Live Prometheus & Grafana Time-Series Benchmark

The standalone benchmark repository ([`sqlcheck_example`](https://github.com/adel-hadadi/sqlcheck_example)) includes a concurrent side-by-side (`Before` vs. `After`) Prometheus exporter (`cmd/livebench`) and a pre-provisioned Prometheus + Grafana Compose stack (`docker compose up -d prometheus grafana` + `make live-bench`, open `http://localhost:3000`).

![Live Grafana Dashboard — Before vs. After](docs/Screenshot%20From%202026-12-07%2015-58-47.png)

### Overall Impact

| Metric | Baseline (Before) | Optimized (After) | Improvement |
| :--- | ---: | ---: | :--- |
| **`sqlcheck --performance` Diagnostics** | 47 | 0 | **100% resolved** |
| **Median Query Speedup (P95)** | — | — | **42.8x faster** |
| **PostgreSQL 8KB Buffers Touched (Total)** | 68,854 pages | 2,988 pages | **-95.7% I/O** |
| **Concurrent Mixed Storefront (8 workers)** | 66.3 QPS | 5,232.9 QPS | **78.9x throughput** |

### Query-by-Query Breakdown

| Query | Before P95 | After P95 | Speedup | Buffers (B &rarr; A) | Key Optimization Applied |
| :--- | ---: | ---: | ---: | ---: | :--- |
| **Category Catalog Grid (Page 26)** | 35.52 ms | 1.98 ms | **17.9x** | 7,693 &rarr; 5 (-99.9%) | Explicit columns, keyset pagination, covering index (`Index Only Scan`) |
| **Storefront Keyword Search** | 393.02 ms | 1.84 ms | **213.8x** | 7,693 &rarr; 406 (-94.7%) | Stored `tsvector` + GIN index instead of leading-wildcard `ILIKE '%...%'` |
| **Product Detail Lookup by SKU** | 40.92 ms | 0.45 ms | **90.9x** | 7,693 &rarr; 4 (-99.9%) | Remove non-sargable `LOWER(sku)` + `UNIQUE` B-tree index |
| **Monthly New Arrivals** | 46.99 ms | 1.10 ms | **42.8x** | 7,693 &rarr; 26 (-99.7%) | Sargable `TIMESTAMPTZ` range instead of `EXTRACT(...)` + index |
| **Product Page Reviews (`JOIN`)** | 46.91 ms | 0.42 ms | **111.1x** | 13,247 &rarr; 8 (-99.9%) | Composite FK index `reviews(product_id, rating, created_at DESC)` |
| **Faceted Spec Filter (`JSON` &rarr; `JSONB`)** | 39.35 ms | 8.82 ms | **4.5x** | 7,767 &rarr; 485 (-93.8%) | `JSONB` + `GIN (jsonb_path_ops)` containment `@>` |
| **Brand Low-Stock Alert** | 31.45 ms | 1.46 ms | **21.6x** | 7,694 &rarr; 79 (-99.0%) | Bounded `LIMIT 100` + `brands(slug)` & `products(brand_id, stock_qty)` |
| **Category Best-Sellers (Aggregate)** | 42.51 ms | 10.12 ms | **4.2x** | 9,374 &rarr; 1,975 (-78.9%) | Indexes on `order_items(created_at)` & `products(category_id)` |

> **Storage trade-off:** Adding the recommended B-tree, covering, and GIN indexes increased total database size from `127.5 MB` (`116.5 MB` heap + `10.8 MB` indexes) to `302.9 MB` (`190.1 MB` heap + `112.6 MB` indexes) in exchange for up to **213x** faster reads and **95.7%** fewer buffer reads.

---

## Continuous Integration (CI)

In GitHub Actions or GitLab CI, spin up a PostgreSQL service container, run your migrations, and run `sqlcheck`:

```yaml
name: Lint SQL

on: [push, pull_request]

jobs:
  sqlcheck:
    runs-on: ubuntu-latest
    services:
      postgres:
        image: postgres:16
        env:
          POSTGRES_USER: postgres
          POSTGRES_PASSWORD: password
          POSTGRES_DB: testdb
        ports:
          - 5432:5432
        options: >-
          --health-cmd pg_isready
          --health-interval 10s
          --health-timeout 5s
          --health-retries 5

    steps:
      - uses: actions/checkout@v4
      - uses: actions/setup-go@v5
        with:
          go-version: '1.26'

      # Run your schema migrations here
      - name: Migrate Database
        run: |
          psql -h localhost -U postgres -d testdb -f migrations/schema.sql
        env:
          PGPASSWORD: password

      # Run sqlcheck (add --performance to enable index, schema, and EXPLAIN checks)
      - name: Run sqlcheck
        env:
          DATABASE_URL: "postgres://postgres:password@localhost:5432/testdb?sslmode=disable"
        run: |
          go run github.com/adel-hadadi/sqlcheck/cmd/sqlcheck@latest --performance ./...
```

---

## Limitations

- **Dialect**: Currently supports PostgreSQL (`postgres://` / `postgresql://` URIs).
- **Compile-time Constants**: Only string constants are analyzed. Queries dynamically generated with `fmt.Sprintf` or string concatenation are skipped.

---

## License

This project is open source. See [LICENSE](LICENSE) if available or consult repository maintainers for details.
