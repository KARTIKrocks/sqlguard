package analyzer

import (
	"slices"
	"testing"
)

// Each query is two statements to at least one server, by the reading named.
// Dropping that reading is an EXPLAIN bypass.
var stackedByReading = []struct {
	name string
	sql  string
	// sees lists the readings that find the separator.
	sees []string
}{
	{"MySQL backslash escape", `SELECT '\''; DROP TABLE t`,
		[]string{"postgres-nonstandard", "mysql", "mysql-dollar", "mysql-ansi", "mysql-ansi-dollar"}},
	{"MySQL backslash escape in a double-quoted string", `SELECT "\""; DROP TABLE t`,
		[]string{"mysql", "mysql-dollar"}},
	{"ANSI_QUOTES name ending in a backslash", `SELECT 1 AS "a\", '\''; DROP TABLE t`,
		[]string{"postgres-nonstandard", "mysql-ansi", "mysql-ansi-dollar"}},
	{"backslash closing a standard string", `SELECT 'a\'; DROP TABLE t; --'`,
		[]string{"postgres", "mysql-nobackslash", "mysql-nobackslash-dollar", "sqlite"}},
	{"Postgres E string beside a standard one", `SELECT 'a\', E'\'', 'b\'; DROP TABLE t`,
		[]string{"postgres"}},
	{"continued E string", "SELECT E'a' -- c\n 'b\\'', 'c\\'; DROP TABLE t",
		[]string{"postgres"}},
	{"quote in a backtick name", "SELECT 1 AS `it's`; DROP TABLE t",
		[]string{"mysql", "mysql-dollar", "mysql-ansi", "mysql-ansi-dollar", "mysql-nobackslash", "mysql-nobackslash-dollar", "sqlite"}},
	{"double dash without a space", `SELECT 1--1; DROP TABLE t`,
		[]string{"mysql", "mysql-dollar", "mysql-ansi", "mysql-ansi-dollar", "mysql-nobackslash", "mysql-nobackslash-dollar"}},
	{"quote in a hash comment", "SELECT 1 # it's\n; DROP TABLE t",
		[]string{"mysql", "mysql-dollar", "mysql-ansi", "mysql-ansi-dollar", "mysql-nobackslash", "mysql-nobackslash-dollar"}},
	{"executable comment", `SELECT 1 /*!; DROP TABLE t */`,
		[]string{"mysql", "mysql-dollar", "mysql-ansi", "mysql-ansi-dollar", "mysql-nobackslash", "mysql-nobackslash-dollar"}},
	{"MariaDB executable comment", `SELECT 1 /*M!; DROP TABLE t */`,
		[]string{"mysql", "mysql-dollar", "mysql-ansi", "mysql-ansi-dollar", "mysql-nobackslash", "mysql-nobackslash-dollar"}},
	{"quote in a skipped executable comment", `SELECT 1 /*!99999 ' */; DROP TABLE t`,
		[]string{"postgres", "postgres-nonstandard", "mysql", "mysql-dollar", "mysql-ansi", "mysql-ansi-dollar", "mysql-nobackslash", "mysql-nobackslash-dollar", "sqlite"}},
	{"nested block comment", `SELECT 1 /* /* */ ' */; DROP TABLE t`,
		[]string{"postgres", "postgres-nonstandard"}},
	{"block comment that does not nest", `SELECT 1 /* /* */; DROP TABLE t`,
		[]string{"mysql", "mysql-dollar", "mysql-ansi", "mysql-ansi-dollar", "mysql-nobackslash", "mysql-nobackslash-dollar", "sqlite"}},
	{"SQLite comment ending at a tight double dash", "SELECT /* /* */ a, --isn't\n'x'; DROP TABLE t",
		[]string{"sqlite"}},
	{"quote in a SQLite bracketed name", "SELECT 1 AS [it's]; DROP TABLE t",
		[]string{"sqlite"}},
	{"line comment ended by a carriage return", "SELECT 1 -- c\r; DROP TABLE t",
		[]string{"postgres", "postgres-nonstandard"}},
	{"quote in a dollar body", `SELECT $$'$$; DROP TABLE t`,
		[]string{"postgres", "postgres-nonstandard", "mysql-dollar", "mysql-ansi-dollar", "mysql-nobackslash-dollar"}},
	{"dollar signs as a name", `UPDATE t AS $$ SET id = 1; DROP TABLE t`,
		[]string{"mysql", "mysql-ansi", "mysql-nobackslash", "sqlite"}},
	{"backslash inside a GBK character", "SELECT '\\'', '\xbf\\'; DROP TABLE t",
		[]string{"postgres", "postgres-nonstandard", "mysql", "mysql-dollar", "mysql-ansi", "mysql-ansi-dollar", "mysql-nobackslash", "mysql-nobackslash-dollar", "sqlite"}},
	{"backslash inside a GBK character in an E string", "SELECT E'\xbf\\'; DROP TABLE t",
		[]string{"postgres", "postgres-nonstandard", "mysql", "mysql-dollar", "mysql-ansi", "mysql-ansi-dollar", "mysql-nobackslash", "mysql-nobackslash-dollar", "sqlite"}},
	{"dollar tag holding a GBK character", "SELECT $\x83@$'$\x83@$; DROP TABLE t",
		[]string{"postgres", "postgres-nonstandard", "mysql", "mysql-dollar", "mysql-ansi", "mysql-ansi-dollar", "mysql-nobackslash", "mysql-nobackslash-dollar", "sqlite"}},
	{"backtick inside a GBK character", "SELECT 1 AS `\xbf``; DROP TABLE t",
		[]string{"postgres", "postgres-nonstandard", "mysql", "mysql-dollar", "mysql-ansi", "mysql-ansi-dollar", "mysql-nobackslash", "mysql-nobackslash-dollar", "sqlite"}},
	{"GBK character ending a name before dollar signs", "SELECT 1 AS \x83@$$; DROP TABLE t",
		[]string{"postgres", "postgres-nonstandard", "mysql", "mysql-dollar", "mysql-ansi", "mysql-ansi-dollar", "mysql-nobackslash", "mysql-nobackslash-dollar", "sqlite"}},
	{"two Shift JIS codes for one character in a dollar tag", "SELECT $\x87\x90$'$\x81\xe0$; DROP TABLE t",
		[]string{"postgres", "postgres-nonstandard", "mysql", "mysql-dollar", "mysql-ansi", "mysql-ansi-dollar", "mysql-nobackslash", "mysql-nobackslash-dollar", "sqlite"}},
	{"latin1 space opening a comment", "SELECT 1 --\xa0'\n; DROP TABLE t",
		[]string{"postgres", "postgres-nonstandard", "mysql", "mysql-dollar", "mysql-ansi", "mysql-ansi-dollar", "mysql-nobackslash", "mysql-nobackslash-dollar", "sqlite"}},
	{"dollar signs ending a name", `SELECT $$'$$ AS a$$b$; DROP TABLE t`,
		[]string{"postgres", "postgres-nonstandard", "mysql-dollar", "mysql-ansi-dollar", "mysql-nobackslash-dollar"}},
}

