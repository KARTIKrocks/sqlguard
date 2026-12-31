package analyzer

import (
	"regexp"
	"strconv"
	"strings"
)

// FallbackParser is the zero-dependency Parser. It removes SQL comments and
// string-literal contents before pattern matching, so keywords inside
// comments or strings (and identifiers like update_at) no longer cause
// false positives. It is best-effort and never returns an error: SQL it
// cannot fully understand still yields a usable Statement with Exact=false.
//
// It reads one dialect's comments and strings, set by WithDialect or by the
// Analyzer using it. Under MySQL, "#" opens a comment, "--" does only before
// whitespace, and a backslash escapes a quote (the default sql_mode). Under
// Postgres, block comments nest and a carriage return ends a line comment. A
// backslash escapes in a Postgres E string in every dialect.
type FallbackParser struct{ dialect Dialect }

// NewFallbackParser returns the default zero-dependency parser.
func NewFallbackParser() *FallbackParser { return &FallbackParser{} }

// WithDialect returns a copy of the parser that reads queries written in d.
func (p *FallbackParser) WithDialect(d Dialect) *FallbackParser {
	return &FallbackParser{dialect: d}
}

// Dialect reports the parser's dialect, so Analyzer.WithParser can take it.
func (p *FallbackParser) Dialect() Dialect { return p.dialect }

