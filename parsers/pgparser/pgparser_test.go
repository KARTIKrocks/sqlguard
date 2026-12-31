package pgparser

import (
	"reflect"
	"strings"
	"testing"

	"github.com/KARTIKrocks/sqlguard/analyzer"
)

func TestParser_ExactStructuralFacts(t *testing.T) {
	p := New()
	tests := []struct {
		name string
		sql  string
		want analyzer.Statement
	}{
		{
			name: "cte-wrapped delete with where",
			sql:  "WITH r AS (SELECT id FROM o WHERE ts > now()) DELETE FROM o WHERE id IN (SELECT id FROM r)",
			want: analyzer.Statement{Kind: analyzer.StmtDelete, HasWhere: true, Exact: true},
		},
		{
			name: "delete without where",
			sql:  "DELETE FROM users",
			want: analyzer.Statement{Kind: analyzer.StmtDelete, HasWhere: false, Exact: true},
		},
		{
			name: "select star with from",
			sql:  "SELECT * FROM users",
			want: analyzer.Statement{Kind: analyzer.StmtSelect, SelectStar: true, HasFrom: true, Exact: true},
		},
		{
			name: "qualified star",
			sql:  "SELECT u.* FROM users u",
			want: analyzer.Statement{Kind: analyzer.StmtSelect, SelectStar: true, HasFrom: true, Exact: true},
		},
		{
			name: "count star is not select star",
			sql:  "SELECT count(*) FROM users",
			want: analyzer.Statement{Kind: analyzer.StmtSelect, SelectStar: false, HasFrom: true, Exact: true},
		},
		{
			name: "select no from",
			sql:  "SELECT 1",
			want: analyzer.Statement{Kind: analyzer.StmtSelect, HasFrom: false, Exact: true},
		},
		{
			name: "insert with columns",
			sql:  "INSERT INTO users (name) VALUES ('a')",
			want: analyzer.Statement{Kind: analyzer.StmtInsert, InsertColumnsListed: true, Exact: true},
		},
		{
			name: "insert without columns",
			sql:  "INSERT INTO users VALUES ('a')",
			want: analyzer.Statement{Kind: analyzer.StmtInsert, InsertColumnsListed: false, Exact: true},
		},
		{
			// DEFAULT VALUES names no columns and needs none: it inserts no
			// data, so there is no column order for a schema change to shift.
			name: "insert default values counts as listed",
			sql:  "INSERT INTO users DEFAULT VALUES",
			want: analyzer.Statement{Kind: analyzer.StmtInsert, InsertColumnsListed: true, Exact: true},
		},
		{
			name: "order by without limit",
			sql:  "SELECT id FROM users ORDER BY name",
			want: analyzer.Statement{Kind: analyzer.StmtSelect, HasFrom: true, HasOrderBy: true, Exact: true},
		},
		{
			name: "select distinct",
			sql:  "SELECT DISTINCT name FROM users",
			want: analyzer.Statement{Kind: analyzer.StmtSelect, HasFrom: true, SelectDistinct: true, Exact: true},
		},
		{
			name: "distinct on",
			sql:  "SELECT DISTINCT ON (dept) dept, name FROM emp",
			want: analyzer.Statement{Kind: analyzer.StmtSelect, HasFrom: true, SelectDistinct: true, Exact: true},
		},
		{
			name: "count distinct is not select distinct",
			sql:  "SELECT count(DISTINCT id) FROM users",
			want: analyzer.Statement{Kind: analyzer.StmtSelect, HasFrom: true, Exact: true},
		},
		{
			name: "literal offset",
			sql:  "SELECT id FROM users WHERE x = 1 ORDER BY id LIMIT 10 OFFSET 5000",
			want: analyzer.Statement{Kind: analyzer.StmtSelect, HasFrom: true, HasWhere: true, HasOrderBy: true, HasLimit: true, OffsetValue: 5000, Exact: true},
		},
		{
			name: "parameterized offset is zero",
			sql:  "SELECT id FROM users WHERE x = 1 LIMIT 10 OFFSET $1",
			want: analyzer.Statement{Kind: analyzer.StmtSelect, HasFrom: true, HasWhere: true, HasLimit: true, Exact: true},
		},
		{
			// The grammar builds a Limit node for a bare OFFSET; it bounds
			// nothing, so HasLimit must stay false (#82).
			name: "offset without limit is unbounded",
			sql:  "SELECT a FROM t ORDER BY a OFFSET 5000",
			want: analyzer.Statement{Kind: analyzer.StmtSelect, HasFrom: true, HasOrderBy: true, OffsetValue: 5000, Exact: true},
		},
		{
			name: "parenthesised offset without limit is unbounded",
			sql:  "(SELECT a FROM t ORDER BY a OFFSET 5)",
			want: analyzer.Statement{Kind: analyzer.StmtSelect, HasFrom: true, HasOrderBy: true, OffsetValue: 5, Exact: true},
		},
		{
			// An explicit opt-out; the fallback reads it as a LIMIT too.
			name: "limit all counts as a limit",
			sql:  "SELECT a FROM t ORDER BY a LIMIT ALL",
			want: analyzer.Statement{Kind: analyzer.StmtSelect, HasFrom: true, HasOrderBy: true, HasLimit: true, Exact: true},
		},
		{
			name: "insert select star",
			sql:  "INSERT INTO t (a) SELECT * FROM u",
			want: analyzer.Statement{Kind: analyzer.StmtInsert, InsertColumnsListed: true, SelectStar: true, Exact: true},
		},
		{
			name: "cte-prefixed insert select star",
			sql:  "WITH c AS (SELECT 1 AS n) INSERT INTO t (a) SELECT * FROM c",
			want: analyzer.Statement{Kind: analyzer.StmtInsert, InsertColumnsListed: true, SelectStar: true, Exact: true},
		},
		{
			name: "insert values has no star",
			sql:  "INSERT INTO t (a) VALUES (1)",
			want: analyzer.Statement{Kind: analyzer.StmtInsert, InsertColumnsListed: true, Exact: true},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st, err := p.Parse(tt.sql)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if st.Kind != tt.want.Kind ||
				st.HasWhere != tt.want.HasWhere ||
				st.HasLimit != tt.want.HasLimit ||
				st.HasOrderBy != tt.want.HasOrderBy ||
				st.HasFrom != tt.want.HasFrom ||
				st.SelectStar != tt.want.SelectStar ||
				st.SelectDistinct != tt.want.SelectDistinct ||
				st.OffsetValue != tt.want.OffsetValue ||
				st.InsertColumnsListed != tt.want.InsertColumnsListed ||
				st.Exact != tt.want.Exact {
				t.Errorf("Parse(%q)\n got: %+v\nwant: %+v", tt.sql, *st, tt.want)
			}
		})
	}
}

