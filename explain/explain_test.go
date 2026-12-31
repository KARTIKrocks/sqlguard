package explain

import (
	"database/sql"
	"strings"
	"testing"

	"github.com/KARTIKrocks/sqlguard/analyzer"
)

func TestValidate(t *testing.T) {
	// wantKind is asserted on every case, including the rejected ones: the kind
	// drives isDML, which picks the transaction mode in analyzeMySQL. A
	// classification regression there would silently reintroduce MySQL error
	// 1792 (a DML EXPLAIN inside a READ ONLY transaction), which no unit test
	// can observe.
	cases := []struct {
		name     string
		query    string
		allowDML bool
		wantErr  string // substring; "" means no error
		wantSafe string // expected returned statement when no error
		wantKind analyzer.StmtKind
	}{
		{"select ok", `SELECT * FROM t WHERE id = 1`, false, "", `SELECT * FROM t WHERE id = 1`, analyzer.StmtSelect},
		{"with ok", `WITH c AS (SELECT 1) SELECT * FROM c`, false, "", `WITH c AS (SELECT 1) SELECT * FROM c`, analyzer.StmtSelect},
		{"trailing semicolon trimmed", `SELECT 1;`, false, "", `SELECT 1`, analyzer.StmtSelect},
		{"empty", `   `, false, "empty", "", analyzer.StmtUnknown},
		{"stacked statements", `SELECT 1; DROP TABLE users`, false, "multi-statement", "", analyzer.StmtUnknown},
		{"semicolon in comment is fine", "SELECT 1 -- ; DROP\n", false, "", "SELECT 1 -- ; DROP", analyzer.StmtSelect},
		{"semicolon in string is fine", `SELECT * FROM t WHERE s = 'a;b'`, false, "", `SELECT * FROM t WHERE s = 'a;b'`, analyzer.StmtSelect},
		{"stack hidden after string", `SELECT 'a;b'; DELETE FROM t`, false, "multi-statement", "", analyzer.StmtUnknown},
		{"dml refused by default", `DELETE FROM t WHERE id = 1`, false, "data-modifying", "", analyzer.StmtDelete},
		{"update refused by default", `UPDATE t SET a = 1`, false, "data-modifying", "", analyzer.StmtUpdate},
		{"insert refused by default", `INSERT INTO t (a) VALUES (1)`, false, "data-modifying", "", analyzer.StmtInsert},
		{"dml allowed with opt-in", `DELETE FROM t WHERE id = 1`, true, "", `DELETE FROM t WHERE id = 1`, analyzer.StmtDelete},
		{"update allowed with opt-in", `UPDATE t SET a = 1`, true, "", `UPDATE t SET a = 1`, analyzer.StmtUpdate},
		// A CTE-wrapped DML statement starts with WITH but must not classify as
		// SELECT: on MySQL that would leave it in a READ ONLY transaction.
		{"cte-wrapped delete is dml", `WITH c AS (SELECT 1) DELETE FROM t WHERE id = 1`, true, "", `WITH c AS (SELECT 1) DELETE FROM t WHERE id = 1`, analyzer.StmtDelete},
		{"cte-wrapped update is dml", `WITH c AS (SELECT 1) UPDATE t SET a = 1`, true, "", `WITH c AS (SELECT 1) UPDATE t SET a = 1`, analyzer.StmtUpdate},
		{"cte-wrapped insert is dml", `WITH c AS (SELECT 1) INSERT INTO t SELECT * FROM c`, true, "", `WITH c AS (SELECT 1) INSERT INTO t SELECT * FROM c`, analyzer.StmtInsert},
		{"cte-wrapped delete refused by default", `WITH c AS (SELECT 1) DELETE FROM t WHERE id = 1`, false, "data-modifying", "", analyzer.StmtDelete},
		{"comment without a space after the separator", `SELECT 1; --done`, false, "", `SELECT 1; --done`, analyzer.StmtSelect},
		{"backslash quote hiding a separator", `SELECT E'\''; DROP TABLE t`, false, "multi-statement", "", analyzer.StmtUnknown},
		{"ddl always refused", `DROP TABLE users`, true, "non-SELECT", "", analyzer.StmtOther},
		{"set always refused", `SET search_path = x`, true, "non-SELECT", "", analyzer.StmtOther},
		{"truncate refused", `TRUNCATE t`, true, "non-SELECT", "", analyzer.StmtOther},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p, err := New(new(sql.DB), "postgres")
			if err != nil {
				t.Fatal(err)
			}
			p.allowDML = c.allowDML
			safe, kind, err := p.validate(c.query)

			// Asserted on both paths: a rejected DML statement must still be
			// classified as DML, not folded into StmtUnknown.
			if kind != c.wantKind {
				t.Errorf("kind = %v, want %v", kind, c.wantKind)
			}
			if isDML(kind) != isDML(c.wantKind) {
				t.Errorf("isDML(%v) = %v, want %v", kind, isDML(kind), isDML(c.wantKind))
			}

			if c.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if safe != c.wantSafe {
					t.Errorf("safe = %q, want %q", safe, c.wantSafe)
				}
				return
			}
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", c.wantErr)
			}
			if !strings.Contains(err.Error(), c.wantErr) {
				t.Errorf("error %q does not contain %q", err, c.wantErr)
			}
		})
	}
}