var (
	// I?LIKE matches both LIKE and Postgres' case-insensitive ILIKE; the \b
	// before it keeps the "I" from matching inside words like DISLIKE.
	// It captures the pattern up to the next quote, and that quote if any.
	fbLeadingWildcardRe = regexp.MustCompile(`(?i)\bI?LIKE\s+['"](\s*%[^'"]*)(['"]?)`)
	fbWhereRe           = regexp.MustCompile(`(?i)\bWHERE\b`)
	fbLimitRe           = regexp.MustCompile(`(?i)\bLIMIT\b`)
	fbOrderByRe         = regexp.MustCompile(`(?i)\bORDER\s+BY\b`)
	fbFromRe            = regexp.MustCompile(`(?i)\bFROM\b`)
	fbSelectStarRe      = regexp.MustCompile(`(?i)\bSELECT\s+(?:DISTINCT\s+)?(?:[a-z_][a-z0-9_]*\s*\.\s*)?\*`)
	// fbSelectDistinctRe anchors DISTINCT to right after SELECT, so an
	// aggregate-level DISTINCT (COUNT(DISTINCT x)) does not match.
	fbSelectDistinctRe = regexp.MustCompile(`(?i)\bSELECT\s+DISTINCT(?:ROW)?\b`)
	fbIntoRe           = regexp.MustCompile(`(?i)\bINTO\b`)
	// fbInsertDataRe marks the start of an INSERT's data clause, after the
	// target table (and its optional column list). VALUES? covers MySQL's
	// singular VALUE; SELECT/WITH/TABLE cover INSERT ... SELECT and friends.
	fbInsertDataRe = regexp.MustCompile(`(?i)\b(VALUES?|SELECT|WITH|TABLE|SET|DEFAULT)\b`)
	fbLeadKindRe   = regexp.MustCompile(`(?i)^\s*\(*\s*(SELECT|INSERT|UPDATE|DELETE|WITH)\b`)
	// fbInsertModRe is the optional modifier run MySQL allows between the
	// statement keyword and the target table.
	fbInsertModRe = `(?:\s+(?:LOW_PRIORITY|DELAYED|HIGH_PRIORITY|IGNORE))*`
	// fbLeadInsertLikeRe recognizes the statement keywords that are an INSERT
	// positionally without being spelled INSERT: MySQL/SQLite's REPLACE and the
	// UPSERT accepted by the CockroachDB-derived grammar behind pgparser. Both
	// bind by column order and carry the same schema-change risk, and both are
	// the same AST node to the real grammars — so leaving them as StmtOther
	// here means the rule fires only for callers who opted into a parser.
	// INTO is optional (MySQL's is), but a table name must follow, which is
	// what separates the statement from the REPLACE(str, from, to) function.
	fbLeadInsertLikeRe = regexp.MustCompile(`(?i)^\s*\(*\s*(?:REPLACE|UPSERT)` + fbInsertModRe + `\s+(?:INTO\s+)?[^\s(]`)
	// fbInsertHeadRe spans the statement keyword and its modifiers, used to
	// find the target table when the optional INTO is absent. Anchored at the
	// start, unlike fbIntoRe: without that anchor the keyword could be matched
	// inside a CTE body (a REPLACE() call in a WITH clause), and the INTO-less
	// forms are MySQL-only, where the CTE-prefixed shape needs INTO anyway.
	fbInsertHeadRe = regexp.MustCompile(`(?i)^\s*\(*\s*(?:INSERT|REPLACE|UPSERT)` + fbInsertModRe + `\b`)
	// fbInsertLikeWordRe is fbLeadInsertLikeRe without the start anchor, for
	// the CTE-prefixed forms where the keyword follows the WITH clause. The
	// table-name requirement is what keeps a REPLACE(str, from, to) call inside
	// a CTE body from being read as the statement.
	fbInsertLikeWordRe = regexp.MustCompile(`(?i)\b(?:REPLACE|UPSERT)` + fbInsertModRe + `\s+(?:INTO\s+)?[^\s(]`)
	fbDMLWordRe        = regexp.MustCompile(`(?i)\b(INSERT|UPDATE|DELETE)\b`)

	// fbWhereRegionEndRe marks the first clause keyword that ends the WHERE
	// region, so a function in ORDER BY / GROUP BY / HAVING isn't read as a
	// WHERE predicate.
	fbWhereRegionEndRe = regexp.MustCompile(`(?i)\b(GROUP\s+BY|ORDER\s+BY|HAVING|LIMIT|OFFSET|WINDOW|FETCH|FOR\s+UPDATE)\b`)
	// fbFuncOnColumnRe matches IDENT(args)<op>: a function/cast call whose
	// closing paren is immediately followed by a comparison operator. The
	// operator-after-paren shape is what restricts it to the column side of a
	// predicate (WHERE LOWER(c) = ...), not the value side (WHERE c = ABS(x)).
	fbFuncOnColumnRe = regexp.MustCompile(`(?i)\b([a-z_][a-z0-9_]*)\s*\(([^()]*)\)\s*(?:=|<>|!=|<=|>=|<|>|\bLIKE\b|\bIN\b|\bBETWEEN\b)`)
	// fbArgIdentRe checks that a function's arguments contain a column-like
	// identifier, so NOW() and LOWER('x') (literal blanked to '') are skipped.
	fbArgIdentRe = regexp.MustCompile(`[a-zA-Z_]`)

	fbAlterTableRe = regexp.MustCompile(`(?i)^\s*ALTER\s+TABLE\b`)
	// fbAddActionRe matches the start of an ALTER action and captures the
	// first token after ADD [COLUMN] — a column name for a column add, or a
	// keyword (CONSTRAINT, CHECK, ...) for the forms we must skip.
	fbAddActionRe = regexp.MustCompile(`(?i)\bADD\s+(?:COLUMN\s+)?(\w+)`)
	fbNotNullRe   = regexp.MustCompile(`(?i)\bNOT\s+NULL\b`)
	fbDefaultRe   = regexp.MustCompile(`(?i)\bDEFAULT\b`)

	// fbFromRegionEndRe marks the first clause keyword that ends the FROM
	// region, so commas after it (an IN list, GROUP BY, etc.) aren't read as
	// join separators.
	fbFromRegionEndRe = regexp.MustCompile(`(?i)\b(WHERE|GROUP\s+BY|ORDER\s+BY|HAVING|LIMIT|OFFSET|WINDOW|FETCH|FOR|UNION|EXCEPT|INTERSECT)\b`)
	fbJoinRe          = regexp.MustCompile(`(?i)\bJOIN\b`)
	// fbJoinCondRe matches anything that conditions a join — an ON/USING
	// predicate or a NATURAL join (which joins on common columns) — so a join
	// carrying one of these is not treated as a cartesian product.
	fbJoinCondRe = regexp.MustCompile(`(?i)\b(ON|USING|NATURAL)\b`)
	// fbInListRe matches the opening of an IN value list (NOT IN matches too).
	fbInListRe = regexp.MustCompile(`(?i)\bIN\s*\(`)
	// fbSubqueryStartRe recognizes an IN (...) body that is a subquery (or set)
	// rather than a value list, so it is not counted.
	fbSubqueryStartRe = regexp.MustCompile(`(?i)^\(*\s*(SELECT|WITH|VALUES|TABLE)\b`)
	// fbOffsetRe captures a literal standard OFFSET n (incl. OFFSET n ROWS).
	fbOffsetRe = regexp.MustCompile(`(?i)\bOFFSET\s+(\d+)`)
	// fbLimitOffsetRe captures the offset of MySQL's LIMIT offset, count form.
	fbLimitOffsetRe = regexp.MustCompile(`(?i)\bLIMIT\s+(\d+)\s*,\s*\d+`)
)

// fbNonSargableSkipFuncs are tokens that can appear as IDENT before "(" but
// are SQL keywords, not functions wrapping a column.
var fbNonSargableSkipFuncs = map[string]bool{
	"in": true, "exists": true, "any": true, "all": true,
	"some": true, "and": true, "or": true, "not": true,
}