func TestParser_FallsBackOnUnparseable(t *testing.T) {
	p := New()
	// Driver placeholders the PG grammar won't accept as-is still must not
	// error, and must come back as a best-effort (non-exact) Statement.
	st, err := p.Parse("SELECT * FROM t WHERE id = ?")
	if err != nil {
		t.Fatalf("fallback path must not error: %v", err)
	}
	if st == nil {
		t.Fatal("nil statement")
	}
	if st.Exact {
		t.Error("expected Exact=false when grammar rejected the SQL")
	}
}

func TestParser_IntegratesWithAnalyzer(t *testing.T) {
	a := analyzer.Default().WithParser(New())

	got := a.Analyze("DELETE FROM users -- WHERE id = 1")
	if len(got) != 1 || got[0].RuleName != "delete-without-where" {
		t.Errorf("expected delete-without-where (WHERE only in comment), got %+v", got)
	}

	if r := a.Analyze("SELECT id FROM users WHERE id = 1 LIMIT 1"); len(r) != 0 {
		t.Errorf("expected no findings for safe query, got %+v", r)
	}
}

// TestParser_KeepsFallbackFactsForUnmodelledStatements pins the other half of
// the parity contract: a statement the grammar parses but this parser has no
// case for derives nothing from its AST, so it must come back exactly as the
// fallback built it, not Exact. Blanking the structural fields there dropped
// select-star from CREATE VIEW ... AS SELECT * and its kin (#81).
func TestParser_KeepsFallbackFactsForUnmodelledStatements(t *testing.T) {
	for _, sql := range []string{
		"CREATE VIEW v AS SELECT * FROM t",
		"CREATE TABLE c AS SELECT * FROM t",
		"CREATE TABLE c AS SELECT a FROM t ORDER BY a",
		"EXPLAIN SELECT * FROM t",
		"ALTER TABLE t ADD COLUMN c INT NOT NULL",
		"CREATE TABLE t (id INT)",
		"SET search_path = public",
	} {
		t.Run(sql, func(t *testing.T) {
			want, _ := analyzer.NewFallbackParser().Parse(sql)
			got, err := New().Parse(sql)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("Parse(%q)\n got: %+v\nwant: %+v", sql, *got, *want)
			}
		})
	}
}

