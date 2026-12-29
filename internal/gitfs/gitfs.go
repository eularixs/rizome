// Package gitfs reads a project's files at any Git ref without a checkout.
package gitfs

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing/fstest"

	git "github.com/go-git/go-git/v5"
	gitconfig "github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/storer"
)

// Repo is the Git repository holding a project.
type Repo struct {
	r    *git.Repository
	Root string // worktree root
	Rel  string // project dir relative to Root, slash-separated ("" = root)
}

// Open finds the repository containing projectDir. It returns nil, nil when
// the project is not in a Git repository.
func Open(projectDir string) (*Repo, error) {
	abs, err := filepath.Abs(projectDir)
	if err != nil {
		return nil, err
	}
	r, err := git.PlainOpenWithOptions(abs, &git.PlainOpenOptions{DetectDotGit: true, EnableDotGitCommonDir: true})
	if errors.Is(err, git.ErrRepositoryNotExists) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	wt, err := r.Worktree()
	if err != nil {
		return nil, err
	}
	root := wt.Filesystem.Root()
	rel, err := filepath.Rel(root, abs)
	if err != nil {
		return nil, err
	}
	rel = filepath.ToSlash(rel)
	if rel == "." {
		rel = ""
	}
	return &Repo{r: r, Root: root, Rel: rel}, nil
}

// Resolve turns a ref (branch, remote branch, tag, sha) into a commit.
func (g *Repo) Resolve(ref string) (plumbing.Hash, error) {
	for _, cand := range []string{ref, "refs/remotes/origin/" + ref, "refs/heads/" + ref} {
		if h, err := g.r.ResolveRevision(plumbing.Revision(cand)); err == nil {
			return *h, nil
		}
	}
	return plumbing.ZeroHash, fmt.Errorf("git ref %q not found", ref)
}

// HasHead reports whether HEAD points at a commit.
func (g *Repo) HasHead() bool {
	_, err := g.r.Head()
	return err == nil
}

// Head returns the HEAD commit.
func (g *Repo) Head() (plumbing.Hash, error) {
	h, err := g.r.Head()
	if err != nil {
		return plumbing.ZeroHash, err
	}
	return h.Hash(), nil
}

// Branch returns the current branch name ("" when detached).
func (g *Repo) Branch() string {
	h, err := g.r.Head()
	if err != nil || !h.Name().IsBranch() {
		return ""
	}
	return h.Name().Short()
}

// Upstream returns the tracking branch of the current branch, e.g. "origin/main".
func (g *Repo) Upstream() string {
	cfg, err := g.r.Config()
	if err != nil {
		return ""
	}
	b := cfg.Branches[g.Branch()]
	if b == nil || b.Remote == "" {
		return ""
	}
	return b.Remote + "/" + b.Merge.Short()
}

// MergeBase returns the best common ancestor of a and b.
func (g *Repo) MergeBase(a, b plumbing.Hash) (plumbing.Hash, error) {
	ca, err := g.r.CommitObject(a)
	if err != nil {
		return plumbing.ZeroHash, err
	}
	cb, err := g.r.CommitObject(b)
	if err != nil {
		return plumbing.ZeroHash, err
	}
	bases, err := ca.MergeBase(cb)
	if err != nil {
		return plumbing.ZeroHash, err
	}
	if len(bases) == 0 {
		return plumbing.ZeroHash, fmt.Errorf("no common ancestor between %s and %s", a.String()[:7], b.String()[:7])
	}
	return bases[0].Hash, nil
}

// FS returns the project directory as it is at commit c.
func (g *Repo) FS(c plumbing.Hash) (fs.FS, error) {
	commit, err := g.r.CommitObject(c)
	if err != nil {
		return nil, err
	}
	tree, err := commit.Tree()
	if err != nil {
		return nil, err
	}
	out := fstest.MapFS{}
	prefix := g.Rel
	if prefix != "" {
		prefix += "/"
	}
	err = tree.Files().ForEach(func(f *object.File) error {
		if !strings.HasPrefix(f.Name, prefix) {
			return nil
		}
		r, err := f.Reader()
		if err != nil {
			return err
		}
		defer r.Close()
		b, err := io.ReadAll(r)
		if err != nil {
			return err
		}
		out[path.Clean(strings.TrimPrefix(f.Name, prefix))] = &fstest.MapFile{Data: b, Mode: 0o644}
		return nil
	})
	return out, err
}