// fbAddNonColumnKeywords are the tokens following ADD that mean the action is
// not a column add (so a stray NOT NULL, e.g. inside a CHECK constraint, isn't
// mistaken for a NOT NULL column).
var fbAddNonColumnKeywords = map[string]bool{
	"constraint": true, "primary": true, "foreign": true,
	"unique": true, "check": true, "key": true, "index": true,
}

// Parse implements Parser. It always returns a non-nil Statement and a nil
// error.
func (p *FallbackParser) Parse(sql string) (*Statement, error) {
	st := &Statement{Raw: sql, Exact: false}

	r := fallbackReading(p.dialect)
	noComments := stripComments(sql, r)

	// Leading-wildcard LIKE is detected before literal contents are blanked,
	// because the pattern lives inside the literal. Comments are already gone,
	// so a commented-out LIKE won't trigger.
	st.LeadingWildcardLike, st.LeadingWildcardTermLen = leadingWildcard(noComments, r)

	sanitized := blankStringLiterals(noComments, r)

	st.Kind = detectKind(sanitized)
	st.HasWhere, st.HasLimit = scopedBounds(sanitized, st.Kind)
	st.HasOrderBy = hasTopLevelOrderBy(sanitized)
	st.HasFrom = fbFromRe.MatchString(sanitized)
	st.SelectStar = fbSelectStarRe.MatchString(sanitized)
	st.SelectDistinct = fbSelectDistinctRe.MatchString(sanitized)
	st.NonSargablePredicate = hasNonSargablePredicate(sanitized)
	st.AddNotNullNoDefault = hasUnsafeAddNotNull(sanitized)
	st.ImplicitCommaJoin = hasImplicitCommaJoin(sanitized)
	st.CartesianJoin = hasCartesianJoin(sanitized)
	st.MaxInListLen = maxInListLen(sanitized)
	st.OffsetValue = maxOffset(sanitized)

	if st.Kind == StmtInsert {
		st.InsertColumnsListed = insertColumnsListed(sanitized)
	}

	return st, nil
}

// insertColumnsListed reports whether an INSERT names its target columns
// explicitly. It inspects the span between INTO and the data clause
// (VALUES / SELECT / WITH / TABLE): an explicit column list shows up there as a
// "(". The "VALUES"-only shape the old regex matched missed INSERT ... SELECT
// (and CTE-prefixed inserts), which carry the same schema-change risk. MySQL's
// "SET col = ..." names its columns, and "DEFAULT VALUES" inserts no data, so
// both count as listed (no positional column-order risk to warn about).
// Comment-free, literal-blanked input expected; heuristic by contract.
func insertColumnsListed(sanitized string) bool {
	// The statement head is the anchor whenever it starts the statement. Trying
	// INTO first instead reads an identifier named "into" — a column name in a
	// form that omits the keyword — as the clause, which makes the column list
	// look like the target table and reports the columns as unlisted. Whether
	// the real INTO stays in the span does not matter: it holds no "(".
	var rest string
	switch head := fbInsertHeadRe.FindStringIndex(sanitized); {
	case head != nil:
		rest = sanitized[head[1]:]
	default:
		// A CTE prefix puts the keyword mid-statement, where it can also occur
		// inside the CTE body, so INTO is the reliable anchor there.
		loc := fbIntoRe.FindStringIndex(sanitized)
		if loc == nil {
			return true // no recognizable anchor — can't tell, don't flag
		}
		rest = sanitized[loc[1]:]
	}
	data := fbInsertDataRe.FindStringIndex(rest)
	if data == nil {
		return true // no recognizable data clause — don't flag
	}
	switch strings.ToUpper(strings.TrimSpace(rest[data[0]:data[1]])) {
	case "SET", "DEFAULT":
		return true
	}
	// Columns are listed iff a "(" appears between the table name and the data
	// clause. A bare table reference (incl. schema.table) has no parens there.
	return strings.Contains(rest[:data[0]], "(")
}

// leadingWildcard reports whether a LIKE pattern begins with a wildcard, and
// the length of the longest searchable term (the pattern without its outer '%')
// among those. A LIKE inside quotes is not a predicate; with the dialect unknown
// it must be so whether or not a backslash escapes. Input must be comment-free.
func leadingWildcard(s string, r serverReading) (found bool, termLen int) {
	matches := fbLeadingWildcardRe.FindAllStringSubmatchIndex(s, -1)
	if len(matches) == 0 {
		return false, 0
	}
	quoted := quotedSpans(s, r)
	other := quoted
	if r.sqlite {
		other = quotedSpans(s, serverReading{mysql: true})
	}
	for _, m := range matches {
		if inSpan(quoted, m[0]) && inSpan(other, m[0]) {
			continue
		}
		found = true
		if m[4] < m[5] { // the length of an unterminated pattern is unknown
			termLen = max(termLen, len(strings.Trim(strings.TrimSpace(s[m[2]:m[3]]), "%")))
		}
	}
	return found, termLen
}

