package model

import (
	"slices"
	"testing"
)

func comments(lines ...string) []Comment {
	out := make([]Comment, len(lines))
	for i, l := range lines {
		out[i] = Comment{Text: l, Pos: Pos{File: "f.sql", Line: i + 1}}
	}
	return out
}

func TestParseAnnotations(t *testing.T) {
	anns, errs := ParseAnnotations(comments(
		" plain comment",
		" @engine:feature billing",
		" @rizome:requires SELECT 'a' || 'b' = 'ab'",
		"   | concat works",
		" @rizome:uses function:public.f(integer,text), column:public.t.c",
	))
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	n := &Node{ID: "index:public.x", Kind: KindIndex}
	if errs := Apply(n, anns, TargetStatement); len(errs) != 0 {
		t.Fatal(errs)
	}
	if n.Feature != "billing" {
		t.Errorf("feature = %q", n.Feature)
	}
	want := Requirement{SQL: "SELECT 'a' || 'b' = 'ab'", Message: "concat works"}
	if len(n.Requires) != 1 || n.Requires[0] != want {
		t.Errorf("requires = %+v", n.Requires)
	}
	if !slices.Equal(n.Uses, []string{"function:public.f(integer,text)", "column:public.t.c"}) {
		t.Errorf("uses = %v", n.Uses)
	}
}

func TestAnnotationErrors(t *testing.T) {
	cases := []struct {
		line   string
		kind   Kind
		target Target
		code   string
	}{
		{" @rizome:colour red", KindTable, TargetStatement, CodeUnknownAnnotation},
		{" @rizome:assert SELECT true", KindTable, TargetStatement, CodeBadAnnotation},
		{" @rizome:assert SELECT true | x", KindColumn, TargetElement, CodeMisplacedAnnotation},
		{" @rizome:renamed-from view:public.a", KindView, TargetStatement, CodeMisplacedAnnotation},
		{" @rizome:renamed-from index:public.a", KindIndex, TargetStatement, CodeMisplacedAnnotation},
		{" @rizome:renamed-from constraint:public.t.a", KindConstraint, TargetElement, CodeMisplacedAnnotation},
		{" @rizome:renamed-from column:public.t.a", KindTable, TargetStatement, CodeBadAnnotation},
		{" @rizome:renamed-from table:other.a", KindTable, TargetStatement, CodeBadAnnotation},
		{" @rizome:renamed-from table:public.a.b", KindTable, TargetStatement, CodeBadAnnotation},
		{" @rizome:renamed-from column:public.a", KindColumn, TargetElement, CodeBadAnnotation},
		{" @rizome:renamed-from a", KindTable, TargetStatement, CodeBadAnnotation},
		{" @rizome:Feature x", KindTable, TargetStatement, CodeBadAnnotation},
		{" @rizome:online", KindTable, TargetStatement, CodeMisplacedAnnotation},
		{" @rizome:online now", KindIndex, TargetStatement, CodeBadAnnotation},
		{" @rizome:requires SELECT 1", KindTable, TargetStatement, CodeBadAnnotation},
		{" @rizome:uses account.email", KindView, TargetStatement, CodeBadAnnotation},
		{" @rizome:uses table:public.t", KindColumn, TargetElement, CodeMisplacedAnnotation},
		{" @rizome:feature two words", KindTable, TargetStatement, CodeBadAnnotation},
	}
	for _, c := range cases {
		anns, errs := ParseAnnotations(comments(c.line))
		if len(errs) == 0 {
			errs = Apply(&Node{ID: string(c.kind) + ":public.x", Kind: c.kind, Schema: "public"}, anns, c.target)
		}
		if len(errs) != 1 || errs[0].Code != c.code || errs[0].Pos.Line != 1 {
			t.Errorf("%q: got %v, want one %s at line 1", c.line, errs, c.code)
		}
	}
}

func TestDuplicateFeature(t *testing.T) {
	anns, _ := ParseAnnotations(comments(" @rizome:feature a", " @rizome:feature b"))
	errs := Apply(&Node{ID: "table:public.t", Kind: KindTable}, anns, TargetStatement)
	if len(errs) != 1 || errs[0].Code != CodeBadAnnotation || errs[0].Pos.Line != 2 {
		t.Fatal(errs)
	}
}

func TestParseID(t *testing.T) {
	for id, ok := range map[string]bool{
		"column:public.account.email":     true,
		"function:public.f(integer,text)": true,
		"fk:public.invoice.invoice_fk":    true,
		"widget:public.x":                 false,
		"table:account":                   false,
		"table:public.":                   false,
	} {
		if _, got := ParseID(id); got != ok {
			t.Errorf("ParseID(%q) = %v", id, got)
		}
	}
}
