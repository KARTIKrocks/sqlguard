//go:build integration

// Package integration exercises explain.PlanAnalyzer against live databases.
//
// These tests are excluded from a normal `go test ./...` by the build tag.
// Bring the servers up and run them with:
//
//	docker compose -f test/integration/docker-compose.yml up -d --wait
//	make test-integration
//
// Each test skips when its DSN environment variable is unset, so a partial
// stack (say, Postgres only) still runs the tests it can.
package integration

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/KARTIKrocks/sqlguard/analyzer"
	"github.com/KARTIKrocks/sqlguard/explain"

	_ "github.com/go-sql-driver/mysql"
	_ "github.com/jackc/pgx/v5/stdlib"
)

// DSN environment variables. The defaults in docker-compose.yml are:
//
//	SQLGUARD_TEST_PG_DSN      postgres://sqlguard:sqlguard@localhost:55432/sqlguard?sslmode=disable
//	SQLGUARD_TEST_MYSQL_DSN   root:sqlguard@tcp(localhost:53306)/sqlguard
//	SQLGUARD_TEST_MARIADB_DSN root:sqlguard@tcp(localhost:53307)/sqlguard
const (
	envPostgres = "SQLGUARD_TEST_PG_DSN"
	envMySQL    = "SQLGUARD_TEST_MYSQL_DSN"
	envMariaDB  = "SQLGUARD_TEST_MARIADB_DSN"
)

// connect opens the database named by env, skipping the test when it is unset.
// driver is the database/sql driver name ("pgx" or "mysql").
func connect(t *testing.T, env, driver string) *sql.DB {
	t.Helper()
	return connectWith(t, env, driver, "")
}

// connectWith is connect with params, written as a URL query, set in the DSN.
func connectWith(t *testing.T, env, driver, params string) *sql.DB {
	t.Helper()

	dsn := os.Getenv(env)
	if dsn == "" {
		t.Skipf("%s not set; start the stack with `docker compose -f test/integration/docker-compose.yml up -d --wait`", env)
	}

	dsn, err := withParams(driver, dsn, params)
	if err != nil {
		t.Fatalf("%s: %v", env, err)
	}
	db, err := sql.Open(driver, dsn)
	if err != nil {
		t.Fatalf("open %s: %v", driver, err)
	}
	t.Cleanup(func() { _ = db.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		t.Fatalf("ping %s: %v", driver, err)
	}
	return db
}

// withParams returns dsn with each parameter in params set, replacing the
// value dsn gives it. Every other setting is kept.
func withParams(driver, dsn, params string) (string, error) {
	if params == "" {
		return dsn, nil
	}
	set, err := url.ParseQuery(params)
	if err != nil {
		return "", err
	}
	if driver == "mysql" {
		// The parameters follow the last "/"; a "?" before it is in the
		// password. The driver keeps the last value of a repeated parameter.
		sep := "?"
		if strings.Contains(dsn[strings.LastIndexByte(dsn, '/')+1:], "?") {
			sep = "&"
		}
		return dsn + sep + params, nil
	}
	if !strings.Contains(dsn, "://") {
		// Keyword form, where pgx also keeps the last value.
		for k := range set {
			dsn += fmt.Sprintf(" %s='%s'", k, set.Get(k))
		}
		return dsn, nil
	}
	u, err := url.Parse(dsn)
	if err != nil {
		return "", err
	}
	q := u.Query()
	for k := range set {
		q.Set(k, set.Get(k))
	}
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// exec runs each statement in order, failing the test on the first error. Each
// statement carries its own deadline, so a wedged server surfaces as a context
// error rather than hanging until the suite-wide test timeout. The context is
// not tied to t via testCtx, so exec is also safe to call from a t.Cleanup.
func exec(t *testing.T, db *sql.DB, stmts ...string) {
	t.Helper()
	for _, s := range stmts {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		_, err := db.ExecContext(ctx, s)
		cancel()
		if err != nil {
			t.Fatalf("exec %q: %v", s, err)
		}
	}
}

// testCtx returns a context that expires well before the Go test timeout, so a
// hung server surfaces as a test failure rather than a panic.
func testCtx(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// always is a rule that fires on every statement, so no result means the query
// was suppressed.
func always(*analyzer.Statement) (analyzer.Result, bool) {
	return analyzer.Result{RuleName: "always"}, true
}

// ruleNames returns the RuleName of every issue, in order.
func ruleNames(issues []analyzer.Result) []string {
	names := make([]string, len(issues))
	for i, r := range issues {
		names[i] = r.RuleName
	}
	return names
}

// hasRule reports whether any issue carries the given rule name.
func hasRule(issues []analyzer.Result, name string) bool {
	for _, r := range issues {
		if r.RuleName == name {
			return true
		}
	}
	return false
}

// analyzerFor builds a PlanAnalyzer, failing the test if construction errors.
func analyzerFor(t *testing.T, db *sql.DB, dialect string, opts ...explain.Option) *explain.PlanAnalyzer {
	t.Helper()
	p, err := explain.New(db, dialect, opts...)
	if err != nil {
		t.Fatalf("explain.New(%q): %v", dialect, err)
	}
	return p
}
