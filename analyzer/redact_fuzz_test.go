package analyzer

import (
	"slices"
	"strings"
	"testing"
)

// FuzzRedact exercises the literal lexer's index arithmetic — the escape
// skip, the dollar-quote tag slice, and the two-pass span union — against
// arbitrary input. Redact runs on the caller's query path, so a panic here
// would take down the application it is meant to observe. The span
// postconditions are checked too: a malformed span list is what would let a
// literal slip through the walk in Redact.
func FuzzRedact(f *testing.F) {
	seeds := []string{
		``,
		`'`,
		`''`,
		`\`,
		`'\`,
		`'\'`,
		`$`,
		`$$`,
		`$$x`,
		`$tag$`,
		`"`,
		"`",
		`0x`,
		`0b`,
		`SELECT * FROM t WHERE a = 'x' AND b = 0xFF`,
		`SELECT $$a$$, $t$b$t$ FROM t WHERE c = $1`,
		`SELECT 'a\' /* ; */ AND b = 'c'`,
		`SELECT $$a -- b$$ AND c = 'd'`,
		`SELECT $t$a /* b$t$ AND c = 'd'`,
		`SELECT $$a'b$$ -- c`,
		`SELECT a -- $$ b`,
		`SELECT "id", ` + "`n`" + ` FROM t WHERE s = 'O''B'`,
		`SELECT "a\", E'x\'' , 'secret' FROM t`,
		`SELECT "a\", E'x\' secret' FROM t WHERE "z" = 1`,
		`SELECT "weird;col", "a""b" FROM t WHERE n = "sk_live_51Habc123"`,
	}
	for _, s := range seeds {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, sql string) {
		out := Redact(sql)
		_ = Fingerprint(sql)
		_ = IsMultiStatement(sql)

		// Redaction only ever shrinks or preserves: it replaces spans with a
		// single byte and copies everything else through.
		if len(out) > len(sql) {
			t.Fatalf("Redact grew the input: %d -> %d bytes", len(sql), len(out))
		}

		stripped := stripComments(sql)
		for _, d := range []Dialect{DialectUnknown, DialectPostgres, DialectMySQL} {
			redact, keep := redactSpans(stripped, d)
			checkSpans(t, d.String()+" redact", redact, len(stripped))
			checkSpans(t, d.String()+" keep", keep, len(stripped))
		}

		checkDialectsNarrowOnly(t, stripped)
	})
}

// checkDialectsNarrowOnly pins that MySQL redacts every byte the unknown
// dialect does, and that Postgres differs from it only in "..." names, which
// end at the first undoubled quote under either backslash reading. Digits are
// skipped: outside a span Redact's walk decides them.
func checkDialectsNarrowOnly(t *testing.T, s string) {
	t.Helper()
	n := len(s)
	unknown, _ := redactSpans(s, DialectUnknown)
	u := spanMask(unknown, n)
	my, _ := redactSpans(s, DialectMySQL)
	m := spanMask(my, n)
	for i := range n {
		if u[i] && !m[i] && !isDigit(s[i]) {
			t.Fatalf("mysql keeps byte %d of %q, which the unknown dialect redacts", i, s)
		}
	}

	pg, _ := redactSpans(s, DialectPostgres)
	if !strings.Contains(s, `"`) && !slices.Equal(pg, unknown) {
		t.Fatalf("postgres redacts %v of %q, unknown %v", pg, s, unknown)
	}
	for _, backslash := range []bool{false, true} {
		_, keep := literalSpans(s, backslash, DialectPostgres)
		for _, sp := range keep {
			if s[sp.lo] == '"' && strings.Contains(strings.ReplaceAll(s[sp.lo+1:sp.hi-1], `""`, ""), `"`) {
				t.Fatalf("postgres name %q in %q runs past its closing quote", s[sp.lo:sp.hi], s)
			}
		}
	}
}

// spanMask marks the bytes spans cover.
func spanMask(spans []span, n int) []bool {
	m := make([]bool, n)
	for _, s := range spans {
		for i := s.lo; i < s.hi; i++ {
			m[i] = true
		}
	}
	return m
}

func checkSpans(t *testing.T, name string, spans []span, n int) {
	t.Helper()
	prev := 0
	for i, s := range spans {
		switch {
		case s.lo < 0 || s.hi > n:
			t.Fatalf("%s span %d out of bounds: %+v (len %d)", name, i, s, n)
		case s.lo >= s.hi:
			t.Fatalf("%s span %d is empty or inverted: %+v", name, i, s)
		case s.lo < prev:
			t.Fatalf("%s span %d overlaps or is unsorted: %+v after hi=%d", name, i, s, prev)
		}
		prev = s.hi
	}
}

// FuzzIsMultiStatement checks the fail-closed side of the lexer, the one that
// keeps a smuggled statement away from the EXPLAIN transaction. With no byte
// that can open a literal or a comment, a ";" followed by more text is a
// separator by any reading, so IsMultiStatement must report it.
func FuzzIsMultiStatement(f *testing.F) {
	for _, s := range []string{
		``,
		`;`,
		`SELECT 1;`,
		`SELECT 1; DROP TABLE t`,
		`SELECT $$a; b$$`,
		`SELECT 'a;' ; DROP TABLE t`,
		`SELECT $$'$$; DROP TABLE t`,
		`UPDATE t AS $$ SET id = 1; DROP TABLE t`,
		"SELECT `a;b`",
	} {
		f.Add(s)
	}
	for _, c := range stackedByReading {
		f.Add(c.sql)
	}

	f.Fuzz(func(t *testing.T, sql string) {
		got := IsMultiStatement(sql)
		if strings.ContainsAny(sql, "'\"`$-/#*") {
			return
		}
		_, rest, found := strings.Cut(sql, ";")
		if want := found && strings.Trim(rest, sqlSpace) != ""; got != want {
			t.Fatalf("IsMultiStatement(%q) = %v, want %v", sql, got, want)
		}
	})
}
