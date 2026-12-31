package analyzer

import (
	"slices"
	"strings"
)

// What a byte of a query is under at least one server's reading.
const (
	markPlain       byte = 1 << iota // query structure, or a number
	markLiteral                      // a string, quotes included
	markName                         // a quoted identifier
	markComment                      // a -- or /* */ comment
	markOpenComment                  // a /* comment that is never closed
	markHashComment                  // a MySQL # comment, an operator in Postgres
)

// commentReading is what MySQL makes of an executable comment (/*! or /*M!),
// which depends on the server and its version.
type commentReading byte

const (
	commentPlain   commentReading = iota
	commentSkipped                // skipped by version; a comment inside it nests
	commentRun                    // its body runs as SQL
)

// markSQL marks every byte of s with what it is under each reading a server
// of dialect d can take (serverReadings). Servers disagree about where strings
// and comments end, and reading one wrong turns the text after it inside out,
// so a caller must respect every mark rather than pick a reading.
func markSQL(s string, d Dialect) []byte {
	marks := make([]byte, len(s))
	markReadings(s, marks, d)
	for _, v := range charsetVariants(s, d) {
		markReadings(v, marks, d)
	}
	return marks
}

// doubleByteCharsets are the client character sets with two-byte characters
// that can end in ASCII punctuation. GB18030 pairs bytes as GBK does.
var doubleByteCharsets = []struct {
	name string
	pair func(lead, trail byte) bool
}{
	{"gbk", func(l, t byte) bool {
		return l >= 0x81 && l <= 0xfe && t >= 0x40 && t != 0x7f && t != 0xff
	}},
	{"big5", func(l, t byte) bool {
		return l >= 0xa1 && l <= 0xf9 && (t >= 0x40 && t <= 0x7e || t >= 0xa1 && t <= 0xfe)
	}},
	{"sjis", func(l, t byte) bool {
		return (l >= 0x81 && l <= 0x9f || l >= 0xe0 && l <= 0xfc) && t >= 0x40 && t != 0x7f && t <= 0xfc
	}},
}

// charsetVariants returns s as a connection in another character set lexes it,
// where that can differ: the same length, with the bytes that change meaning
// replaced. See charsetDependent.
func charsetVariants(s string, d Dialect) []string {
	if r := (serverReading{mysql: d != DialectPostgres}); !r.charsetDependent(s) {
		return nil
	}
	var out []string
	add := func(b []byte) {
		if v := string(b); v != s && !slices.Contains(out, v) {
			out = append(out, v)
		}
	}
	for _, cs := range doubleByteCharsets {
		for _, escapes := range []bool{false, true} {
			add(maskTrailBytes(s, cs.pair, escapes))
		}
	}
	if d != DialectPostgres { // a high byte can be a space in latin1
		b := []byte(s)
		for i := range b {
			if b[i] >= 0x80 && (strings.HasSuffix(s[:i], "--") || strings.HasPrefix(s[i+1:], "$")) {
				b[i] = ' '
			}
		}
		add(b)
	}
	return out
}

// maskTrailBytes returns s with punctuation that is the second half of a
// character replaced. With escapes, a backslash escapes one byte, not one
// character, as in MySQL.
func maskTrailBytes(s string, pair func(lead, trail byte) bool, escapes bool) []byte {
	b := []byte(s)
	for i := 0; i+1 < len(b); i++ {
		switch {
		case escapes && b[i] == '\\':
			i++
		case pair(b[i], b[i+1]):
			if i++; canEndCharacter(b[i]) {
				b[i] = 'x'
			}
		}
	}
	return b
}

// markReadings adds to marks what each byte of s is under each reading.
func markReadings(s string, marks []byte, d Dialect) {
	f := featuresOf(s)
	comments := []commentReading{commentPlain, commentSkipped, commentRun}
	if !f.executable {
		comments = comments[:1]
	}
	// Most queries read the same everywhere; scan them once.
	var buf [24]serverReading
	seen := buf[:0]
	executable := len(s)
	for _, r := range serverReadings {
		if !r.serves(d) {
			continue
		}
		r = f.simplify(r)
		if slices.Contains(seen, r) {
			continue
		}
		seen = append(seen, r)
		if f.executable {
			executable = min(executable, r.firstExecutable(s))
		}
		for _, c := range comments {
			if c == commentPlain || r.mysql {
				r.mark(s, marks, d, c)
			}
		}
	}
	if mixedExecutables(s[executable:]) {
		setMarks(marks[executable:], markLiteral)
	}
}

// firstExecutable returns where the first executable comment starts under r,
// or len(s). A marker inside a string or a plain comment is not one.
func (r serverReading) firstExecutable(s string) int {
	for i := 0; r.mysql && i < len(s); {
		if isExecutableComment(s, i) {
			return i
		}
		if j := r.skipBlank(s, i); j > i {
			i = j
			continue
		}
		i = r.skipToken(s, i)
	}
	return len(s)
}

