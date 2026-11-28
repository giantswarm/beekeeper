// Package focus parses a runner's focus, a board filter in GitHub's syntax
// such as `team:Bumblebee customer:Acme` or `kind:"Bug 🐞"`, and matches it
// against the fields a task carries.
//
// A filter is a list of qualifiers, all of which must hold:
//
//   - `field:value` holds when the field has the value. `field:a,b` holds
//     when it has either. Values may be quoted: `kind:"Bug 🐞"`.
//   - `-field:value` holds when the field has none of the values.
//   - `has:field` holds when the field has a value, `no:field` when it has
//     none.
//
// Field names and values compare without regard to case, and a field name
// ignores dashes, underscores and spaces, so `parent-issue` and
// `parentIssue` are one field. Nothing about a field is hard-coded.
package focus

import (
	"fmt"
	"strings"
	"unicode"
)

// Filter is a parsed focus. The zero Filter matches every task.
type Filter struct {
	source string
	terms  []term
}

type termKind int

const (
	termValue termKind = iota
	termHas
	termNo
)

type term struct {
	kind   termKind
	field  string
	values []string
	negate bool
}

// Parse parses a focus. An empty focus matches every task.
func Parse(s string) (Filter, error) {
	f := Filter{source: strings.TrimSpace(s)}
	tokens, err := split(f.source)
	if err != nil {
		return Filter{}, err
	}
	for _, tok := range tokens {
		t, err := parseTerm(tok)
		if err != nil {
			return Filter{}, err
		}
		f.terms = append(f.terms, t)
	}
	return f, nil
}

// MustParse is Parse for focuses known to be valid, such as in tests.
func MustParse(s string) Filter {
	f, err := Parse(s)
	if err != nil {
		panic(err)
	}
	return f
}

// String returns the focus as it was written.
func (f Filter) String() string { return f.source }

// Empty reports whether the filter matches every task.
func (f Filter) Empty() bool { return len(f.terms) == 0 }

// Match reports whether a task with these fields is in focus.
func (f Filter) Match(fields map[string][]string) bool {
	norm := make(map[string][]string, len(fields))
	for k, vs := range fields {
		key := normalizeField(k)
		for _, v := range vs {
			if v = strings.TrimSpace(v); v != "" {
				norm[key] = append(norm[key], strings.ToLower(v))
			}
		}
	}
	for _, t := range f.terms {
		if !t.match(norm) {
			return false
		}
	}
	return true
}

func (t term) match(fields map[string][]string) bool {
	have := fields[t.field]
	switch t.kind {
	case termHas:
		return len(have) > 0
	case termNo:
		return len(have) == 0
	}
	found := false
	for _, want := range t.values {
		for _, v := range have {
			if v == want {
				found = true
			}
		}
	}
	return found != t.negate
}

func parseTerm(tok string) (term, error) {
	t := term{}
	if strings.HasPrefix(tok, "-") {
		t.negate = true
		tok = tok[1:]
	}
	field, rest, ok := strings.Cut(tok, ":")
	if !ok || field == "" {
		return term{}, fmt.Errorf("focus term %q is not a qualifier: write field:value", tok)
	}
	values, err := splitValues(rest)
	if err != nil {
		return term{}, fmt.Errorf("focus term %q: %w", tok, err)
	}
	switch strings.ToLower(field) {
	case "has", "no":
		if len(values) != 1 {
			return term{}, fmt.Errorf("focus term %q names one field", tok)
		}
		if t.negate {
			return term{}, fmt.Errorf("focus term %q can't be negated: use has:field or no:field instead", tok)
		}
		t.kind = termHas
		if strings.EqualFold(field, "no") {
			t.kind = termNo
		}
		t.field = normalizeField(values[0])
		return t, nil
	}
	t.field = normalizeField(field)
	for _, v := range values {
		t.values = append(t.values, strings.ToLower(v))
	}
	return t, nil
}

// split cuts a focus at whitespace outside quotes.
func split(s string) ([]string, error) {
	var tokens []string
	var cur strings.Builder
	quoted := false
	for _, r := range s {
		switch {
		case r == '"':
			quoted = !quoted
			cur.WriteRune(r)
		case unicode.IsSpace(r) && !quoted:
			if cur.Len() > 0 {
				tokens = append(tokens, cur.String())
				cur.Reset()
			}
		default:
			cur.WriteRune(r)
		}
	}
	if quoted {
		return nil, fmt.Errorf("focus %q has an unclosed quote", s)
	}
	if cur.Len() > 0 {
		tokens = append(tokens, cur.String())
	}
	return tokens, nil
}

// splitValues cuts a qualifier's values at commas outside quotes and drops
// the quotes.
func splitValues(s string) ([]string, error) {
	var values []string
	var cur strings.Builder
	quoted := false
	flush := func() error {
		v := strings.TrimSpace(cur.String())
		if v == "" {
			return fmt.Errorf("empty value")
		}
		values = append(values, v)
		cur.Reset()
		return nil
	}
	for _, r := range s {
		switch {
		case r == '"':
			quoted = !quoted
		case r == ',' && !quoted:
			if err := flush(); err != nil {
				return nil, err
			}
		default:
			cur.WriteRune(r)
		}
	}
	if err := flush(); err != nil {
		return nil, err
	}
	return values, nil
}

func normalizeField(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '-' || r == '_' || unicode.IsSpace(r) {
			return -1
		}
		return unicode.ToLower(r)
	}, s)
}