// quotedSpans returns the quoted runs of s, or none if r leaves one open: r is
// then not how the server reads s.
func quotedSpans(s string, r serverReading) []span {
	var out []span
	padded := s + " " // only an open run reaches past s
	for i := 0; i < len(s); {
		end, ok := i+1, false
		switch {
		case s[i] == '$':
			if j, _, dollar := scanDollarQuoted(padded, i); dollar {
				end, ok = j, true
			}
		case opensQuoted(s, i):
			end, ok = skipQuoted(padded, i, r), true
		case s[i] == '[' && r.sqlite: // a SQLite [name]
			end, ok = r.skipToken(padded, i), true
		case r.opensLineComment(s, i): // a "#" that r alone reads as one
			end = r.skipLine(s, i)
		}
		if !ok {
			i = end
			continue
		}
		if end > len(s) {
			return nil
		}
		out = append(out, span{i, end})
		i = end
	}
	return out
}

// opensQuoted reports whether a quoted run opens at s[i]. A lone backtick does
// not open one.
func opensQuoted(s string, i int) bool {
	c := s[i]
	return c == '\'' || c == '"' || c == '`' && strings.IndexByte(s[i+1:], '`') >= 0
}

// hasNonSargablePredicate reports whether the WHERE clause applies a function
// or cast to a column (WHERE LOWER(email) = ...), which defeats an index on
// that column. Input must be comment-free and have its string literals
// blanked. Scope is limited to the WHERE region so functions in the SELECT
// list, ORDER BY, or GROUP BY don't false-fire.
func hasNonSargablePredicate(sanitized string) bool {
	region := whereRegion(sanitized)
	if region == "" {
		return false
	}
	for _, m := range fbFuncOnColumnRe.FindAllStringSubmatch(region, -1) {
		if fbNonSargableSkipFuncs[strings.ToLower(m[1])] {
			continue // a keyword like IN(...) / EXISTS(...), not a function
		}
		if !fbArgIdentRe.MatchString(m[2]) {
			continue // no column in the args (e.g. NOW(), LOWER('x'))
		}
		return true
	}
	return false
}

// whereRegion returns the slice of sanitized SQL from the WHERE keyword up to
// the next clause keyword (ORDER BY, GROUP BY, HAVING, LIMIT, ...), or "" when
// there is no WHERE clause.
func whereRegion(sanitized string) string {
	loc := fbWhereRe.FindStringIndex(sanitized)
	if loc == nil {
		return ""
	}
	region := sanitized[loc[1]:]
	// End the region at the first clause keyword that sits at the WHERE's own
	// nesting level. A keyword inside a subquery in the WHERE (e.g. ORDER BY /
	// LIMIT in "WHERE id IN (SELECT ... ORDER BY x LIMIT 1)") is at depth > 0
	// and must not cut the region short, which would drop predicates after it.
	for _, end := range fbWhereRegionEndRe.FindAllStringIndex(region, -1) {
		if parenDepthBefore(region, end[0]) == 0 {
			return region[:end[0]]
		}
	}
	return region
}

// hasUnsafeAddNotNull reports whether an ALTER TABLE adds a NOT NULL column
// without a DEFAULT — which errors or rewrites the table on a populated table.
// Input must be comment-free with string literals blanked. The statement is
// split on top-level commas so each ADD action is judged independently (and a
// numeric type's own comma, e.g. NUMERIC(10,2), isn't a split point).
func hasUnsafeAddNotNull(sanitized string) bool {
	if !fbAlterTableRe.MatchString(sanitized) {
		return false
	}
	for _, seg := range splitTopLevelCommas(sanitized) {
		m := fbAddActionRe.FindStringSubmatch(seg)
		if m == nil {
			continue // not an ADD action
		}
		if fbAddNonColumnKeywords[strings.ToLower(m[1])] {
			continue // ADD CONSTRAINT / CHECK / KEY / ... — not a column add
		}
		if fbNotNullRe.MatchString(seg) && !fbDefaultRe.MatchString(seg) {
			return true
		}
	}
	return false
}