// TestValidateReadsTheDialect pins that a separator only MySQL sees is refused
// there. A DML EXPLAIN runs in a read-write transaction on MySQL, where a
// smuggled DDL statement implicit-commits past the rollback.
func TestValidateReadsTheDialect(t *testing.T) {
	p, err := New(new(sql.DB), "mysql", WithAllowDML())
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`UPDATE t AS $$ SET id = 1; DROP TABLE t`,
		`UPDATE t SET a = 1 $x$ ; DROP TABLE t`,
		"SELECT 1 AS `it's`; DROP TABLE t",
		`SELECT 1; --DROP TABLE t`,
	} {
		if _, _, err := p.validate(q); err == nil || !strings.Contains(err.Error(), "multi-statement") {
			t.Errorf("validate(%q) error = %v, want a multi-statement refusal", q, err)
		}
	}
}

// Neither a comment nor a backslash may hide DML, or make a SELECT look like it.
func TestValidateReadsCommentsAndEscapes(t *testing.T) {
	tests := []struct {
		dialect, sql string
		want         analyzer.StmtKind
	}{
		{"mysql", "# note\nSELECT 1", analyzer.StmtSelect},
		{"mysql", "WITH c AS (SELECT 1) # delete later\nSELECT * FROM c", analyzer.StmtSelect},
		{"mysql", "# SELECT\nDELETE FROM t", analyzer.StmtDelete},
		// DML under NO_BACKSLASH_ESCAPES.
		{"mysql", `WITH c AS (SELECT '\' AS a) DELETE FROM t WHERE b = 'x'`, analyzer.StmtDelete},
		{"mysql", "# note\nWITH c AS (SELECT '\\' AS a) DELETE FROM t WHERE b = 'x'", analyzer.StmtDelete},
		// DML on the versions that run the comment, whatever the escapes.
		{"mysql", "WITH c AS (SELECT 1) /*!50000 DELETE FROM t */", analyzer.StmtDelete},
		{"mysql", `WITH c AS (SELECT 'it\'s' AS a) /*!50000 DELETE FROM t */`, analyzer.StmtDelete},
		{"mysql", `WITH c AS (SELECT 'x\' AS a) /*!50000 DELETE FROM t */`, analyzer.StmtDelete},
		{"postgres", `WITH c AS (SELECT E'\'' AS a) DELETE FROM t WHERE b = 'x'`, analyzer.StmtDelete},
		// DML under standard_conforming_strings = off.
		{"postgres", `WITH c AS (SELECT '\'' AS a) DELETE FROM t WHERE b = 'x'`, analyzer.StmtDelete},
		{"postgres", "WITH c AS (SELECT 1) /* /* */ ' */ DELETE FROM t WHERE b = 'x'", analyzer.StmtDelete},
		{"postgres", "WITH c AS (SELECT 1) -- x\rDELETE FROM t", analyzer.StmtDelete},
		{"postgres", `WITH c AS (SELECT 'C:\' AS a) SELECT * FROM c`, analyzer.StmtSelect},
		// Postgres never runs a comment.
		{"postgres", "WITH c AS (SELECT 1) /*! delete later */ SELECT * FROM c", analyzer.StmtSelect},
	}
	for _, tt := range tests {
		t.Run(tt.dialect+"/"+tt.sql, func(t *testing.T) {
			p, err := New(new(sql.DB), tt.dialect)
			if err != nil {
				t.Fatal(err)
			}
			safe, kind, err := p.validate(tt.sql)
			if kind != tt.want {
				t.Errorf("kind = %v, want %v", kind, tt.want)
			}
			if tt.want == analyzer.StmtSelect {
				if err != nil || safe != tt.sql {
					t.Errorf("got (%q, %v), want the query unchanged", safe, err)
				}
				return
			}
			if safe != "" || err == nil || !strings.Contains(err.Error(), "data-modifying") {
				t.Errorf("got (%q, %v), want a data-modifying refusal", safe, err)
			}
		})
	}
}

// TestFingerprintFollowsTheDialect pins that a MySQL "..." value never reaches
// an issue's fingerprint, and a Postgres "..." name is kept.
func TestFingerprintFollowsTheDialect(t *testing.T) {
	const q = `SELECT * FROM t WHERE name = "alice"`
	for dialect, want := range map[string]string{
		"mysql":    `SELECT * FROM t WHERE name = ?`,
		"postgres": q,
	} {
		p, err := New(new(sql.DB), dialect)
		if err != nil {
			t.Fatal(err)
		}
		if got := p.lexer.Fingerprint(q); got != want {
			t.Errorf("%s: fingerprint = %q, want %q", dialect, got, want)
		}
	}
}
