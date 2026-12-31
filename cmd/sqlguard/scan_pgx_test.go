package main

import (
	"errors"
	"go/ast"
	"go/parser"
	"go/types"
	"slices"
	"strings"
	"testing"

	"github.com/KARTIKrocks/sqlguard/analyzer"
)

// pgxStub has the real import path and the real signatures, so receiver-type
// matching is exercised without downloading pgx.
const pgxStub = `package pgx

import "context"

type Rows interface{ Close() }

type Tx interface {
	Exec(ctx context.Context, sql string, arguments ...any) (int, error)
	Query(ctx context.Context, sql string, args ...any) (Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) Rows
	Prepare(ctx context.Context, name, sql string) (*int, error)
}

type QueuedQuery struct{}

type Batch struct{}

func (b *Batch) Queue(query string, arguments ...any) *QueuedQuery { return nil }
`

// createPgxModule makes dir a module whose pgx/v5 dependency is pgxStub.
func createPgxModule(t *testing.T, dir string) {
	t.Helper()
	createTestFile(t, dir, "go.mod", `module example.com/m

go 1.26

require github.com/jackc/pgx/v5 v5.0.0

replace github.com/jackc/pgx/v5 => ./pgxstub
`)
	createFileInSubdir(t, dir, "pgxstub/go.mod", "module github.com/jackc/pgx/v5\n\ngo 1.26\n")
	createFileInSubdir(t, dir, "pgxstub/pgx.go", pgxStub)
}

