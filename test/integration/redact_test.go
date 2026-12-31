//go:build integration

package integration

import (
	"database/sql"
	"strings"
	"testing"

	"github.com/KARTIKrocks/sqlguard/analyzer"
)

// A value the server returns was a literal in the query, so it must not
// survive redaction, and a directive in it must not suppress anything.
func testReturnedValueIsRedacted(t *testing.T, db *sql.DB, d analyzer.Dialect, heads []string) {
	t.Helper()
	const secret = "topsecret -- sqlguard:ignore"
	for _, head := range heads {
		t.Run(head, func(t *testing.T) {
			query := head + "'" + secret + "' AS v"
			rows, err := db.QueryContext(testCtx(t), "SELECT v FROM ("+query+"\n) q")
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = rows.Close() }()
			var got string
			for rows.Next() {
				if err := rows.Scan(&got); err != nil {
					t.Fatal(err)
				}
			}
			if err := rows.Err(); err != nil {
				t.Fatal(err)
			}
			if got != secret {
				t.Fatalf("the server returned %q; this case proves nothing", got)
			}

			for _, a := range []*analyzer.Analyzer{analyzer.New(always), analyzer.New(always).WithDialect(d)} {
				if fp := a.Fingerprint(query); strings.Contains(fp, "topsecret") {
					t.Errorf("%s: fingerprint leaks the value: %q", a.Dialect(), fp)
				}
				if len(a.Analyze(query)) == 0 {
					t.Errorf("%s: a directive inside a value suppressed the query", a.Dialect())
				}
			}
		})
	}
}

func TestPostgres_ReturnedValueIsRedacted(t *testing.T) {
	db := connect(t, envPostgres, "pgx")
	testReturnedValueIsRedacted(t, db, analyzer.DialectPostgres, []string{
		`SELECT `,
		`SELECT E'\'' AS a, 'x\' AS b, `,
		"SELECT E'a'\n'b\\'' AS a, 'x\\' AS b, ",
		`SELECT /* /* */ it's */ `,
		"SELECT -- it's\r",
	})
}

func TestMySQL_ReturnedValueIsRedactedInCharset(t *testing.T) {
	for _, s := range mysqlServers {
		for charset, head := range map[string]string{
			"latin1": "SELECT --\xa0it's\n",
			"gbk":    "SELECT '\\'' AS a, '\xbf\\' AS b, ",
			"sjis":   "SELECT '\\'' AS a, '\xb1\x83\\' AS b, ",
		} {
			t.Run(s.name+"/"+charset, func(t *testing.T) {
				db := connectWith(t, s.env, "mysql", "charset="+charset)
				testReturnedValueIsRedacted(t, db, analyzer.DialectMySQL, []string{head})
			})
		}
	}
}

func TestMySQL_ReturnedValueIsRedacted(t *testing.T) {
	for _, s := range mysqlServers {
		t.Run(s.name, func(t *testing.T) {
			testReturnedValueIsRedacted(t, connect(t, s.env, "mysql"), analyzer.DialectMySQL, []string{
				`SELECT `,
				"SELECT # it's\n",
				"SELECT 5--'1' AS a, ",
				"SELECT 1 AS `it's`, ",
				`SELECT /*!50000 'a */ b' AS a, */ `,
			})
		})
	}
}
