package app

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func repoProject(t *testing.T, sub string, files map[string]string) (string, string) {
	t.Helper()
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(tmp, "repo")
	dir := filepath.Join(root, sub)
	if _, errs := Init(InitOptions{Dir: dir}); len(errs) > 0 {
		t.Fatal(errs)
	}
	for name, text := range files {
		put(t, dir, name, text)
	}
	gitIn(t, root, "init", "-b", "main")
	gitIn(t, root, "add", "-A")
	gitIn(t, root, "commit", "-m", "base")
	return tmp, root
}

func TestCheckWorktrees(t *testing.T) {
	ctx := context.Background()
	tmp, root := repoProject(t, "db", map[string]string{
		"schema/account.sql": "CREATE TABLE account (id int, email text, nick text);\n",
		"schema/view.sql":    "CREATE VIEW account_view AS SELECT id, email FROM account;\n",
	})
	wt := func(name string) string {
		gitIn(t, root, "worktree", "add", "-b", name, filepath.Join(tmp, name))
		return filepath.Join(tmp, name, "db")
	}
	a3, a4, a5, a6, a7, broken, gone := wt("agent-3"), wt("agent-4"), wt("agent-5"), wt("agent-6"), wt("agent-7"), wt("broken"), wt("gone")

	same := "CREATE VIEW account_view AS SELECT id, email FROM account WHERE id > 0;\n"
	put(t, a3, "schema/view.sql", same)
	gitIn(t, a3, "commit", "-am", "view")
	put(t, a7, "schema/view.sql", same)
	put(t, a5, "schema/view.sql", "CREATE VIEW account_view AS SELECT id, email, nick FROM account;\n")
	put(t, a4, "schema/account.sql", "CREATE TABLE account (id int, email text);\n")
	put(t, a6, "schema/nick.sql", "CREATE VIEW nick_view AS SELECT nick FROM account;\n")
	put(t, broken, "schema/view.sql", "CREATE VIEW account_view AS SELECT nope FROM account;\n")
	if err := os.RemoveAll(filepath.Dir(gone)); err != nil {
		t.Fatal(err)
	}

	p := opened(t, filepath.Join(root, "db"))
	r, errs := p.Check(ctx, CheckOptions{Worktrees: true, NoPlan: true})
	if len(errs) > 0 || len(r.Errors) > 0 {
		t.Fatal(errs, r.Errors)
	}
	view, nick := "view:public.account_view", "column:public.account.nick"
	want := []Overlap{
		{Node: nick, Worktrees: []string{"agent-4", "agent-6"}, UsedBy: "view:public.nick_view"},
		{Node: view, Worktrees: []string{"agent-3", "agent-5"}},
		{Node: view, Worktrees: []string{"agent-5", "agent-7"}},
	}
	if !reflect.DeepEqual(r.Overlaps, want) {
		t.Fatalf("overlaps: %+v", r.Overlaps)
	}
	var names []string
	for _, w := range r.Worktrees {
		names = append(names, w.Name)
	}
	if strings.Join(names, ",") != "agent-3,agent-4,agent-5,agent-6,agent-7,repo" {
		t.Fatalf("worktrees: %v", names)
	}
	var msgs []string
	for _, w := range r.Warnings {
		if w.Code == CodeWorktreeUnreadable || w.Code == CodeWorktreeOverlap || w.Code == CodeWorktreeDependency {
			msgs = append(msgs, w.Code+" "+w.Msg)
		}
	}
	all := strings.Join(msgs, "\n")
	for _, s := range []string{
		"WORKTREE_UNREADABLE worktree broken was not compared",
		"WORKTREE_UNREADABLE worktree gone was not compared",
		"WORKTREE_OVERLAP agent-3 and agent-5 both changed view:public.account_view",
		"WORKTREE_DEPENDENCY agent-4 removes column:public.account.nick, which the new view:public.nick_view in agent-6 uses",
	} {
		if !strings.Contains(all, s) {
			t.Errorf("missing %q in\n%s", s, all)
		}
	}
	for _, d := range []string{a3, a4, a5, a6, a7, broken} {
		if _, err := os.Stat(filepath.Join(d, ".rizome")); err == nil {
			t.Errorf("wrote a cache in %s", d)
		}
	}

	from := opened(t, a5)
	r, errs = from.Check(ctx, CheckOptions{Worktrees: true, NoPlan: true})
	if len(errs) > 0 || !reflect.DeepEqual(r.Overlaps, want) {
		t.Fatalf("from a linked worktree: %v %+v", errs, r.Overlaps)
	}
}