// scanFindings scans dir and returns "rule query" per finding. It calls scanDir
// rather than the command, which writes to the process-wide os.Stdout.
func scanFindings(t *testing.T, dir string) []string {
	t.Helper()
	results, files, err := scanDir(dir, analyzer.Default(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if files == 0 {
		t.Fatal("no files scanned")
	}
	found := make([]string, 0, len(results))
	for _, r := range results {
		found = append(found, r.RuleName+" "+strings.Join(strings.Fields(r.Query), " "))
	}
	return found
}

func assertFindings(t *testing.T, got, want []string) {
	t.Helper()
	got, want = slices.Clone(got), slices.Clone(want)
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("findings mismatch\n got: %q\nwant: %q", got, want)
	}
}

func TestScan_ContextFirstCalls(t *testing.T) {
	const header = `package example

import (
	"context"
	"fmt"

	"example.com/m/queries"
	"github.com/jackc/pgx/v5"
)

var _ = fmt.Sprintf
var _ = queries.DeleteAll

const deleteAll = "DELETE FROM local_const"

const listAll = ` + "`-- name: ListAll :many\nSELECT id FROM members\n`" + `

// Has context.Context's methods without being it, like *gin.Context.
type reqCtx struct{ context.Context }

type ownCtxRepo struct{}

func (ownCtxRepo) Exec(c *reqCtx, sql string) {}

type embedsBatch struct{ *pgx.Batch }

type jobs struct{}

func (jobs) Queue(name string) {}

// Same type name as pgx's, different package.
type Batch struct{}

func (*Batch) Queue(name string) {}

type variadicPreparer struct{}

func (variadicPreparer) Prepare(ctx context.Context, sql string, opts ...any) {}

type sqlFirstPreparer struct{}

func (sqlFirstPreparer) Prepare(ctx context.Context, query, name string) {}

type queryNamePreparer struct{}

func (queryNamePreparer) Prepare(ctx context.Context, queryName, sql string) {}

type unnamedPreparer interface {
	Prepare(context.Context, string, string) error
}

func two() (context.Context, string) { return nil, "" }

type pair struct{}

func (pair) Exec(ctx context.Context, sql string) {}

func f(ctx context.Context, rc *reqCtx, tx pgx.Tx, table string) {
`
	const deleteRule = "delete-without-where DELETE FROM "

	tests := []struct {
		name string
		body string
		want []string
	}{
		{"Exec literal", `tx.Exec(ctx, "DELETE FROM t")`, []string{deleteRule + "t"}},
		{"Query literal", `tx.Query(ctx, "DELETE FROM t")`, []string{deleteRule + "t"}},
		{"QueryRow literal", `tx.QueryRow(ctx, "DELETE FROM t", 1)`, []string{deleteRule + "t"}},
		{"Exec const", `tx.Exec(ctx, deleteAll)`, []string{deleteRule + "local_const"}},
		{"Query const", `tx.Query(ctx, deleteAll)`, []string{deleteRule + "local_const"}},
		{"QueryRow const", `tx.QueryRow(ctx, deleteAll)`, []string{deleteRule + "local_const"}},
		{"Exec cross-package const", `tx.Exec(ctx, queries.DeleteAll)`, []string{deleteRule + "other_pkg"}},
		{"Query cross-package const", `tx.Query(ctx, queries.DeleteAll)`, []string{deleteRule + "other_pkg"}},
		{"QueryRow cross-package const", `tx.QueryRow(ctx, queries.DeleteAll)`, []string{deleteRule + "other_pkg"}},
		{"Exec Sprintf", `tx.Exec(ctx, fmt.Sprintf("DELETE FROM %s", table))`, []string{deleteRule + "sqlguard"}},
		{"Query Sprintf", `tx.Query(ctx, fmt.Sprintf("DELETE FROM %s", table))`, []string{deleteRule + "sqlguard"}},
		{"QueryRow Sprintf", `tx.QueryRow(ctx, fmt.Sprintf("DELETE FROM %s", table))`, []string{deleteRule + "sqlguard"}},
		{"sqlc header", `tx.Query(ctx, listAll)`, []string{"select-without-limit SELECT id FROM members"}},
		{"context from a call", `tx.Exec(context.Background(), "DELETE FROM t")`, []string{deleteRule + "t"}},
		{"type implementing context", `tx.Exec(rc, "DELETE FROM t")`, []string{deleteRule + "t"}},
		{"parameter of a type implementing context", `ownCtxRepo{}.Exec(rc, "DELETE FROM t")`, []string{deleteRule + "t"}},
		{"bind argument is not the SQL", `tx.Exec(ctx, table, "DELETE FROM t")`, nil},

		{"Prepare takes a name", `tx.Prepare(ctx, "del", "DELETE FROM t")`, []string{deleteRule + "t"}},
		{"Prepare name is not SQL", `tx.Prepare(ctx, "DELETE FROM name", "SELECT 1")`, nil},
		{"Prepare with options", `variadicPreparer{}.Prepare(ctx, "DELETE FROM t", "x")`, []string{deleteRule + "t"}},
		{"Prepare with the SQL before the name", `sqlFirstPreparer{}.Prepare(ctx, "DELETE FROM t", "x")`, []string{deleteRule + "t"}},
		{"Prepare with a name parameter called queryName", `queryNamePreparer{}.Prepare(ctx, "x", "DELETE FROM t")`, []string{deleteRule + "t"}},
		{"Prepare with unnamed parameters", `var p unnamedPreparer; p.Prepare(ctx, "x", "DELETE FROM t")`, []string{deleteRule + "t"}},

		{"Batch.Queue", `b := &pgx.Batch{}; b.Queue("DELETE FROM t")`, []string{deleteRule + "t"}},
		{"Batch.Queue on a value", `var b pgx.Batch; b.Queue(deleteAll, 1)`, []string{deleteRule + "local_const"}},
		{"Batch.Queue promoted", `embedsBatch{}.Queue("DELETE FROM t")`, []string{deleteRule + "t"}},
		{"unrelated Queue", `jobs{}.Queue("DELETE FROM t")`, nil},
		{"unrelated Batch.Queue", `(&Batch{}).Queue("DELETE FROM t")`, nil},

		{"suppressed trailing", `tx.Exec(ctx, "DELETE FROM t") // sqlguard:ignore`, nil},
		{"suppressed above", "// sqlguard:ignore:delete-without-where\n\ttx.Exec(ctx, \"DELETE FROM t\")", nil},
		{"suppressed Queue", "b := &pgx.Batch{}\n\tb.Queue(\"DELETE FROM t\") // sqlguard:ignore", nil},

		{"multi-value argument", `pair{}.Exec(two())`, nil},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			createPgxModule(t, dir)
			createFileInSubdir(t, dir, "queries/queries.go",
				"package queries\n\nconst DeleteAll = \"DELETE FROM other_pkg\"\n")
			createTestFile(t, dir, "q.go", header+"\t"+tt.body+"\n}\n")
			assertFindings(t, scanFindings(t, dir), tt.want)
		})
	}
}

