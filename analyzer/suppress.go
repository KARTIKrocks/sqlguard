package analyzer

import (
	"regexp"
	"strings"
)

// ignoreTokenRe matches a directive in text already known to be a comment.
// An optional `:rule-a, rule-b` list scopes it; without one, every rule is
// suppressed.
var ignoreTokenRe = regexp.MustCompile(`(?i)sqlguard:ignore(?::\s*([a-z0-9_,\s-]+))?`)

// parseIgnoreDirective finds `sqlguard:ignore` directives in the comments of
// raw SQL. Text inside a value must never switch a rule off (#66), and servers
// disagree about where literals and comments start, so a directive counts only
// if some reading puts it in a comment and none puts it inside quotes.
func parseIgnoreDirective(sql string) (ignoreAll bool, ignored map[string]bool) {
	if !containsFold(sql, "sqlguard:ignore") {
		return false, nil
	}
	marks := markSQL(sql, DialectUnknown)
	for i := 0; i < len(sql); {
		j := i
		for j < len(sql) && isCommentOnly(marks[j]) {
			j++
		}
		for _, m := range ignoreTokenRe.FindAllStringSubmatch(sql[i:j], -1) {
			list := strings.TrimSpace(m[1])
			if list == "" {
				return true, nil
			}
			if ignored == nil {
				ignored = make(map[string]bool)
			}
			for name := range strings.SplitSeq(list, ",") {
				if name = strings.TrimSpace(name); name != "" {
					ignored[name] = true
				}
			}
		}
		i = j + 1
	}
	return false, ignored
}

// isCommentOnly reports whether a byte with marks m is in a comment under some
// reading and in quotes under none.
func isCommentOnly(m byte) bool {
	return (isComment(m) || m&markHashComment != 0) && m&(markLiteral|markName) == 0
}

// ParseIgnoreComment parses the text of a single comment for a
// sqlguard:ignore directive. It is used by the static scanner to honor
// `// sqlguard:ignore` / `// sqlguard:ignore:rule-a,rule-b` annotations in Go
// source. found reports whether a directive was present; all is true for a
// bare directive (suppress every rule); rules holds the named rules
// otherwise.
func ParseIgnoreComment(text string) (all bool, rules map[string]bool, found bool) {
	m := ignoreTokenRe.FindStringSubmatch(text)
	if m == nil {
		return false, nil, false
	}
	list := strings.TrimSpace(m[1])
	if list == "" {
		return true, nil, true
	}
	rules = make(map[string]bool)
	for name := range strings.SplitSeq(list, ",") {
		if name = strings.TrimSpace(name); name != "" {
			rules[name] = true
		}
	}
	return false, rules, true
}

// containsFold is a case-insensitive strings.Contains for an ASCII needle that
// does not allocate; it runs on every analyzed query.
func containsFold(s, needle string) bool {
	for i := 0; i+len(needle) <= len(s); i++ {
		if s[i]|0x20 == needle[0] && strings.EqualFold(s[i:i+len(needle)], needle) {
			return true
		}
	}
	return false
}
