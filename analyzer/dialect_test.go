package analyzer

import (
	"errors"
	"testing"
)

func TestParseDialect(t *testing.T) {
	for _, c := range []struct {
		in   string
		want Dialect
		ok   bool
	}{
		{"postgres", DialectPostgres, true},
		{" PostgreSQL ", DialectPostgres, true},
		{"pgx", DialectPostgres, true},
		{"pgx/v5", DialectPostgres, true},
		{"mysql", DialectMySQL, true},
		{"MariaDB", DialectMySQL, true},
		{"sqlite3", DialectUnknown, false},
		{"unknown", DialectUnknown, false},
		{"", DialectUnknown, false},
	} {
		got, ok := ParseDialect(c.in)
		if got != c.want || ok != c.ok {
			t.Errorf("ParseDialect(%q) = %v, %v; want %v, %v", c.in, got, ok, c.want, c.ok)
		}
	}
	for _, d := range []Dialect{DialectPostgres, DialectMySQL} {
		if got, _ := ParseDialect(d.String()); got != d {
			t.Errorf("ParseDialect(%v.String()) = %v", d, got)
		}
	}
}

type pgOnlyParser struct{ FallbackParser }

func (*pgOnlyParser) Dialect() Dialect { return DialectPostgres }

// TestAnalyzerDialect pins how the dialect is set: a single-dialect parser
// fills it only while it is unknown, and WithDialect always replaces it.
func TestAnalyzerDialect(t *testing.T) {
	if d := Default().Dialect(); d != DialectUnknown {
		t.Errorf("Default dialect = %v, want unknown", d)
	}
	if d := DefaultWithProfile(Profile{Dialect: DialectMySQL}).Dialect(); d != DialectMySQL {
		t.Errorf("profile dialect = %v, want mysql", d)
	}
	if d := Default().WithParser(&pgOnlyParser{}).Dialect(); d != DialectPostgres {
		t.Errorf("parser dialect = %v, want postgres", d)
	}
	if d := Default().WithDialect(DialectMySQL).WithParser(&pgOnlyParser{}).Dialect(); d != DialectMySQL {
		t.Errorf("parser overrode a set dialect: %v", d)
	}
	if d := Default().WithParser(&pgOnlyParser{}).WithDialect(DialectMySQL).Dialect(); d != DialectMySQL {
		t.Errorf("WithDialect did not replace: %v", d)
	}
	if d := Default().WithParser(&pgOnlyParser{}).WithParser(nil).Dialect(); d != DialectUnknown {
		t.Errorf("parser dialect outlived its parser: %v", d)
	}
	if d := DefaultWithProfile(Profile{Dialect: DialectMySQL}).WithParser(&pgOnlyParser{}).Dialect(); d != DialectMySQL {
		t.Errorf("parser overrode the profile dialect: %v", d)
	}
}

type failingParser struct{}

func (failingParser) Parse(string) (*Statement, error) { return nil, errors.New("no parse") }

// The fallback parser reads comments and strings as MySQL does once it knows
// the dialect. With it unknown, "#" stays the operator it is in Postgres.
func TestAnalyzeReadsMySQLCommentsAndStrings(t *testing.T) {
	const upd, del = "update-without-where", "delete-without-where"
	tests := []struct {
		name, sql, rule string
		mysql, unknown  bool // whether rule is reported
	}{
		{"where in a hash comment", "DELETE FROM t # where is the filter?", del, true, false},
		{"statement after a hash comment", "# cleanup\nDELETE FROM t", del, true, false},
		{"where after a hash comment", "UPDATE t SET n = 1 # it's\nWHERE id = 1", upd, false, true},
		{"limit in a hash comment", "SELECT a FROM t # limit 10", "select-without-limit", true, false},
		{"like in a hash comment", "SELECT a FROM t WHERE b = 1 # LIKE '%abc'", "leading-wildcard", false, true},
		{"hash in a string", "UPDATE t SET n = '#1' WHERE id = 1", upd, false, false},
		{"hash in a backtick name", "UPDATE t SET `a#b` = 1 WHERE id = 1", upd, false, false},
		{"escaped quote", `UPDATE t SET n = 'O\'Brien' WHERE id = 1`, upd, false, true},
		{"escaped double quote", `UPDATE t SET n = "O\"Brien" WHERE id = 1`, upd, false, true},
		{"hash after an escaped quote", `UPDATE t SET n = 'it\'s #1' WHERE id = 1`, upd, false, true},
		{"where in a string after an escaped quote", `UPDATE t SET n = 'it\'s where'`, upd, true, false},
		{"double minus without a space", "UPDATE t SET n = 5--1 WHERE id = 1", upd, false, true},
		{"double dash comment", "DELETE FROM t -- where", del, true, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for d, want := range map[Dialect]bool{DialectMySQL: tt.mysql, DialectUnknown: tt.unknown} {
				for name, a := range map[string]*Analyzer{
					"WithDialect": Default().WithDialect(d),
					"profile":     DefaultWithProfile(Profile{Dialect: d}),
					"parser":      Default().WithParser(NewFallbackParser().WithDialect(d)),
					"degraded":    Default().WithDialect(d).WithParser(failingParser{}),
				} {
					if got := filterByRule(a.Analyze(tt.sql), tt.rule) > 0; got != want {
						t.Errorf("%s via %s: %s reported = %v, want %v", d, name, tt.rule, got, want)
					}
				}
			}
		})
	}
}

// A Postgres "#" is an operator, so what follows it is still SQL.
func TestAnalyzeKeepsPostgresHashOperator(t *testing.T) {
	q := "UPDATE t SET a = b #> '{x}' WHERE id = 1"
	if n := filterByRule(Default().WithDialect(DialectPostgres).Analyze(q), "update-without-where"); n != 0 {
		t.Errorf("update-without-where reported on %q", q)
	}
}