// TestParser_KeepsFindingsTheGrammarHasNoReasonToDrop pins specific findings
// the grammar once dropped without having derived anything that disproves them.
func TestParser_KeepsFindingsTheGrammarHasNoReasonToDrop(t *testing.T) {
	a := analyzer.Default().WithParser(New())
	tests := []struct {
		sql  string
		want []string
	}{
		{"CREATE VIEW v AS SELECT * FROM t", []string{"select-star"}},  // #81
		{"CREATE TABLE c AS SELECT * FROM t", []string{"select-star"}}, // #81
		{"EXPLAIN SELECT * FROM t", []string{"select-star"}},           // #81
		{"INSERT INTO t (a) SELECT * FROM u", []string{"select-star"}}, // #81
		{"SELECT * FROM t UNION SELECT * FROM u", []string{"select-star", "select-without-limit"}},
		{"SELECT a FROM t UNION SELECT b FROM u ORDER BY a", []string{"orderby-without-limit", "select-without-limit"}},
		{"INSERT INTO t (a) SELECT * FROM u UNION SELECT * FROM v", []string{"select-star"}},
		{"WITH c AS (SELECT 1 AS n) INSERT INTO t (a) SELECT * FROM c", []string{"select-star"}},                              // #81
		{"SELECT a FROM t OFFSET 100", []string{"select-without-limit"}},                                                      // #82
		{"SELECT a FROM t ORDER BY a OFFSET 5000", []string{"large-offset", "orderby-without-limit", "select-without-limit"}}, // #82
	}
	for _, tt := range tests {
		t.Run(tt.sql, func(t *testing.T) {
			got := ruleSet(a.Analyze(tt.sql))
			for _, name := range tt.want {
				if _, ok := got[name]; !ok {
					t.Errorf("missing %q, got %v", name, got)
				}
			}
		})
	}
}