// The scan that motivated the fix: it must fail the build, not pass it.
func TestScan_PgxIssuesFailTheScan(t *testing.T) {
	dir := t.TempDir()
	createPgxModule(t, dir)
	createTestFile(t, dir, "q.go", `package example

import (
	"context"

	"github.com/jackc/pgx/v5"
)

const listAll = "SELECT * FROM members"

func f(ctx context.Context, tx pgx.Tx) {
	tx.Exec(ctx, "DELETE FROM members")
	tx.Query(ctx, listAll)
}
`)

	out, err := captureScanOutput(t, dir)

	if !errors.Is(err, errIssuesFound) {
		t.Errorf("expected errIssuesFound, got %v", err)
	}
	for _, rule := range []string{"delete-without-where", "select-star", "select-without-limit"} {
		if !strings.Contains(out, rule) {
			t.Errorf("expected %s, got:\n%s", rule, out)
		}
	}
}

func TestScan_DatabaseSQLArgumentsUnchanged(t *testing.T) {
	const src = `package example

import (
	"context"
	"database/sql"
)

type repo interface {
	Query(sql string, args ...any) error
	Prepare(sql, name, comment string) error
}

func f(ctx context.Context, db *sql.DB, r repo, dyn string) {
	db.Query("DELETE FROM a", "x")
	db.QueryContext(ctx, "DELETE FROM b", "x")
	db.Prepare("DELETE FROM c")
	db.PrepareContext(ctx, "DELETE FROM d")
	db.Exec("DELETE FROM e")
	db.ExecContext(ctx, "DELETE FROM f")
	db.QueryRow("DELETE FROM g")
	db.QueryRowContext(ctx, "DELETE FROM h")
	r.Query("DELETE FROM i", "x")
	r.Prepare("DELETE FROM j", "x", "y")
	db.Query(dyn, "DELETE FROM bind_value")
}
`
	tables := strings.Split("abcdefghij", "")
	want := make([]string, 0, len(tables))
	for _, table := range tables {
		want = append(want, "delete-without-where DELETE FROM "+table)
	}

	t.Run("typed", func(t *testing.T) {
		dir := t.TempDir()
		createModule(t, dir, "example.com/m")
		createTestFile(t, dir, "q.go", src)
		assertFindings(t, scanFindings(t, dir), want)
	})
	t.Run("AST fallback", func(t *testing.T) {
		dir := t.TempDir()
		createTestFile(t, dir, "q.go", src)
		assertFindings(t, scanFindings(t, dir), want)
	})
}

// No go.mod, so there is no type information and the argument is guessed.
func TestScan_ContextFirstWithoutTypes(t *testing.T) {
	dir := t.TempDir()
	createTestFile(t, dir, "q.go", `package example

import (
	"context"
	"fmt"
	"net/http"

	"github.com/jackc/pgx/v5"
)

func f(ctx context.Context, r *http.Request, tx pgx.Tx, b *pgx.Batch, table, dyn string) {
	tx.Exec(ctx, "DELETE FROM a")
	tx.Query(r.Context(), "DELETE FROM b", 1)
	tx.Exec(ctx, fmt.Sprintf("DELETE FROM %s", table))
	tx.Prepare(ctx, "name", "DELETE FROM c")
	tx.Prepare(ctx, dyn, "DELETE FROM d")
	tx.Query(fmt.Sprintf("DELETE FROM %s", table), "bind")
	tx.Query(ctx)
	tx.Query()
	tx.Exec(ctx, dyn)
	b.Queue("DELETE FROM not_matched_without_types")
}
`)

	assertFindings(t, scanFindings(t, dir), []string{
		"delete-without-where DELETE FROM a",
		"delete-without-where DELETE FROM b",
		"delete-without-where DELETE FROM c",
		"delete-without-where DELETE FROM d",
		"delete-without-where DELETE FROM sqlguard",
		"delete-without-where DELETE FROM sqlguard",
	})
}

