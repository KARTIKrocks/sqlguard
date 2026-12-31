package analyzer

import (
	"math"
	"strings"
)

// IsMultiStatement reports whether sql contains more than one SQL statement,
// i.e. a ";" separator followed by anything but whitespace and comments.
//
// It is what keeps a smuggled statement out of sqlguard's EXPLAIN, so it must
// never miss a separator. Servers disagree about where a string or a comment
// ends, and reading either too long hides the ";" after it, so the text is
// scanned once for each way a supported server can read it (serverReadings)
// and one reading that finds a separator is enough. The cost is that a single
// statement with a ";" near ambiguous quoting, such as inside a dollar-quoted
// body, is refused; over-rejection is the affordable error here.
func IsMultiStatement(sql string) bool {
	return isMultiStatement(sql, DialectUnknown)
}

// IsMultiStatement is the package IsMultiStatement read in a's dialect, so a
// query is not refused for how a server of the other dialect would read it.
func (a *Analyzer) IsMultiStatement(sql string) bool {
	return isMultiStatement(sql, a.dialect)
}

func isMultiStatement(sql string, d Dialect) bool {
	if strings.IndexByte(sql, ';') < 0 {
		return false
	}
	for _, r := range serverReadings {
		if r.serves(d) && r.separates(sql) {
			return true
		}
	}
	return false
}

// serverReading is one server's lexical rules, as far as they decide whether
// a ";" is a separator.
type serverReading struct {
	name string
	// mysql selects MySQL and MariaDB's rules over Postgres': backtick names,
	// "#" comments, "--" only before a space, no E strings, block comments
	// that do not nest, and executable comments.
	mysql bool
	// sqlite selects SQLite's rules, which are Postgres' without E strings,
	// nested comments or a carriage return ending a line, plus `name` and [name].
	// It has no Dialect of its own.
	sqlite bool
	// dollar reads $tag$...$tag$ as a string. MySQL gained it in 8.0.
	dollar bool
	// escapeSingle and escapeDouble honor backslashes in '...' and "...".
	escapeSingle, escapeDouble bool
}

var serverReadings = []serverReading{
	{name: "postgres", dollar: true},
	// standard_conforming_strings = off
	{name: "postgres-nonstandard", dollar: true, escapeSingle: true},
	{name: "mysql", mysql: true, escapeSingle: true, escapeDouble: true},
	{name: "mysql-dollar", mysql: true, dollar: true, escapeSingle: true, escapeDouble: true},
	// sql_mode ANSI_QUOTES: "..." is a name, without escapes
	{name: "mysql-ansi", mysql: true, escapeSingle: true},
	{name: "mysql-ansi-dollar", mysql: true, dollar: true, escapeSingle: true},
	// sql_mode NO_BACKSLASH_ESCAPES
	{name: "mysql-nobackslash", mysql: true},
	{name: "mysql-nobackslash-dollar", mysql: true, dollar: true},
	{name: "sqlite", sqlite: true},
}

// serves reports whether a server of dialect d can read a query as r does.
func (r serverReading) serves(d Dialect) bool {
	switch d {
	case DialectPostgres:
		return r.postgres()
	case DialectMySQL:
		return r.mysql
	default:
		return true
	}
}

func (r serverReading) postgres() bool { return !r.mysql && !r.sqlite }

// separates reports whether, under r, s holds a ";" followed by more SQL.
func (r serverReading) separates(s string) bool {
	if r.charsetDependent(s) {
		return separatorAfter(s, 0)
	}
	separated := false
	for i := 0; i < len(s); {
		if j := r.skipBlank(s, i); j > i {
			i = j
			continue
		}
		if r.mysql && isExecutableComment(s, i) {
			// Whether the body is SQL depends on the server's version, so
			// nothing after this point can be read for certain.
			return separated || separatorAfter(s, i)
		}
		if separated {
			return true
		}
		if s[i] == ';' {
			separated = true
			i++
			continue
		}
		i = r.skipToken(s, i)
	}
	return false
}

// charsetDependent reports whether the server's reading of s depends on the
// connection's character set. In GBK, Big5 or Shift JIS a byte from 0x40 up,
// such as a backslash, can be the second half of a character. MySQL also lexes
// high bytes by character set: 0xA0 is a space in latin1, so it can open a
// "--" comment or end the name before a "$".
func (r serverReading) charsetDependent(s string) bool {
	for i := range len(s) {
		rest := s[i+1:]
		switch {
		case s[i] >= 0x80 && rest != "":
			if canEndCharacter(rest[0]) || r.mysql && rest[0] == '$' {
				return true
			}
		case s[i] == '-' && r.mysql:
			if len(rest) > 1 && rest[0] == '-' && rest[1] >= 0x80 {
				return true
			}
		case s[i] == '$' && highDollarTag(rest):
			return true
		}
	}
	return false
}

// canEndCharacter reports whether c is punctuation that can be the second half
// of a character. A letter can too, but is part of a name either way.
func canEndCharacter(c byte) bool {
	return c >= 0x40 && c < 0x7f && !isIdentByte(c)
}

