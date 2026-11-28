package focus

import (
	"strings"
	"testing"
)

const fieldKind = "kind"

func TestMatch(t *testing.T) {
	bumblebee := map[string][]string{"team": {"Bumblebee"}, "customer": {"Acme"}}
	cases := []struct {
		name   string
		focus  string
		fields map[string][]string
		want   bool
	}{
		{"empty focus matches everything", "", bumblebee, true},
		{"empty focus matches no fields", "", nil, true},
		{"one qualifier", "team:Bumblebee", bumblebee, true},
		{"case-insensitive value", "team:bumblebee", bumblebee, true},
		{"case-insensitive field", "Team:Bumblebee", bumblebee, true},
		{"other value", "team:Atlas", bumblebee, false},
		{"all qualifiers must hold", "team:Bumblebee customer:Acme", bumblebee, true},
		{"one qualifier fails", "team:Bumblebee customer:Globex", bumblebee, false},
		{"comma is or", "team:Atlas,Bumblebee", bumblebee, true},
		{"comma is or, none", "team:Atlas,Honeybadger", bumblebee, false},
		{"missing field", "kind:Bug", bumblebee, false},
		{"quoted value with spaces and emoji", `kind:"Bug 🐞"`, map[string][]string{fieldKind: {"Bug 🐞"}}, true},
		{"quoted value, other", `kind:"Bug 🐞"`, map[string][]string{fieldKind: {"Bug"}}, false},
		{"quoted values with a comma inside", `kind:"a, b",c`, map[string][]string{fieldKind: {"a, b"}}, true},
		{"negation holds", "-customer:Globex", bumblebee, true},
		{"negation fails", "-customer:Acme", bumblebee, false},
		{"negation on missing field holds", "-kind:Bug", bumblebee, true},
		{"has holds", "has:customer", bumblebee, true},
		{"has fails", "has:kind", bumblebee, false},
		{"no holds", "no:kind", bumblebee, true},
		{"no fails", "no:customer", bumblebee, false},
		{"blank value counts as none", "no:kind", map[string][]string{fieldKind: {" "}}, true},
		{"several values of one field", "label:urgent", map[string][]string{"label": {"bug", "urgent"}}, true},
		{"dashes in field names", "parent-issue:giantswarm/roadmap#123", map[string][]string{"parentIssue": {"giantswarm/roadmap#123"}}, true},
		{"underscores in field names", "parent_issue:x", map[string][]string{"parent-issue": {"X"}}, true},
		{"extra whitespace", "  team:Bumblebee   customer:Acme ", bumblebee, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f, err := Parse(c.focus)
			if err != nil {
				t.Fatalf("Parse(%q): %v", c.focus, err)
			}
			if got := f.Match(c.fields); got != c.want {
				t.Errorf("%q.Match(%v) = %t, want %t", c.focus, c.fields, got, c.want)
			}
		})
	}
}

func TestParseErrors(t *testing.T) {
	cases := []struct {
		focus string
		want  string
	}{
		{"bumblebee", "not a qualifier"},
		{":x", "not a qualifier"},
		{"team:", "empty value"},
		{"team:a,", "empty value"},
		{`kind:"Bug`, "unclosed quote"},
		{"has:a,b", "names one field"},
		{"-has:a", "can't be negated"},
	}
	for _, c := range cases {
		t.Run(c.focus, func(t *testing.T) {
			_, err := Parse(c.focus)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("Parse(%q) = %v, want an error containing %q", c.focus, err, c.want)
			}
		})
	}
}

func TestStringAndEmpty(t *testing.T) {
	f := MustParse("  team:Bumblebee ")
	if f.String() != "team:Bumblebee" || f.Empty() {
		t.Errorf("got %q, empty %t", f.String(), f.Empty())
	}
	if !MustParse("").Empty() || !(Filter{}).Empty() {
		t.Error("an empty focus is empty")
	}
}
