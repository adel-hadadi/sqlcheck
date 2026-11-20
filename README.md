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

### 3. As a Go Analysis Library

You can integrate `sqlcheck` into your own custom analyzer or multichecker:

```go
package main

import (
	"github.com/adel-hadadi/sqlcheck"
	"golang.org/x/tools/go/analysis/singlechecker"
)

func main() {
	singlechecker.Main(sqlcheck.Analyser)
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
          go-version: '1.23'

      # Run your schema migrations here
      - name: Migrate Database
        run: |
          psql -h localhost -U postgres -d testdb -f migrations/schema.sql
        env:
          PGPASSWORD: password

      # Run sqlcheck
      - name: Run sqlcheck
        env:
          DATABASE_URL: "postgres://postgres:password@localhost:5432/testdb?sslmode=disable"
        run: |
          go run github.com/adel-hadadi/sqlcheck/cmd/sqlcheck@latest ./...
```

---

## Limitations

- **Dialect**: Currently supports PostgreSQL (`postgres://` / `postgresql://` URIs).
- **Compile-time Constants**: Only string constants are analyzed. Queries dynamically generated with `fmt.Sprintf` or string concatenation are skipped.

---

## License

This project is open source. See [LICENSE](LICENSE) if available or consult repository maintainers for details.