// History calls found with the files of the project folder dir as of each
// commit from HEAD, newest first, until it returns true.
func (g *Repo) History(dir string, found func(fs.FS) bool) error {
	head, err := g.Head()
	if err != nil {
		return err
	}
	log, err := g.r.Log(&git.LogOptions{From: head, Order: git.LogOrderCommitterTime})
	if err != nil {
		return err
	}
	seen := map[plumbing.Hash]bool{}
	err = log.ForEach(func(c *object.Commit) error {
		root, err := c.Tree()
		if err != nil {
			return err
		}
		tree, err := root.Tree(path.Join(g.Rel, dir))
		if errors.Is(err, object.ErrDirectoryNotFound) {
			return nil
		}
		if err != nil || seen[tree.Hash] {
			return err
		}
		seen[tree.Hash] = true
		out := fstest.MapFS{}
		err = tree.Files().ForEach(func(f *object.File) error {
			text, err := f.Contents()
			out[path.Join(dir, f.Name)] = &fstest.MapFile{Data: []byte(text), Mode: 0o644}
			return err
		})
		if err != nil {
			return err
		}
		if found(out) {
			return storer.ErrStop
		}
		return nil
	})
	if errors.Is(err, plumbing.ErrObjectNotFound) {
		return nil
	}
	return err
}

// Worktree is one checkout of the repository.
type Worktree struct {
	Name    string
	Path    string
	Branch  string
	Head    plumbing.Hash
	Current bool
	Err     error
}

// Worktrees lists the checkouts from Git's own files. It only reads them.
func (g *Repo) Worktrees() ([]Worktree, error) {
	common, err := g.commonDir()
	if err != nil {
		return nil, err
	}
	var out []Worktree
	if filepath.Base(common) == ".git" {
		out = append(out, g.worktree(filepath.Dir(common), common))
	}
	entries, err := os.ReadDir(filepath.Join(common, "worktrees"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	for _, e := range entries {
		admin := filepath.Join(common, "worktrees", e.Name())
		link, err := readPath(filepath.Join(admin, "gitdir"), "", admin)
		if err != nil {
			out = append(out, Worktree{Name: e.Name(), Err: err})
			continue
		}
		w := g.worktree(filepath.Dir(link), admin)
		w.Name = e.Name()
		out = append(out, w)
	}
	return out, nil
}

func (g *Repo) worktree(dir, admin string) Worktree {
	w := Worktree{Name: filepath.Base(dir), Path: dir, Current: samePath(dir, g.Root)}
	if _, w.Err = os.Stat(filepath.Join(dir, ".git")); w.Err != nil {
		return w
	}
	b, err := os.ReadFile(filepath.Join(admin, "HEAD"))
	if err != nil {
		w.Err = err
		return w
	}
	head := strings.TrimSpace(string(b))
	name, isRef := strings.CutPrefix(head, "ref: ")
	if !isRef {
		w.Head = plumbing.NewHash(head)
		return w
	}
	w.Branch = plumbing.ReferenceName(name).Short()
	ref, err := g.r.Reference(plumbing.ReferenceName(name), true)
	if err != nil {
		w.Err = fmt.Errorf("branch %s has no commit: %w", w.Branch, err)
		return w
	}
	w.Head = ref.Hash()
	return w
}

func (g *Repo) commonDir() (string, error) {
	dot := filepath.Join(g.Root, ".git")
	fi, err := os.Stat(dot)
	if err != nil {
		return "", err
	}
	if fi.IsDir() {
		return dot, nil
	}
	admin, err := readPath(dot, "gitdir: ", g.Root)
	if err != nil {
		return "", err
	}
	common, err := readPath(filepath.Join(admin, "commondir"), "", admin)
	if errors.Is(err, fs.ErrNotExist) {
		return admin, nil
	}
	return common, err
}

func readPath(file, prefix, base string) (string, error) {
	b, err := os.ReadFile(file)
	if err != nil {
		return "", err
	}
	p := filepath.FromSlash(strings.TrimPrefix(strings.TrimSpace(string(b)), prefix))
	if !filepath.IsAbs(p) {
		p = filepath.Join(base, p)
	}
	return filepath.Clean(p), nil
}

func samePath(a, b string) bool {
	x, errA := filepath.EvalSymlinks(a)
	y, errB := filepath.EvalSymlinks(b)
	return errA == nil && errB == nil && x == y
}

// User returns the configured user.name (or "").
func (g *Repo) User() string {
	cfg, err := g.r.ConfigScoped(gitconfig.SystemScope)
	if err != nil {
		return ""
	}
	return cfg.User.Name
}
