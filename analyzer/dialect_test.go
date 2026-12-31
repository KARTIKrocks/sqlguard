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

// Only Postgres has E strings, so their backslashes escape with the dialect
// unknown too. No other Postgres string has escapes.
func TestAnalyzeReadsPostgresEStrings(t *testing.T) {
	const upd = "update-without-where"
	for sql, want := range map[string]bool{
		`UPDATE t SET n = E'O\'Brien' WHERE id = 1`:           false,
		`UPDATE t SET n = e'O\'Brien' WHERE id = 1`:           false,
		`UPDATE t SET n = E'it\'s where'`:                     true,
		`UPDATE t SET n = E'a\' -- b' WHERE id = 1`:           false,
		"UPDATE t SET n = E'a'\n'b\\'c' WHERE id = 1":         false,
		"UPDATE t SET n = E'a' -- it's\n'b\\'c' WHERE id = 1": false,
		`UPDATE t SET n = E'a\\' WHERE id = 1`:                false,
		`UPDATE t SET n = E'\'', m = 'C:\' WHERE id = 1`:      false,
		`UPDATE t SET n = 'C:\' WHERE id = 1`:                 false,
		`UPDATE t SET n = nameE'x\' WHERE id = 1`:             false,
		`UPDATE t SET n = $e$E'$e$ WHERE id = 1`:              false,
		`UPDATE t SET n = E'unterminated\' WHERE id = 1`:      true,
	} {
		for _, d := range []Dialect{DialectUnknown, DialectPostgres} {
			if got := filterByRule(Default().WithDialect(d).Analyze(sql), upd) > 0; got != want {
				t.Errorf("%s: %s reported = %v on %q, want %v", d, upd, got, sql, want)
			}
		}
	}
}

// Neither a comment between the parts of an E string nor its prefix is SQL.
func TestAnalyzeEStringIsOneValue(t *testing.T) {
	for _, q := range []string{
		"UPDATE t SET n = E'a' -- was LIKE '%old%'\n'b' WHERE id = 1",
		`UPDATE t SET a = 1 WHERE length(E'a\'b') > 2`,
		`UPDATE t SET a = 1 WHERE length(E'ab') > 2`,
	} {
		for _, d := range []Dialect{DialectUnknown, DialectPostgres} {
			if got := Default().WithDialect(d).Analyze(q); len(got) != 0 {
				t.Errorf("%s: %q reported %v, want nothing", d, q, got[0].RuleName)
			}
		}
	}
	q := "SELECT a FROM t WHERE lower(name) = E'x' LIMIT 1"
	if filterByRule(Default().Analyze(q), "non-sargable-predicate") != 1 {
		t.Errorf("non-sargable-predicate not reported on %q", q)
	}
}

// A LIKE inside a value or a quoted name is not a predicate.
func TestAnalyzeIgnoresLikeInsideQuotes(t *testing.T) {
	for sql, want := range map[string]int{
		`SELECT E'a\' -- LIKE "%foo%"'`:                              0,
		`SELECT a FROM t WHERE n = 'x LIKE "%foo%"' LIMIT 1`:         0,
		`SELECT a FROM t WHERE n = 'x LIKE ''%foo%''' LIMIT 1`:       0,
		`SELECT a FROM t WHERE n = $$x LIKE '%foo%'$$ LIMIT 1`:       0,
		"SELECT `x LIKE '%foo%'` FROM t LIMIT 1":                     0,
		`SELECT a FROM t WHERE n = 'LIKE' AND m LIKE '%foo' LIMIT 1`: 1,
		`SELECT a FROM t WHERE n = E'\'' AND m ILIKE '%foo' LIMIT 1`: 1,
	} {
		for _, d := range []Dialect{DialectUnknown, DialectPostgres, DialectMySQL} {
			if got := filterByRule(Default().WithDialect(d).Analyze(sql), "leading-wildcard"); got != want {
				t.Errorf("%s: leading-wildcard reported %d times on %q, want %d", d, got, sql, want)
			}
		}
	}
	// With no dialect set, a quote read wrongly must not hide a real LIKE.
	for _, sql := range []string{
		`SELECT a FROM t WHERE n = 'O\'Brien' AND m LIKE '%foo' LIMIT 1`,
		`SELECT a FROM t WHERE n = 'O\'B' AND m LIKE '%foo' AND k = 'P\'Q' LIMIT 1`,
		`SELECT a FROM t WHERE n = 'C:\' AND m LIKE '%foo' LIMIT 1`,
		`SELECT [it's] FROM t WHERE m LIKE '%foo' LIMIT 1`,
		`SELECT [it's] FROM t WHERE m LIKE '%foo' ORDER BY [it's] LIMIT 1`,
		"SELECT a FROM t # it's\nWHERE m LIKE '%foo' LIMIT 1",
		"SELECT a FROM t # it's\nWHERE m LIKE '%foo' # it's\nLIMIT 1",
	} {
		if filterByRule(Default().Analyze(sql), "leading-wildcard") != 1 {
			t.Errorf("leading-wildcard not reported on %q", sql)
		}
	}
	// The term length must come from the predicate, not from the value.
	st, _ := NewFallbackParser().Parse(`SELECT a FROM t WHERE n = 'LIKE "%longterm"' AND m LIKE '%ab'`)
	if st.LeadingWildcardTermLen != 2 {
		t.Errorf("LeadingWildcardTermLen = %d, want 2", st.LeadingWildcardTermLen)
	}
	// A query cut off inside the pattern has no known term length.
	st, _ = NewFallbackParser().Parse(`SELECT a FROM t WHERE m LIKE '%ab`)
	if !st.LeadingWildcardLike || st.LeadingWildcardTermLen != 0 {
		t.Errorf("cut-off pattern: found %v, length %d, want true, 0", st.LeadingWildcardLike, st.LeadingWildcardTermLen)
	}
}

// Postgres nests block comments and ends a line comment at a carriage return.
func TestAnalyzeReadsPostgresComments(t *testing.T) {
	a := Default().WithDialect(DialectPostgres)
	for sql, want := range map[string]int{
		"UPDATE t SET a = 1 /* /* x */ it's */ WHERE id = 1": 0,
		"UPDATE t SET a = 1 /* /* x */ where */":             1,
		"UPDATE t SET a = 1 -- note\rWHERE id = 1":           0,
		"UPDATE t SET a = 1 /* where":                        1,
	} {
		if got := filterByRule(a.Analyze(sql), "update-without-where"); got != want {
			t.Errorf("update-without-where reported %d times on %q, want %d", got, sql, want)
		}
	}
}

// A Postgres "#" is an operator, so what follows it is still SQL.
func TestAnalyzeKeepsPostgresHashOperator(t *testing.T) {
	q := "UPDATE t SET a = b #> '{x}' WHERE id = 1"
	if n := filterByRule(Default().WithDialect(DialectPostgres).Analyze(q), "update-without-where"); n != 0 {
		t.Errorf("update-without-where reported on %q", q)
	}
}