// splitTopLevelCommas splits s on commas that are not nested inside
// parentheses. Used to separate the actions of a multi-action ALTER TABLE
// without breaking parenthesized type specs or expressions.
func splitTopLevelCommas(s string) []string {
	var segs []string
	depth, start := 0, 0
	for i := range len(s) {
		switch s[i] {
		case '(':
			depth++
		case ')':
			if depth > 0 {
				depth--
			}
		case ',':
			if depth == 0 {
				segs = append(segs, s[start:i])
				start = i + 1
			}
		}
	}
	return append(segs, s[start:])
}

// hasImplicitCommaJoin reports whether the FROM clause lists multiple tables
// separated by top-level commas (FROM a, b) rather than explicit JOIN syntax.
// Input must be comment-free with string literals blanked. The FROM region is
// found and bounded paren-aware so that a FROM inside EXTRACT(... FROM ...) or
// a subquery, and commas inside function calls / subqueries / IN lists, are
// not mistaken for join separators.
func hasImplicitCommaJoin(sanitized string) bool {
	region := fromRegion(sanitized)
	if region == "" {
		return false
	}
	return len(splitTopLevelCommas(region)) > 1
}

// hasCartesianJoin reports whether the FROM clause joins multiple tables (via
// a top-level comma, CROSS JOIN, or a bare JOIN) with no join condition
// (ON/USING/NATURAL) anywhere in the FROM region and no top-level WHERE — an
// unconditioned cartesian product. It is deliberately conservative: if any
// join condition or WHERE filter is present it does not fire, so mixed queries
// (some joins conditioned) yield a false negative rather than a false positive.
// Input must be comment-free with string literals blanked.
func hasCartesianJoin(sanitized string) bool {
	region := fromRegion(sanitized)
	if region == "" {
		return false
	}
	multiTable := len(splitTopLevelCommas(region)) > 1 || hasTopLevelJoin(region)
	if !multiTable {
		return false
	}
	if fbJoinCondRe.MatchString(region) || hasTopLevelWhere(sanitized) {
		return false
	}
	return true
}

// hasTopLevelWhere reports whether a WHERE keyword appears at parenthesis depth
// zero (a WHERE inside a subquery does not filter an outer cartesian product).
func hasTopLevelWhere(sanitized string) bool {
	for _, loc := range fbWhereRe.FindAllStringIndex(sanitized, -1) {
		if parenDepthBefore(sanitized, loc[0]) == 0 {
			return true
		}
	}
	return false
}

// hasTopLevelJoin reports whether a JOIN keyword appears at parenthesis depth
// zero within the FROM region — an outer-level join (incl. CROSS/bare JOIN),
// not one inside a subquery. region is a depth-zero slice from fromRegion, so
// depth is measured relative to it. This is the JOIN counterpart of the
// paren-aware comma split: without it a JOIN in a FROM-clause subquery would be
// read as an outer cartesian product.
func hasTopLevelJoin(region string) bool {
	for _, loc := range fbJoinRe.FindAllStringIndex(region, -1) {
		if parenDepthBefore(region, loc[0]) == 0 {
			return true
		}
	}
	return false
}

// hasTopLevelOrderBy reports whether an ORDER BY appears at parenthesis depth
// zero — a result-set sort, not a window-function (OVER (ORDER BY ...)),
// ordered-aggregate (GROUP_CONCAT(... ORDER BY ...), WITHIN GROUP (ORDER BY
// ...)), or subquery ordering, none of which sort the statement's result set.
// Parentheses around the whole statement are not a subquery, so they are
// unwrapped first: "(SELECT ... ORDER BY a)" sorts its result like the bare
// form, and the dialect grammars read it that way.
func hasTopLevelOrderBy(sanitized string) bool {
	sanitized = unwrapStatementParens(sanitized)
	for _, loc := range fbOrderByRe.FindAllStringIndex(sanitized, -1) {
		if parenDepthBefore(sanitized, loc[0]) == 0 {
			return true
		}
	}
	return false
}

// maxInListLen returns the largest element count among the statement's
// IN (...) value lists. IN (SELECT ...) / IN (VALUES ...) subqueries are not
// counted. Input must be comment-free with string literals blanked — commas
// between blanked literals survive, so element counting is unaffected.
func maxInListLen(sanitized string) int {
	max := 0
	for _, loc := range fbInListRe.FindAllStringIndex(sanitized, -1) {
		inner, ok := parenContent(sanitized, loc[1]-1) // loc[1]-1 is the "("
		if !ok {
			continue
		}
		if strings.TrimSpace(inner) == "" || fbSubqueryStartRe.MatchString(strings.TrimSpace(inner)) {
			continue
		}
		if n := len(splitTopLevelCommas(inner)); n > max {
			max = n
		}
	}
	return max
}