// mixedExecutables reports whether s, which starts with an executable comment,
// can hold several, one with a quote or a comment marker in it. A server can
// skip one and run the next, and mark reads them all alike, so s is uncertain.
func mixedExecutables(s string) bool {
	count, risky, inBody := 0, false, false
	for i := 0; i < len(s) && (count < 2 || !risky); i++ {
		rest := s[i:]
		switch {
		case isExecutableComment(s, i):
			risky = risky || inBody
			inBody = true
			count++
			i++ // past "/*"
		case !inBody:
		case strings.HasPrefix(rest, "*/"):
			inBody = false
			i++
		default:
			risky = risky || strings.IndexByte("'\"`#$\\", s[i]) >= 0 ||
				strings.HasPrefix(rest, "--") || strings.HasPrefix(rest, "/*")
		}
	}
	return count >= 2 && risky
}

// features are the constructs in a query that readings can disagree about.
type features struct {
	backslash  bool
	bracket    bool // a "[", which opens a name in SQLite
	dollar     bool // opens a dollar-quoted string
	markers    bool // a comment marker or a backtick
	executable bool // a /*! or /*M! comment
}

func featuresOf(s string) features {
	f := features{backslash: strings.IndexByte(s, '\\') >= 0}
	for i := range len(s) {
		switch s[i] {
		case '$':
			f.dollar = f.dollar || dollarTagEnd(s, i) > 0
		case '[':
			f.bracket = true
		case '#', '`':
			f.markers = true
		case '-':
			f.markers = f.markers || strings.HasPrefix(s[i:], "--")
		case '/':
			f.markers = f.markers || strings.HasPrefix(s[i:], "/*")
			f.executable = f.executable || isExecutableComment(s, i)
		}
	}
	return f
}

// simplify clears what cannot matter to a query with features f, so readings
// that agree on it compare equal.
func (f features) simplify(r serverReading) serverReading {
	r.name = ""
	r.dollar = r.dollar && f.dollar
	if !f.backslash {
		r.escapeSingle, r.escapeDouble = false, false
	}
	// Only a backslash makes an E string differ from a plain one.
	r.mysql = r.mysql && (f.markers || f.backslash)
	r.sqlite = r.sqlite && (f.markers || f.backslash || f.bracket)
	return r
}

// mark adds r's marks for s to marks, reading executable comments as c.
func (r serverReading) mark(s string, marks []byte, d Dialect, c commentReading) {
	inBody := false // inside an executable comment that runs
	for i := 0; i < len(s); {
		if isSQLSpace(s[i]) {
			i++
			continue
		}
		if inBody && strings.HasPrefix(s[i:], "*/") {
			setMarks(marks[i:i+2], markComment)
			inBody = false
			i += 2
			continue
		}
		if c == commentRun && r.mysql && isExecutableComment(s, i) {
			j := i + strings.IndexByte(s[i:], '!') + 1
			setMarks(marks[i:j], markComment)
			inBody = true
			i = j
			continue
		}
		if j, m := r.comment(s, i, c); j > i {
			setMarks(marks[i:j], m)
			i = j
			continue
		}
		i = r.markToken(s, marks, i, d)
	}
}

// comment returns the index past the comment at s[i] and its mark, or i if
// there is none. An executable comment is read as c, plain or skipped.
func (r serverReading) comment(s string, i int, c commentReading) (int, byte) {
	if !strings.HasPrefix(s[i:], "/*") {
		if s[i] == '#' {
			return r.skipBlank(s, i), markHashComment
		}
		return r.skipBlank(s, i), markComment
	}
	depth := r.commentDepth()
	if c == commentSkipped && isExecutableComment(s, i) {
		depth = 2
	}
	j, closed := skipNestedComment(s, i, depth)
	if !closed {
		return j, markOpenComment
	}
	return j, markComment
}

// markToken marks the token at s[i] and returns the index past it.
func (r serverReading) markToken(s string, marks []byte, i int, d Dialect) int {
	j := r.skipToken(s, i)
	switch c := s[i]; {
	case c == '\'', c == '$' && j > i+1:
		setMarks(marks[i:j], markLiteral)
	case c == '"', c == '`' && !r.postgres():
		m := markLiteral // a value, or unterminated
		_, closed := scanQuotedRunClosed(s[i:j], 0, c == '"' && r.escapeDouble)
		if closed && (c == '`' || doubleQuotedIsIdent(s[i+1:j-1], d)) {
			m = markName
		}
		setMarks(marks[i:j], m)
	case c == '[' && r.sqlite:
		m := markLiteral // unterminated
		if s[j-1] == ']' {
			m = markName
		}
		setMarks(marks[i:j], m)
	case j > i+1 && s[i+1] == '\'': // an E string
		setMarks(marks[i:i+1], markPlain)
		r.markEString(s[:j], marks, i+1)
	default:
		setMarks(marks[i:j], markPlain)
	}
	return j
}

// markEString marks the parts of the E string from its quote at s[i] to the
// end of s, and the comments between them.
func (r serverReading) markEString(s string, marks []byte, i int) {
	for i < len(s) {
		j, m := r.skipBlank(s, i), markComment
		if s[i] == '\'' {
			j, m = scanQuotedRun(s, i, true), markLiteral
		}
		if !isSQLSpace(s[i]) {
			setMarks(marks[i:j], m)
		}
		i = j
	}
}

// isComment reports whether a byte with marks m is in a comment. One that some
// server leaves open counts only if no other server reads query text there.
func isComment(m byte) bool {
	return m&markComment != 0 || m&markOpenComment != 0 && m&(markPlain|markName) == 0
}

func setMarks(marks []byte, m byte) {
	for i := range marks {
		marks[i] |= m
	}
}
