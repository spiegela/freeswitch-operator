// Package siproute is how Kamailio picks a SIPRoute rule for a call, from the route htable the operator renders: the
// keys the table holds, the walk route[SIPROUTE] in kamailio.cfg.tmpl makes over them, and the rewrite a rule's
// dialplan entry makes. The controller renders with the key functions; `kubectl sip route` answers "which route
// would this call take" with Lookup and Rewrite over the tables the operator wrote.
package siproute

import (
	"fmt"
	"regexp"
	"strings"
)

// AnyPeer is the scope of a match without fromPeer.
const AnyPeer = "*"

// MaxPrefix is the longest prefix the walk tries, as the API allows (a + and 15 digits).
const MaxPrefix = 16

// UserKey is the key of an exact user match; scope is a Peer's name or AnyPeer.
func UserKey(scope, user string) string { return "in::" + scope + "::u::" + user }

// PrefixKey is the key of a number prefix match.
func PrefixKey(scope, prefix string) string { return "in::" + scope + "::p::" + prefix }

// RuleKey is the key of one of a rule's settings: ds (the ds_select_routes rule string), reject and reason, dp (its
// dialplan ID), h::<n> (a header line).
func RuleKey(id, field string) string { return "r::" + id + "::" + field }

// Lookup returns the rule the table gives a call to user from peer ("" for a source with no tag), and the key that
// picked it: an exact user from the peer, then from any; then each prefix, longest first, from the peer, then from
// any. That order is the API's precedence; which route holds a key was settled when the table was rendered.
func Lookup(table map[string]string, peer, user string) (id, key string, ok bool) {
	if user == "" {
		return "", "", false
	}
	var scopes []string
	if peer != "" {
		scopes = append(scopes, peer)
	}
	scopes = append(scopes, AnyPeer)
	for _, s := range scopes {
		if id, ok := table[UserKey(s, user)]; ok {
			return id, UserKey(s, user), true
		}
	}
	for n := min(len(user), MaxPrefix); n > 0; n-- {
		for _, s := range scopes {
			if id, ok := table[PrefixKey(s, user[:n])]; ok {
				return id, PrefixKey(s, user[:n]), true
			}
		}
	}
	return "", "", false
}

// Replacement turns a dialplan replacement (\1 to \9 for groups) into Go's template syntax, for regexp.Expand.
func Replacement(repl string) string {
	var b strings.Builder
	for i := 0; i < len(repl); i++ {
		switch c := repl[i]; {
		case c == '\\' && i+1 < len(repl) && repl[i+1] >= '0' && repl[i+1] <= '9':
			b.WriteString("${" + string(repl[i+1]) + "}")
			i++
		case c == '$':
			b.WriteString("$$")
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}

// Groups is the highest group a dialplan replacement names (\N), or 0.
func Groups(repl string) int {
	most := 0
	for i := 0; i+1 < len(repl); i++ {
		if repl[i] == '\\' && repl[i+1] >= '0' && repl[i+1] <= '9' {
			most = max(most, int(repl[i+1]-'0'))
			i++
		}
	}
	return most
}

// Rewrite is what the dialplan module makes of user with this rule: the replacement, its groups filled from the
// match, in place of the whole number; a number the regex doesn't match is unchanged.
func Rewrite(regex, repl, user string) (string, error) {
	re, err := regexp.Compile(regex)
	if err != nil {
		return "", err
	}
	if g := Groups(repl); g > re.NumSubexp() {
		return "", fmt.Errorf("replacement names group %d; the regex has %d", g, re.NumSubexp())
	}
	m := re.FindStringSubmatchIndex(user)
	if m == nil {
		return user, nil
	}
	return string(re.ExpandString(nil, Replacement(repl), user, m)), nil
}

// ParseDBText reads a db_text table: its rows, each split on unescaped colons and unescaped. The header is left out.
func ParseDBText(content string) [][]string {
	var rows [][]string
	for i, line := range strings.Split(content, "\n") {
		if i == 0 || line == "" {
			continue
		}
		var row []string
		var cur strings.Builder
		for j := 0; j < len(line); j++ {
			switch {
			case line[j] == '\\' && j+1 < len(line):
				j++
				cur.WriteByte(line[j])
			case line[j] == ':':
				row = append(row, cur.String())
				cur.Reset()
			default:
				cur.WriteByte(line[j])
			}
		}
		rows = append(rows, append(row, cur.String()))
	}
	return rows
}

// ParseHTable reads a db_text htable (id, key_name, key_type, value_type, key_value, expires) into its entries.
func ParseHTable(content string) map[string]string {
	out := map[string]string{}
	for _, r := range ParseDBText(content) {
		if len(r) >= 5 {
			out[r[1]] = r[4]
		}
	}
	return out
}

// DialplanRule is one dialplan row's regex and replacement.
type DialplanRule struct{ Regex, Replacement string }

// ParseDialplan reads a db_text dialplan table into its rules by dpid.
func ParseDialplan(content string) map[string]DialplanRule {
	out := map[string]DialplanRule{}
	for _, r := range ParseDBText(content) {
		if len(r) >= 8 {
			out[r[1]] = DialplanRule{Regex: r[6], Replacement: r[7]}
		}
	}
	return out
}