// maxOffset returns the largest literal offset in the statement, considering
// both the standard OFFSET n form and MySQL's LIMIT offset, count form. A
// parameterized offset (OFFSET $1 / ?) matches neither and yields 0. Input
// must be comment-free with string literals blanked (numeric literals, which
// is what an offset is, are left intact). An offset literal too large for int
// is ignored (treated as no offset) — a rare, harmless false negative.
func maxOffset(sanitized string) int {
	max := 0
	consider := func(re *regexp.Regexp) {
		for _, m := range re.FindAllStringSubmatch(sanitized, -1) {
			if n, err := strconv.Atoi(m[1]); err == nil && n > max {
				max = n
			}
		}
	}
	consider(fbOffsetRe)
	consider(fbLimitOffsetRe)
	return max
}

// parenContent returns the substring between the parenthesis at index open and
// its matching close paren (exclusive of both), and true, or "" and false if
// unbalanced.
func parenContent(s string, open int) (string, bool) {
	depth := 0
	for i := open; i < len(s); i++ {
		switch s[i] {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return s[open+1 : i], true
			}
		}
	}
	return "", false
}

// unwrapStatementParens strips parentheses that enclose the entire statement
// (an optional trailing ";" aside), repeatedly, so "((SELECT 1))" yields
// "SELECT 1". A statement that merely starts with a parenthesised operand, like
// "(SELECT a FROM t) UNION (SELECT b FROM u)", is returned unchanged.
func unwrapStatementParens(sanitized string) string {
	for {
		s := strings.TrimSpace(sanitized)
		s = strings.TrimSpace(strings.TrimSuffix(s, ";"))
		if !strings.HasPrefix(s, "(") {
			return sanitized
		}
		inner, ok := parenContent(s, 0)
		if !ok || len(inner)+2 != len(s) {
			return sanitized
		}
		sanitized = inner
	}
}

// fromRegion returns the slice of sanitized SQL between the first top-level
// FROM keyword and the next top-level clause keyword (WHERE, GROUP BY, a set
// operator, ...), or "" when there is no top-level FROM. "Top-level" means at
// parenthesis depth zero, so subquery and function-argument keywords are
// ignored.
func fromRegion(sanitized string) string {
	lo, hi := fromRegionBounds(sanitized)
	return sanitized[lo:hi]
}

// fromRegionBounds is fromRegion as a byte range; lo == hi when there is no
// top-level FROM.
func fromRegionBounds(sanitized string) (lo, hi int) {
	if r := fromRegions(sanitized); len(r) > 0 {
		return r[0].lo, r[0].hi
	}
	return 0, 0
}

// fromRegions returns every top-level FROM clause, one per SELECT arm of a set
// operation, each running to the next top-level clause keyword.
func fromRegions(sanitized string) []span {
	ends := topLevelMatches(sanitized, fbFromRegionEndRe)
	froms := topLevelMatches(sanitized, fbFromRe)
	out := make([]span, 0, len(froms))
	for _, loc := range froms {
		hi := len(sanitized)
		for _, e := range ends {
			if e[0] >= loc[1] {
				hi = e[0]
				break
			}
		}
		out = append(out, span{loc[1], hi})
	}
	return out
}

// topLevelMatches returns the matches of re at parenthesis depth zero, finding
// the depth in one pass over s rather than rescanning the prefix per match.
func topLevelMatches(s string, re *regexp.Regexp) [][]int {
	locs := re.FindAllStringIndex(s, -1)
	out := locs[:0]
	depth, pos := 0, 0
	for _, loc := range locs {
		for ; pos < loc[0]; pos++ {
			switch s[pos] {
			case '(':
				depth++
			case ')':
				depth = max(depth-1, 0)
			}
		}
		if depth == 0 {
			out = append(out, loc)
		}
	}
	return out
}

// scopedBounds reports whether a WHERE and a LIMIT bound the statement's rows:
// at the top level, or for a SELECT also where every enclosing parenthesis is a
// row source (a FROM-clause derived table, a CTE body or a set-operation
// operand). One inside IN (...), a scalar subquery or a function argument
// bounds only that subquery, however deeply it is nested in a derived table
// (#91). One pass over the text, and none when neither keyword occurs.
func scopedBounds(sanitized string, kind StmtKind) (where, limit bool) {
	s := unwrapStatementParens(sanitized)
	wl := fbWhereRe.FindAllStringIndex(s, -1)
	ll := fbLimitRe.FindAllStringIndex(s, -1)
	if len(wl) == 0 && len(ll) == 0 {
		return false, false
	}
	var froms []span
	if kind == StmtSelect {
		froms = fromRegions(s)
	}
	var sc rowScope
	for i := range len(s) {
		var hit bool
		if wl, hit = advance(wl, i); hit && sc.nonRow == 0 {
			where = true
		}
		if ll, hit = advance(ll, i); hit && sc.nonRow == 0 {
			limit = true
		}
		switch s[i] {
		case '(':
			sc.push(kind != StmtSelect || !opensRowSource(s[:i], len(sc.open) == 0 && inSpan(froms, i)))
		case ')':
			sc.pop()
		}
	}
	return where, limit
}