// A first argument the file itself shows to be a string is an unresolvable
// query, not a context, so the bind value after it must not be analyzed.
func TestScan_WithoutTypesKeepsStringFirstArgument(t *testing.T) {
	dir := t.TempDir()
	createTestFile(t, dir, "q.go", `package example

import (
	"context"
	"fmt"
)

var pkgVar string

func f(ctx context.Context, db DB, param, table string) {
	var typed string
	var inferred = "SELECT 1"
	short := "SELECT 1"
	joined := "SELECT " + table
	n, formatted := 1, fmt.Sprintf("SELECT %s", table)
	db.Query(pkgVar, "DELETE FROM bind_value", n)
	db.Query(param, "DELETE FROM bind_value")
	db.Query(typed, "DELETE FROM bind_value")
	db.Query(inferred, "DELETE FROM bind_value")
	db.Query(short, "DELETE FROM bind_value")
	db.Query(joined, "DELETE FROM bind_value")
	db.Query(formatted, "DELETE FROM bind_value")
	db.Query("SELECT "+table, "DELETE FROM bind_value")
	db.Query((param), "DELETE FROM bind_value")

	derived, cancel := context.WithCancel(ctx)
	defer cancel()
	var declared context.Context
	db.Query(derived, "DELETE FROM a")
	db.Query(declared, "DELETE FROM b")
}
`)

	assertFindings(t, scanFindings(t, dir), []string{
		"delete-without-where DELETE FROM a",
		"delete-without-where DELETE FROM b",
	})
}

// The module loads but pgx does not resolve, as when dependencies were never
// downloaded: the receiver has no type while ctx and constants still do.
func TestScan_ContextFirstWithUnresolvedDriver(t *testing.T) {
	dir := t.TempDir()
	createModule(t, dir, "example.com/m")
	createTestFile(t, dir, "q.go", `package example

import (
	"context"
	"database/sql"

	"github.com/jackc/pgx/v5"
)

const deleteAll = "DELETE FROM a"

type ctxExecer interface {
	Exec(ctx context.Context, sql string) error
}

type handler struct{ req pgx.Unknown }

func f(ctx context.Context, h handler, tx pgx.Tx, b *pgx.Batch, db *sql.DB, e ctxExecer) {
	tx.Exec(ctx, deleteAll)
	tx.Prepare(ctx, "name", "DELETE FROM b")
	tx.Exec(h.req.Context(), "DELETE FROM c")
	tx.Prepare(ctx, pgx.Name, "DELETE FROM d")
	e.Exec(h.req.Context(), "DELETE FROM e")
	db.Exec(pgx.SQL, "DELETE FROM bind_value")
	b.Queue("DELETE FROM not_matched_without_types")
}
`)

	assertFindings(t, scanFindings(t, dir), []string{
		"delete-without-where DELETE FROM a",
		"delete-without-where DELETE FROM b",
		"delete-without-where DELETE FROM c",
		"delete-without-where DELETE FROM d",
		"delete-without-where DELETE FROM e",
	})
}

// Info can be nil, or present with nothing recorded for an expression.
func TestQueryArgExpr_MissingTypesDoNotPanic(t *testing.T) {
	infos := map[string]*types.Info{
		"nil info":   nil,
		"empty info": {},
		"nil type":   {Types: map[ast.Expr]types.TypeAndValue{}},
	}
	calls := map[string]string{
		`tx.Exec(ctx, "sql")`:            `"sql"`,
		`tx.Prepare(ctx, "name", "sql")`: `"sql"`,
		`tx.PrepareContext(ctx, "sql")`:  `"sql"`,
		`db.Query("sql", "bind")`:        `"sql"`,
		`db.Query()`:                     "",
		`db.QueryContext(ctx)`:           "",
	}
	for name, info := range infos {
		for src, want := range calls {
			t.Run(name+"/"+src, func(t *testing.T) {
				e, err := parser.ParseExpr(src)
				if err != nil {
					t.Fatal(err)
				}
				call := e.(*ast.CallExpr)
				if info != nil && info.Types != nil {
					for _, arg := range call.Args {
						info.Types[arg] = types.TypeAndValue{}
					}
				}
				got := ""
				if lit, ok := queryArgExpr(info, call).(*ast.BasicLit); ok {
					got = lit.Value
				}
				if got != want {
					t.Errorf("queryArgExpr = %q, want %q", got, want)
				}
			})
		}
	}
}