func TestIsMultiStatementNeedsEveryReading(t *testing.T) {
	needed := map[string]bool{}
	for _, c := range stackedByReading {
		t.Run(c.name, func(t *testing.T) {
			var sees []string
			for _, r := range serverReadings {
				if r.separates(c.sql) {
					sees = append(sees, r.name)
				}
			}
			if !slices.Equal(sees, c.sees) {
				t.Errorf("separator seen by %v, want %v", sees, c.sees)
			}
			if !IsMultiStatement(c.sql) {
				t.Error("IsMultiStatement must refuse this input")
			}
			// A known dialect drops the other dialect's readings, none of its own.
			for _, r := range serverReadings {
				for _, d := range []Dialect{DialectPostgres, DialectMySQL} {
					if r.serves(d) && slices.Contains(c.sees, r.name) && !New().WithDialect(d).IsMultiStatement(c.sql) {
						t.Errorf("%s must refuse this input: the %s reading sees a separator", d, r.name)
					}
				}
			}
		})
		for _, name := range c.sees {
			needed[name] = true
		}
	}
	for _, r := range serverReadings {
		if !needed[r.name] {
			t.Errorf("no case exercises the %s reading", r.name)
		}
	}
}

// Ordinary single statements every reading agrees on must still be accepted.
func TestIsMultiStatementAcceptsOneStatement(t *testing.T) {
	for _, sql := range []string{
		`SELECT 'it''s; fine'`,
		`SELECT E'a;b'`,
		`SELECT "a;b"`,
		`SELECT 'C:\dir;x'`,
		"SELECT 1 -- it's; a note\n",
		"SELECT 1 /* it's; a note */ FROM t",
		"SELECT /*+ INDEX(t idx) */ a FROM t WHERE s = 'x;y'",
		`SELECT data #>> '{a,b}' FROM t WHERE s = 'x;y'`,
		`SELECT data->'a' FROM t WHERE id = $1;`,
		"SELECT /*!40001 SQL_NO_CACHE */ a FROM t;",
		"SELECT 1; -- trailing note",
		"SELECT 1; /* trailing note */ ",
		"SELECT a - -1 FROM t WHERE s = 'x;y'",
		"SELECT 'café; 50€' AS `déjà vu`",
	} {
		if IsMultiStatement(sql) {
			t.Errorf("IsMultiStatement(%q) = true, want false", sql)
		}
	}
}

// A Dialect that is none of the constants must hedge like DialectUnknown.
func TestInvalidDialectHedges(t *testing.T) {
	a := New().WithDialect(DialectMySQL + 1)
	if !a.IsMultiStatement(`SELECT '\''; DROP TABLE t`) {
		t.Error("IsMultiStatement missed a separator only MySQL sees")
	}
	if got := a.Fingerprint("SELECT 1 AS `it's`, 'topsecret'"); contains(got, "topsecret") {
		t.Errorf("Fingerprint leaks a value only MySQL sees: %q", got)
	}
}

// One statement to every server of its dialect, several to the other one.
func TestIsMultiStatementFollowsTheDialect(t *testing.T) {
	for _, c := range []struct {
		dialect Dialect
		sql     string
	}{
		{DialectPostgres, "SELECT 1; --done"},
		{DialectPostgres, "SELECT a FROM t --todo; fix\nWHERE id = 1"},
		{DialectPostgres, "SELECT 1 /* /* */ ; */"},
		{DialectPostgres, "SELECT $$a;b$$"},
		{DialectPostgres, "SELECT '50€$; x'"},
		{DialectMySQL, "SELECT 1; # done"},
		{DialectMySQL, "SELECT a AS `x; y`"},
	} {
		if New().WithDialect(c.dialect).IsMultiStatement(c.sql) {
			t.Errorf("%s: IsMultiStatement(%q) = true, want false", c.dialect, c.sql)
		}
		if !IsMultiStatement(c.sql) {
			t.Errorf("unknown dialect: IsMultiStatement(%q) = false, want true", c.sql)
		}
	}
}