// rowScope tracks the open parentheses: open[i] is true when the i-th is not a
// row source, and nonRow counts those.
type rowScope struct {
	open   []bool
	nonRow int
}

func (r *rowScope) push(notRowSource bool) {
	r.open = append(r.open, notRowSource)
	if notRowSource {
		r.nonRow++
	}
}

func (r *rowScope) pop() {
	n := len(r.open)
	if n == 0 {
		return
	}
	if r.open[n-1] {
		r.nonRow--
	}
	r.open = r.open[:n-1]
}

// advance consumes locs[0] when it starts at i.
func advance(locs [][]int, i int) ([][]int, bool) {
	if len(locs) > 0 && locs[0][0] == i {
		return locs[1:], true
	}
	return locs, false
}

// opensRowSource reports whether a "(" after prefix opens a row source.
func opensRowSource(prefix string, inFrom bool) bool {
	p := strings.TrimRight(prefix, " \t\r\n")
	if p == "" || (inFrom && strings.HasSuffix(p, ",")) {
		return true
	}
	// IS [NOT] DISTINCT FROM (...) compares against a scalar subquery.
	if hasTrailingWord(p, "FROM") && !hasTrailingWord(trimTrailingWord(p, "FROM"), "DISTINCT") {
		return true
	}
	for _, w := range []string{"JOIN", "LATERAL"} {
		if hasTrailingWord(p, w) {
			return true
		}
	}
	q := trimTrailingWord(trimTrailingWord(p, "ALL"), "DISTINCT")
	for _, w := range []string{"UNION", "INTERSECT", "EXCEPT"} {
		if hasTrailingWord(q, w) {
			return true
		}
	}
	return opensCTEBody(p)
}

// opensCTEBody reports whether prefix ends in AS [NOT] [MATERIALIZED], the
// words before a CTE body's "(".
func opensCTEBody(prefix string) bool {
	p := trimTrailingWord(strings.TrimRight(prefix, " \t\r\n"), "MATERIALIZED")
	p = trimTrailingWord(p, "NOT")
	return hasTrailingWord(p, "AS")
}

func trimTrailingWord(p, w string) string {
	if hasTrailingWord(p, w) {
		return strings.TrimRight(p[:len(p)-len(w)], " \t\r\n")
	}
	return p
}

func hasTrailingWord(p, w string) bool {
	if len(p) < len(w) || !strings.EqualFold(p[len(p)-len(w):], w) {
		return false
	}
	return len(p) == len(w) || !isIdentByte(p[len(p)-len(w)-1])
}

// span is a half-open byte range [lo, hi).
type span struct{ lo, hi int }

func inSpan(spans []span, pos int) bool {
	for _, sp := range spans {
		if pos >= sp.lo && pos < sp.hi {
			return true
		}
	}
	return false
}

// parenDepthBefore returns the net parenthesis nesting depth at index idx
// (count of unmatched '(' in s[:idx]).
func parenDepthBefore(s string, idx int) int {
	depth := 0
	for i := range idx {
		switch s[i] {
		case '(':
			depth++
		case ')':
			if depth > 0 {
				depth--
			}
		}
	}
	return depth
}

func detectKind(sanitized string) StmtKind {
	m := fbLeadKindRe.FindStringSubmatch(sanitized)
	if m == nil {
		if fbLeadInsertLikeRe.MatchString(sanitized) {
			return StmtInsert
		}
		return StmtOther
	}
	switch strings.ToUpper(m[1]) {
	case "SELECT":
		return StmtSelect
	case "INSERT":
		return StmtInsert
	case "UPDATE":
		return StmtUpdate
	case "DELETE":
		return StmtDelete
	case "WITH":
		// A CTE feeds a main statement. Best-effort: if an INSERT/UPDATE/DELETE
		// keyword appears anywhere, treat it as that; otherwise a SELECT.
		if w := fbDMLWordRe.FindString(sanitized); w != "" {
			switch strings.ToUpper(w) {
			case "INSERT":
				return StmtInsert
			case "UPDATE":
				return StmtUpdate
			case "DELETE":
				return StmtDelete
			}
		}
		if fbInsertLikeWordRe.MatchString(sanitized) {
			return StmtInsert
		}
		return StmtSelect
	}
	return StmtOther
}