// TestParser_NeverAddsFindingTheFallbackDoesNot pins the direction of the
// trade-off website/docs/parsers.md promises: opting into the real grammar
// removes findings the heuristics guessed wrong, and never adds one the
// zero-dependency default would not have produced. A statement kind the
// grammar understands but the rules were never taught about is the shape that
// breaks it — INSERT ... DEFAULT VALUES did, by refilling
// InsertColumnsListed from len(Columns) alone after blanking it (#68).
//
// Some rows below need matching support in the core's fallback parser; see
// fallbackKnowsInsertLikeKeywords for why they are skipped against an older
// core rather than failing.
func TestParser_NeverAddsFindingTheFallbackDoesNot(t *testing.T) {
	// Fallback-only findings are expected and allowed: they are the false
	// positives the grammar exists to drop.
	corpus := []string{
		`UPDATE t SET a = E'it\'s where'`,
		`UPDATE t SET a = E'O\'Brien' WHERE id = 1`,
		"UPDATE t SET a = 1 /* /* x */ where */",
		"UPDATE t SET a = 1 -- note\rWHERE id = 1",
		"INSERT INTO t DEFAULT VALUES",
		"INSERT INTO t DEFAULT VALUES RETURNING id",
		// UPSERT is accepted by the CockroachDB-derived grammar behind this
		// parser, so it reaches the INSERT node while a keyword-list heuristic
		// would not recognize the statement at all.
		"UPSERT INTO t VALUES (1)",
		"UPSERT INTO t (a) VALUES (1)",
		// A CTE prefix puts the keyword mid-statement, past the leading-keyword
		// check that classifies the plain form.
		"WITH c AS (SELECT 1 AS n) UPSERT INTO t SELECT n FROM c",
		"WITH c AS (SELECT 1 AS n) UPSERT INTO t (a) SELECT n FROM c",
		"WITH c AS (SELECT replace(a, 'x', 'y') AS n FROM u) SELECT n FROM c",
		"INSERT INTO t VALUES (1) RETURNING id",
		"INSERT INTO t (a) VALUES (1) ON CONFLICT (a) DO NOTHING",
		"SELECT replace(name, 'a', 'b') FROM t",
		"INSERT INTO t (a, b) VALUES (1, 2)",
		"INSERT INTO t VALUES (1, 2)",
		"INSERT INTO t (a) SELECT x FROM u",
		"WITH c AS (SELECT 1) INSERT INTO t (a) SELECT n FROM c",
		"SELECT * FROM users",
		"SELECT id FROM users WHERE id = 1",
		"SELECT id FROM users ORDER BY id",
		"SELECT DISTINCT id FROM users LIMIT 10",
		"SELECT 1",
		"DELETE FROM t",
		"DELETE FROM t WHERE id = 1",
		"UPDATE t SET a = 1",
		"UPDATE t SET a = 1 WHERE id = 2",
		"ALTER TABLE t ADD COLUMN c INT NOT NULL",
		"ALTER TABLE t ADD COLUMN c INT NOT NULL DEFAULT 0",
		"CREATE TABLE t (id INT)",
		"CREATE INDEX idx ON t (a)",
		"DROP TABLE t",
		"TRUNCATE TABLE t",
		"BEGIN",
		"COMMIT",
		"ROLLBACK",
		"SET search_path = public",
		"SELECT a FROM t ORDER BY a OFFSET 5000",
		"SELECT a FROM t, u WHERE t.id = u.id",
		"SELECT a FROM t, u",
		"SELECT a FROM t WHERE a IN (1, 2, 3)",
		"SELECT a FROM t WHERE name LIKE '%abc%'",
		"SELECT a FROM t WHERE lower(email) = 'x'",
		"(SELECT a FROM t) UNION (SELECT b FROM u)",
		"VALUES (1), (2)",
		"SELECT t.* FROM t",
		"SELECT * FROM t LIMIT 1 OFFSET 2000",
		"SELECT a FROM t OFFSET 100",
		"SELECT a FROM t ORDER BY a LIMIT ALL",
		"(SELECT a FROM t ORDER BY a)",
		"(SELECT a FROM t ORDER BY a OFFSET 5)",
		"(SELECT a FROM t ORDER BY a LIMIT 5)",
		"SELECT a FROM t UNION SELECT b FROM u ORDER BY a",
		"SELECT * FROM t UNION SELECT * FROM u",
		"SELECT a FROM t WHERE x = 1 UNION SELECT b FROM u",
		"SELECT a FROM t UNION SELECT b FROM (SELECT b FROM u LIMIT 3) s",
		"SELECT a FROM t UNION SELECT b FROM (SELECT b FROM u WHERE x = 1) s",
		"SELECT a FROM t UNION SELECT b FROM u WHERE b IN (SELECT c FROM v LIMIT 1) ORDER BY a",
		"INSERT INTO t (a) SELECT * FROM u UNION SELECT * FROM v",
		"INSERT INTO t (a) SELECT * FROM u",
		"WITH c AS (SELECT 1 AS n) INSERT INTO t (a) SELECT * FROM c",
		"CREATE VIEW v AS SELECT * FROM t",
		"CREATE TABLE c AS SELECT a FROM t ORDER BY a",
		"EXPLAIN SELECT * FROM t",
		// A WHERE / LIMIT only some subqueries bound (#91).
		"(SELECT a FROM t WHERE id = 1) UNION ALL (SELECT b FROM u WHERE id = 2)",
		"(SELECT a FROM t ORDER BY a LIMIT 10) UNION ALL (SELECT b FROM u ORDER BY b LIMIT 10)",
		"SELECT * FROM t JOIN u ON u.id IN (SELECT id FROM v WHERE flag = 1)",
		"SELECT a FROM (SELECT a FROM t LIMIT 3) s",
		"SELECT a FROM (SELECT a, (SELECT 1 FROM v WHERE v.x = 1) FROM t) s",
		"SELECT a FROM t UNION SELECT a FROM u, (SELECT 1 FROM v LIMIT 1) s",
		"SELECT a FROM (SELECT a FROM t WHERE x = 1) s",
		"SELECT a FROM t WHERE id IN (SELECT id FROM u LIMIT 1) ORDER BY a",
		"SELECT (SELECT max(b) FROM u WHERE u.id = t.id) FROM t",
		"UPDATE t SET a = (SELECT b FROM u WHERE u.id = t.id)",
		"WITH c AS (SELECT a FROM t WHERE x = 1 LIMIT 3) SELECT a FROM c",
		"WITH c AS (SELECT id FROM u WHERE x = 1) DELETE FROM t",
	}

	fallback := analyzer.Default().WithDialect(analyzer.DialectPostgres)
	exact := analyzer.Default().WithParser(New())
	coreKnows := fallbackKnowsInsertLikeKeywords()
	coreScopes := fallbackScopesWhereLimit()
	coreUnwraps := fallbackUnwrapsStatementParens()

	for _, sql := range corpus {
		t.Run(sql, func(t *testing.T) {
			if !coreKnows && needsCoreKeywordSupport(sql) {
				t.Skip("linked core predates the fallback's row-inserting keyword support")
			}
			if !coreScopes && strings.Contains(sql, "(SELECT") {
				t.Skip("linked core predates the fallback's scoped WHERE / LIMIT (#91)")
			}
			if !coreUnwraps && strings.HasPrefix(sql, "(") {
				t.Skip("linked core predates the fallback reading a parenthesised statement's ORDER BY")
			}
			base := ruleSet(fallback.Analyze(sql))
			for name := range ruleSet(exact.Analyze(sql)) {
				if _, ok := base[name]; !ok {
					t.Errorf("%s reports %q, the fallback does not", "pgparser", name)
				}
			}
		})
	}
}

