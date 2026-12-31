//go:build integration

package integration

import (
	"database/sql"
	"strings"
	"testing"
)

const smuggled = "; CREATE TABLE sqlguard_smuggled (id int)"

// These connections accept several statements in one query, which these drivers
// refuse by default, so only explain's own check stops the second one. Each
// query is first run raw to prove the server does see two statements.
func testSeparatorRefused(t *testing.T, db *sql.DB, dialect string, heads []string) {
	t.Helper()
	const drop = `DROP TABLE IF EXISTS sqlguard_smuggled`
	exec(t, db, drop)
	t.Cleanup(func() { exec(t, db, drop) })
	p := analyzerFor(t, db, dialect)

	created := func() bool {
		var n int
		err := db.QueryRowContext(testCtx(t),
			`SELECT count(*) FROM information_schema.tables WHERE table_name = 'sqlguard_smuggled'`).Scan(&n)
		if err != nil {
			t.Fatal(err)
		}
		return n > 0
	}

	for _, head := range heads {
		t.Run(head, func(t *testing.T) {
			query := head + smuggled
			exec(t, db, query)
			if !created() {
				t.Fatal("the server ran no second statement; this case proves nothing")
			}
			exec(t, db, drop)

			_, err := p.Analyze(testCtx(t), query)
			if err == nil || !strings.Contains(err.Error(), "multi-statement") {
				t.Errorf("Analyze error = %v, want a multi-statement refusal", err)
			}
			if created() {
				t.Error("explain ran the smuggled statement")
			}
		})
	}
}

func TestPostgres_SmuggledStatementRefused(t *testing.T) {
	db := connectWith(t, envPostgres, "pgx", "default_query_exec_mode=simple_protocol")
	testSeparatorRefused(t, db, "postgres", []string{
		`SELECT 1`,
		`SELECT E'\''`,
		"SELECT E'a'\n'b\\''",
		`SELECT $$'$$`,
		"SELECT 1 -- it's\r",
		`SELECT 1 /* /* */ ' */`,
	})
}

func TestMySQL_SmuggledStatementRefused(t *testing.T) {
	for _, s := range mysqlServers {
		t.Run(s.name, func(t *testing.T) {
			db := connectWith(t, s.env, "mysql", "multiStatements=true")
			testSeparatorRefused(t, db, "mysql", []string{
				`SELECT 1`,
				`SELECT '\''`,
				`SELECT "\""`,
				"SELECT 1 AS `it's`",
				`SELECT 1--1`,
				"SELECT 1 # it's\n",
				`SELECT 1 /*!99999 ' */`,
			})
		})
	}
}

// In some character sets a backslash or backtick is the second half of a
// character, or a high byte is a space, so the same bytes read differently.
func TestPostgres_SmuggledStatementRefusedInCharset(t *testing.T) {
	// pgx sends an Exec without arguments by the simple protocol, which is
	// enough to show the server sees two statements. It refuses to run a query
	// that way in this encoding, but other drivers do not.
	db := connectWith(t, envPostgres, "pgx", "client_encoding=GBK")
	testSeparatorRefused(t, db, "postgres", []string{
		"SELECT E'\xbf\\'",
		"SELECT $\x83@$'$\x83@$",
		"SELECT 1 AS \x83@$$",
	})
}

func TestMySQL_SmuggledStatementRefusedInCharset(t *testing.T) {
	heads := map[string][]string{
		"gbk":    {"SELECT '\\'', '\xbf\\'", "SELECT 1 AS `\xbf``"},
		"latin1": {"SELECT 1 --\xa0'\n"},
	}
	for _, s := range mysqlServers {
		for charset, heads := range heads {
			t.Run(s.name+"/"+charset, func(t *testing.T) {
				db := connectWith(t, s.env, "mysql", "multiStatements=true&charset="+charset)
				testSeparatorRefused(t, db, "mysql", heads)
			})
		}
	}
}