// fallbackReading returns the rules the parser reads dialect d's comments by.
// SQLite's serve an unknown one: they are the plainest.
func fallbackReading(d Dialect) serverReading {
	return serverReading{mysql: d == DialectMySQL, sqlite: d != DialectMySQL && d != DialectPostgres}
}

// stripComments removes -- line comments and /* */ block comments, replacing
// each with a single space so token boundaries are preserved. It does not
// remove comment markers that appear inside string literals, including
// Postgres dollar-quoted ones. Comments and quotes are read as r does.
func stripComments(s string, r serverReading) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		switch c := s[i]; {
		case c == '\'' || c == '"' || c == '`' && r.mysql:
			i = copyQuoted(&b, s, i, r)
		case c == '$':
			// A dollar-quoted body is opaque: a -- or /* inside it is data,
			// not a comment. Eating one would consume the body's closing
			// $tag$ delimiter, leaving Redact's scanner unable to find the
			// end of the literal — and therefore copying the body out as if
			// it were query structure.
			j, _, ok := scanDollarQuoted(s, i)
			if !ok {
				b.WriteByte(c)
				i++
				continue
			}
			b.WriteString(s[i:j])
			i = j
		case r.opensLineComment(s, i):
			i = r.skipLine(s, i)
			b.WriteByte(' ')
		case c == '/' && i+1 < len(s) && s[i+1] == '*':
			i, _ = skipNestedComment(s, i, r.commentDepth())
			b.WriteByte(' ')
		default:
			b.WriteByte(c)
			i++
		}
	}
	return b.String()
}

// copyQuoted writes the quoted run at s[i] and returns the index past it. A
// comment between the parts of an E string becomes a newline, which keeps the
// string continued.
func copyQuoted(b *strings.Builder, s string, i int, r serverReading) int {
	end := skipQuoted(s, i, r)
	if r.mysql || !opensEString(s, i) {
		b.WriteString(s[i:end])
		return end
	}
	for pg := (serverReading{}); i < end; {
		if s[i] == '\'' {
			j := scanQuotedRun(s, i, true)
			b.WriteString(s[i:j])
			i = j
			continue
		}
		b.WriteByte('\n')
		i = pg.skipBlank(s, i)
	}
	return end
}

// blankStringLiterals replaces the contents of every string literal with an
// empty literal, so SQL keywords that appear inside string values cannot be
// mistaken for clauses. Input must already be comment-free.
//
// Postgres dollar-quoted bodies are blanked too. stripComments has to copy
// such a body verbatim (a comment marker inside one is data), so without this
// the body's text reaches the clause regexes — "WHERE note = $$LIMIT 1$$"
// would read as having a LIMIT clause — and a stray quote in the body would
// open a literal that runs to the end of the input.
//
// Backtick-quoted identifiers are reduced to `x` too, and an E string loses its
// prefix, which would read as a column.
func blankStringLiterals(s string, r serverReading) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		c := s[i]
		if c == '$' {
			if j, tagLen, ok := scanDollarQuoted(s, i); ok {
				tag := s[i : i+tagLen]
				b.WriteString(tag)
				b.WriteString(tag)
				i = j
				continue
			}
		}
		if opensQuoted(s, i) {
			i = blankQuotedRun(&b, s, i, r)
			continue
		}
		if r.mysql || i+1 == len(s) || !opensEString(s, i+1) {
			b.WriteByte(c)
		}
		i++
	}
	return b.String()
}

// blankQuotedRun writes the quoted run starting at s[i] with its contents
// removed and returns the index past it. A backtick run keeps one `x`, so a
// quoted column under a function still reads as a column.
func blankQuotedRun(b *strings.Builder, s string, i int, r serverReading) int {
	q := s[i]
	b.WriteByte(q)
	if q == '`' {
		b.WriteByte('x')
	}
	b.WriteByte(q)
	return skipQuoted(s, i, r)
}

// skipQuoted returns the index past the quoted run at s[i]. A backslash escapes
// a quote in MySQL's strings and in a Postgres E string.
func skipQuoted(s string, i int, r serverReading) int {
	if !r.mysql && opensEString(s, i) {
		return skipEString(s, i)
	}
	return scanQuotedRun(s, i, r.mysql && s[i] != '`')
}

// opensEString reports whether the quote at s[i] follows an E that is not the
// end of a longer name.
func opensEString(s string, i int) bool {
	if s[i] != '\'' || i == 0 || s[i-1]|0x20 != 'e' {
		return false
	}
	return i == 1 || !isIdentByte(s[i-2]) && s[i-2] != '$'
}