// highDollarTag reports whether s starts with a dollar-quote tag and its
// closing "$", with a high byte in the tag. Two byte sequences can encode the
// same character, so tags that differ here can match on the server.
func highDollarTag(s string) bool {
	high := false
	for i := range len(s) {
		if s[i] == '$' {
			return high
		}
		if !isIdentByte(s[i]) {
			return false
		}
		high = high || s[i] >= 0x80
	}
	return false
}

// separatorAfter reports whether any ";" from i on, quoted or not, is followed
// by more than whitespace.
func separatorAfter(s string, i int) bool {
	_, rest, found := strings.Cut(s[i:], ";")
	return found && strings.Trim(rest, sqlSpace) != ""
}

const sqlSpace = " \t\n\r\f\v"

func isSQLSpace(c byte) bool { return strings.IndexByte(sqlSpace, c) >= 0 }

// skipBlank returns the index past the whitespace byte or comment at s[i], or
// i if there is none.
func (r serverReading) skipBlank(s string, i int) int {
	switch {
	case isSQLSpace(s[i]):
		return i + 1
	case r.opensLineComment(s, i):
		return r.skipLine(s, i)
	case strings.HasPrefix(s[i:], "/*") && (!r.mysql || !isExecutableComment(s, i)):
		j, _ := skipNestedComment(s, i, r.commentDepth())
		return j
	}
	return i
}

// commentDepth returns how many levels deep block comments nest.
func (r serverReading) commentDepth() int {
	if r.postgres() {
		return math.MaxInt
	}
	return 1
}

func (r serverReading) opensLineComment(s string, i int) bool {
	if r.mysql && s[i] == '#' {
		return true
	}
	if !strings.HasPrefix(s[i:], "--") {
		return false
	}
	return !r.mysql || i+2 == len(s) || s[i+2] <= ' ' || s[i+2] == 0x7f
}

// skipLine returns the index of the line end that closes the comment at i.
// Only Postgres ends a line at a bare carriage return.
func (r serverReading) skipLine(s string, i int) int {
	ends := "\n"
	if r.postgres() {
		ends = "\r\n"
	}
	if j := strings.IndexAny(s[i:], ends); j >= 0 {
		return i + j
	}
	return len(s)
}

// skipNestedComment returns the index past the block comment at i, counting
// nested comments up to maxDepth levels, and whether the comment is closed.
func skipNestedComment(s string, i, maxDepth int) (end int, closed bool) {
	depth := 1
	for i += 2; i < len(s); {
		switch {
		case strings.HasPrefix(s[i:], "*/"):
			i += 2
			if depth--; depth == 0 {
				return i, true
			}
		case depth < maxDepth && strings.HasPrefix(s[i:], "/*"):
			i += 2
			depth++
		default:
			i++
		}
	}
	return len(s), false
}

// isExecutableComment reports whether s[i] opens a comment whose body MySQL or
// MariaDB may run as SQL.
func isExecutableComment(s string, i int) bool {
	return strings.HasPrefix(s[i:], "/*!") || strings.HasPrefix(s[i:], "/*M!")
}

// skipToken returns the index past the token at s[i]: a whole quoted run or
// name, or a single byte of anything else.
func (r serverReading) skipToken(s string, i int) int {
	switch c := s[i]; {
	case c == '\'':
		return scanQuotedRun(s, i, r.escapeSingle)
	case c == '"':
		return scanQuotedRun(s, i, r.escapeDouble)
	case c == '`' && !r.postgres():
		return scanQuotedRun(s, i, false)
	case c == '[' && r.sqlite: // no escapes; unclosed, it runs to the end
		if j := strings.IndexByte(s[i:], ']'); j >= 0 {
			return i + j + 1
		}
		return len(s)
	case c == '$' && r.dollar:
		if j, _, ok := scanDollarQuoted(s, i); ok {
			return j
		}
	case isIdentByte(c):
		return r.skipName(s, i)
	}
	return i + 1
}

// skipName returns the index past the unquoted name or number at s[i], or past
// the whole string when it is the prefix of a Postgres E string. A "$" inside
// a name opens no dollar quote.
func (r serverReading) skipName(s string, i int) int {
	j := i + 1
	for j < len(s) && (isIdentByte(s[j]) || s[j] == '$') {
		j++
	}
	isE := j == i+1 && s[i]|0x20 == 'e'
	if isE && r.postgres() && j < len(s) && s[j] == '\'' {
		return skipEString(s, j)
	}
	return j
}

// skipEString returns the index past the Postgres E string whose quote is at
// s[i]. A further quoted run separated only by whitespace with a newline, or
// by line comments, continues the string and keeps its backslash escapes.
func skipEString(s string, i int) int {
	pg := serverReading{}
	for {
		end := scanQuotedRun(s, i, true)
		newline := false
		for i = end; i < len(s) && (isSQLSpace(s[i]) || pg.opensLineComment(s, i)); i = pg.skipBlank(s, i) {
			newline = newline || s[i] == '\n' || s[i] == '\r'
		}
		if !newline || i >= len(s) || s[i] != '\'' {
			return end
		}
	}
}
