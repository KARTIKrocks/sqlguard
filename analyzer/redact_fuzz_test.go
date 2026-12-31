package analyzer

import (
	"strings"
	"testing"
)

// FuzzRedact exercises the literal lexer's index arithmetic — the escape
// skip, the dollar-quote tag slice, and the marks of each reading — against
// arbitrary input. Redact runs on the caller's query path, so a panic here
// would take down the application it is meant to observe.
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
		`SELECT E'\'', 'x\', 'secret'`,
		"SELECT a # it's\nFROM t WHERE c = 'secret'",
		`SELECT a /* /* */ it's */, 'secret'`,
		"SELECT a -- it's\r, 'secret'",
		`SELECT /*!50000 'a */ b' */ 'secret'`,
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

		for _, d := range []Dialect{DialectUnknown, DialectPostgres, DialectMySQL} {
			checkEveryReadingMarked(t, sql, d)
		}
	})
}

// checkEveryReadingMarked pins that markSQL, which skips readings it takes to
// be equivalent, still marks all that each full reading does.
func checkEveryReadingMarked(t *testing.T, sql string, d Dialect) {
	t.Helper()
	got := markSQL(sql, d)
	for _, r := range serverReadings {
		if !r.serves(d) {
			continue
		}
		for _, c := range []commentReading{commentPlain, commentSkipped, commentRun} {
			if c != commentPlain && !r.mysql {
				continue
			}
			want := make([]byte, len(sql))
			r.mark(sql, want, d, c)
			for i := range want {
				// Two parts of a continued E string may be marked apart.
				if want[i]&^got[i] != 0 && !isSQLSpace(sql[i]) {
					t.Fatalf("%s: byte %d of %q is marked %b, but %s reads it as %b", d, i, sql, got[i], r.name, want[i])
				}
			}
		}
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