// needsCoreKeywordSupport reports whether a corpus entry's parity depends on
// the core recognizing a row-inserting keyword other than a leading
// "INSERT INTO". It matches on the keyword appearing anywhere, not just at the
// front, because a CTE prefix puts it mid-statement; an entry that merely
// mentions REPLACE as a function is skipped too, which costs nothing.
func needsCoreKeywordSupport(sql string) bool {
	up := strings.ToUpper(strings.TrimSpace(sql))
	if strings.Contains(up, "REPLACE") || strings.Contains(up, "UPSERT") {
		return true
	}
	// INSERT with the optional INTO omitted.
	i := strings.Index(up, "INSERT")
	return i >= 0 && !strings.HasPrefix(strings.TrimSpace(up[i+len("INSERT"):]), "INTO")
}

func ruleSet(rs []analyzer.Result) map[string]struct{} {
	out := make(map[string]struct{}, len(rs))
	for _, r := range rs {
		out[r.RuleName] = struct{}{}
	}
	return out
}

// fallbackKnowsInsertLikeKeywords reports whether the linked core recognizes
// the row-inserting keywords that are not spelled INSERT. That support and
// this test ship in the same release, but this is a separate module: under
// GOWORK=off it builds against the core its go.mod requires, which until the
// next lockstep tag predates the support. Parity against an older core is a
// version skew rather than a parity bug, so the rows that depend on it are
// skipped there instead of failing. go.work (local dev and CI) always builds
// against this tree, where they run.
func fallbackKnowsInsertLikeKeywords() bool {
	st, _ := analyzer.NewFallbackParser().Parse("REPLACE INTO t VALUES (1)")
	return st.Kind == analyzer.StmtInsert
}

// fallbackUnwrapsStatementParens reports whether the linked core reads the
// ORDER BY of a statement wrapped in parentheses as the statement's own, as the
// grammar does. Skipped against an older core for the same reason as
// fallbackKnowsInsertLikeKeywords.
func fallbackUnwrapsStatementParens() bool {
	st, _ := analyzer.NewFallbackParser().Parse("(SELECT a FROM t ORDER BY a)")
	return st.HasOrderBy
}

// fallbackScopesWhereLimit reports whether the linked core ignores a WHERE
// inside a scalar subquery when deciding whether a statement is filtered.
func fallbackScopesWhereLimit() bool {
	st, _ := analyzer.NewFallbackParser().Parse("SELECT (SELECT b FROM u WHERE x = 1) FROM t")
	return !st.HasWhere
}
