package main

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"os"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/joho/godotenv"
)

type User struct {
	ID    int64
	Name  string
	Email string
	Age   int
}

func main() {
	_ = godotenv.Load() // Loads .env if present

	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		log.Fatal("DATABASE_URL environment variable is required")
	}

	db, err := sql.Open("pgx", dsn)
	if err != nil {
		log.Fatalf("failed to open database: %v", err)
	}
	defer db.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := db.PingContext(ctx); err != nil {
		log.Fatalf("failed to ping database: %v", err)
	}

	fmt.Println("Connected to database successfully.")

	// Demonstrate valid queries
	if err := runValidQueries(ctx, db); err != nil {
		log.Printf("error executing valid queries: %v", err)
	}
}

// runValidQueries demonstrates clean, valid SQL queries.
func runValidQueries(ctx context.Context, db *sql.DB) error {
	// 1. Valid QueryContext
	rows, err := db.QueryContext(ctx, "SELECT id, name, email, age FROM users ORDER BY id LIMIT 5")
	if err != nil {
		return fmt.Errorf("query users: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var u User
		if err := rows.Scan(&u.ID, &u.Name, &u.Email, &u.Age); err != nil {
			return fmt.Errorf("scan user: %w", err)
		}
		fmt.Printf("User: #%d %s <%s> (%d y/o)\n", u.ID, u.Name, u.Email, u.Age)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("rows iteration: %w", err)
	}

	// 2. Valid ExecContext with matching parameter count (3 placeholders, 3 args)
	_, err = db.ExecContext(ctx,
		"INSERT INTO users (name, email, age) VALUES ($1, $2, $3) ON CONFLICT (email) DO NOTHING",
		"Adel", "adel@example.com", 25,
	)
	if err != nil {
		return fmt.Errorf("insert user: %w", err)
	}

	return nil
}

// =============================================================================
// The functions below illustrate queries that sqlcheck detects and flags.
// Uncomment or inspect them to see static analysis warnings reported by sqlcheck.
// =============================================================================

// invalidQueriesDemonstration contains examples of queries that sqlcheck catches.
func invalidQueriesDemonstration(ctx context.Context, db *sql.DB) {
	// Error 1: SQL syntax error (FORM instead of FROM)
	// sqlcheck error: "invalid SQL: pq: syntax error at or near \"FORM\""
	_, _ = db.QueryContext(ctx, "SELECT * FORM users")

	// Error 2: Non-existent table relation
	// sqlcheck error: "invalid SQL: pq: relation \"non_existent_table\" does not exist"
	_, _ = db.QueryContext(ctx, "SELECT * FROM non_existent_table")

	// Error 3: Non-existent column
	// sqlcheck error: "invalid SQL: pq: column \"phone_number\" does not exist"
	_ = db.QueryRowContext(ctx, "SELECT phone_number FROM users WHERE id = $1", 1)

	// Error 4: Parameter count mismatch - query expects 3 parameters ($1, $2, $3), but only 2 arguments are passed
	// sqlcheck error: "query expects 3 arguments, got 2"
	_, _ = db.ExecContext(ctx, "INSERT INTO users (name, email, age) VALUES ($1, $2, $3)", "Alice", "alice@example.com")

	// Error 5: Parameter count mismatch - query expects 1 parameter ($1), but 2 arguments are passed
	// sqlcheck error: "query expects 1 arguments, got 2"
	_ = db.QueryRowContext(ctx, "SELECT id, name FROM users WHERE id = $1", 1, "unexpected_second_arg")
}

// performanceQueriesDemonstration contains examples of queries that `sqlcheck --performance` flags.
func performanceQueriesDemonstration(ctx context.Context, db *sql.DB) {
	// 1. SELECT * and missing LIMIT on QueryContext
	_, _ = db.QueryContext(ctx, "SELECT * FROM users")

	// 2. Non-sargable LOWER() on column in WHERE + unindexed column lookup
	_, _ = db.QueryContext(ctx, "SELECT id, name FROM users WHERE LOWER(name) = $1 LIMIT 10", "alice")

	// 3. Leading-wildcard LIKE pattern prevents B-tree index usage
	_, _ = db.QueryContext(ctx, "SELECT id, email FROM users WHERE email LIKE '%@example.com' LIMIT 10")
}
