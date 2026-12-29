package app

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/eularixs/rizome/internal/config"
	"github.com/eularixs/rizome/internal/core/graph"
	"github.com/eularixs/rizome/internal/core/model"
	"github.com/eularixs/rizome/internal/gitfs"
)

// Codes for check --worktrees.
const (
	CodeWorktreeOverlap    = "WORKTREE_OVERLAP"
	CodeWorktreeDependency = "WORKTREE_DEPENDENCY"
	CodeWorktreeUnreadable = "WORKTREE_UNREADABLE"
)

// WorktreeInfo is one worktree that check --worktrees compared.
type WorktreeInfo struct {
	Name    string `json:"name"`
	Path    string `json:"path"`
	Branch  string `json:"branch,omitempty"`
	Changes int    `json:"changes"`
}

// Overlap is a node two worktrees touch: both change it, or the first one
// changes or removes it and UsedBy, new in the second one, uses it.
type Overlap struct {
	Node      string   `json:"node"`
	Worktrees []string `json:"worktrees"`
	UsedBy    string   `json:"used_by,omitempty"`
}

type side struct {
	name    string
	tree    *graph.Tree
	changes map[string]graph.Change
}

func newSide(name string, tree *graph.Tree, changes []graph.Change) side {
	s := side{name: name, tree: tree, changes: map[string]graph.Change{}}
	for _, c := range changes {
		s.changes[c.ID] = c
	}
	return s
}

func (p *Project) checkWorktrees(ctx context.Context, b *Branch, r *CheckResult) model.Errors {
	if p.Repo == nil || !p.Repo.HasHead() {
		return Fail(CodeGit, "check --worktrees needs a Git repository with a commit", "git commit, then rizome check --worktrees")
	}
	tip, err := p.Repo.Resolve(b.Ref)
	if err != nil {
		return Fail(CodeGit, err.Error(), "fetch the ref, or set project.base in rizome.hcl")
	}
	list, err := p.Repo.Worktrees()
	if err != nil {
		return Fail(CodeGit, "cannot list the worktrees: "+err.Error(), "git worktree list")
	}
	names := map[string]int{}
	current := false
	for _, w := range list {
		names[w.Name]++
		current = current || w.Current
	}
	if !current {
		list = append(list, gitfs.Worktree{Name: filepath.Base(p.Repo.Root), Path: p.Repo.Root, Branch: p.Repo.Branch(), Current: true})
		names[filepath.Base(p.Repo.Root)]++
	}
	var sides []side
	for _, w := range list {
		if names[w.Name] > 1 && w.Path != "" {
			w.Name = w.Path
		}
		var s side
		var why error
		switch {
		case w.Current:
			s = newSide(w.Name, b.Cur.Tree, b.Changes)
		case w.Err != nil:
			why = w.Err
		default:
			s, why = p.worktreeSide(ctx, w, tip)
		}
		if why != nil {
			r.Warnings = append(r.Warnings, &model.Error{Code: CodeWorktreeUnreadable, Pos: model.Pos{File: w.Path},
				Msg: "worktree " + w.Name + " was not compared: " + why.Error(), Fix: "fix it there, or git worktree prune if it is gone"})
			continue
		}
		sides = append(sides, s)
		r.Worktrees = append(r.Worktrees, WorktreeInfo{Name: s.name, Path: w.Path, Branch: w.Branch, Changes: len(s.changes)})
	}
	slices.SortFunc(sides, func(a, b side) int { return strings.Compare(a.name, b.name) })
	slices.SortFunc(r.Worktrees, func(a, b WorktreeInfo) int { return strings.Compare(a.Name, b.Name) })
	r.Overlaps = overlaps(sides)
	for _, o := range r.Overlaps {
		r.Warnings = append(r.Warnings, overlapWarning(o, sides))
	}
	return nil
}

func (p *Project) worktreeSide(ctx context.Context, w gitfs.Worktree, tip [20]byte) (side, error) {
	src := Source{Name: "worktree " + w.Name, FS: os.DirFS(filepath.Join(w.Path, filepath.FromSlash(p.Repo.Rel)))}
	if _, err := fs.Stat(src.FS, config.FileName); err != nil {
		return side{}, fmt.Errorf("no %s in it", config.FileName)
	}
	mb, err := p.Repo.MergeBase(w.Head, tip)
	if err != nil {
		return side{}, err
	}
	at, errs := p.At(mb.String())
	if len(errs) > 0 {
		return side{}, errors.New(errs[0].Error())
	}
	base, errs := p.Load(ctx, at)
	if len(errs) > 0 {
		return side{}, errors.New("at its merge base: " + errs[0].Error())
	}
	cur, errs := p.Load(ctx, src)
	if len(errs) > 0 {
		return side{}, errors.New(errs[0].Error())
	}
	return newSide(w.Name, cur.Tree, graph.Diff(base.Tree, cur.Tree)), nil
}

func overlaps(sides []side) []Overlap {
	var out []Overlap
	for i, a := range sides {
		for _, b := range sides[i+1:] {
			for id, ch := range a.changes {
				if other, ok := b.changes[id]; ok && other.New != ch.New {
					out = append(out, Overlap{Node: id, Worktrees: []string{a.name, b.name}})
				}
			}
		}
	}
	for i, a := range sides {
		for j, b := range sides {
			if i == j {
				continue
			}
			for id, ch := range b.changes {
				n := b.tree.Nodes[id]
				if ch.Op != "created" || n == nil {
					continue
				}
				uses := slices.Clone(n.Uses)
				if n.Parent != "" && !slices.Contains(uses, n.Parent) {
					uses = append(uses, n.Parent)
				}
				for _, u := range uses {
					theirs, ok := a.changes[u]
					if _, mine := b.changes[u]; ok && !mine && theirs.Op != "created" {
						out = append(out, Overlap{Node: u, Worktrees: []string{a.name, b.name}, UsedBy: id})
					}
				}
			}
		}
	}
	slices.SortFunc(out, func(a, b Overlap) int {
		return strings.Compare(a.Node+"\x00"+strings.Join(a.Worktrees, "\x00")+"\x00"+a.UsedBy,
			b.Node+"\x00"+strings.Join(b.Worktrees, "\x00")+"\x00"+b.UsedBy)
	})
	return out
}

func overlapWarning(o Overlap, sides []side) *model.Error {
	a, b := o.Worktrees[0], o.Worktrees[1]
	if o.UsedBy == "" {
		return &model.Error{Code: CodeWorktreeOverlap, Node: o.Node, Msg: a + " and " + b + " both changed " + o.Node,
			Fix: "agree on one definition before pushing; whoever merges second rebases and resolves it"}
	}
	verb := "changes"
	for _, s := range sides {
		if s.name == a && s.changes[o.Node].Op == "removed" {
			verb = "removes"
		}
	}
	return &model.Error{Code: CodeWorktreeDependency, Node: o.Node,
		Msg: fmt.Sprintf("%s %s %s, which the new %s in %s uses", a, verb, o.Node, o.UsedBy, b),
		Fix: "agree on the order: merge one, rebase the other, then rizome check"}
}
