package analyzer

import (
	"slices"
	"strings"
)

// What a byte of a query is under at least one server's reading. A byte with
// no mark is plain query structure under all of them.
const (
	markLiteral     byte = 1 << iota // a string, quotes included
	markName                         // a quoted identifier
	markComment                      // a -- or /* */ comment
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
	f := featuresOf(s)
	comments := []commentReading{commentPlain, commentSkipped, commentRun}
	if !f.executable {
		comments = comments[:1]
	}
	// Most queries read the same everywhere; scan them once.
	var buf [24]serverReading
	seen := buf[:0]
	for _, r := range serverReadings {
		if !r.serves(d) {
			continue
		}
		r = f.simplify(r)
		if slices.Contains(seen, r) {
			continue
		}
		seen = append(seen, r)
		for _, c := range comments {
			if c == commentPlain || r.mysql {
				r.mark(s, marks, d, c)
			}
		}
	}
	return marks
}

// features are the constructs in a query that readings can disagree about.
type features struct {
	backslash  bool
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
		if r.mysql && isExecutableComment(s, i) {
			if c == commentRun {
				j := i + strings.IndexByte(s[i:], '!') + 1
				setMarks(marks[i:j], markComment)
				inBody = true
				i = j
				continue
			}
			j := skipNestedComment(s, i, int(c)+1)
			setMarks(marks[i:j], markComment)
			i = j
			continue
		}
		if j := r.skipBlank(s, i); j > i {
			m := markComment
			if s[i] == '#' {
				m = markHashComment
			}
			setMarks(marks[i:j], m)
			i = j
			continue
		}
		i = r.markToken(s, marks, i, d)
	}
}

// markToken marks the token at s[i] and returns the index past it.
func (r serverReading) markToken(s string, marks []byte, i int, d Dialect) int {
	j := r.skipToken(s, i)
	switch c := s[i]; {
	case c == '\'', c == '$' && j > i+1:
		setMarks(marks[i:j], markLiteral)
	case c == '"', c == '`' && r.mysql:
		m := markLiteral // a value, or unterminated
		_, closed := scanQuotedRunClosed(s[i:j], 0, c == '"' && r.escapeDouble)
		if closed && (c == '`' || doubleQuotedIsIdent(s[i+1:j-1], d)) {
			m = markName
		}
		setMarks(marks[i:j], m)
	case j > i+1 && s[i+1] == '\'': // an E string
		setMarks(marks[i+1:j], markLiteral)
	}
	return j
}

func setMarks(marks []byte, m byte) {
	for i := range marks {
		marks[i] |= m
	}
}
