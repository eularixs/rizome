package app

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"

	"github.com/eularixs/rizome/internal/core/model"
	"github.com/eularixs/rizome/internal/core/profile"
	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/hashicorp/hcl/v2/hclwrite"
	"github.com/zclconf/go-cty/cty"
)

// CodeUnknownRevision is a profile revision that Git history does not have.
const CodeUnknownRevision = "UNKNOWN_REVISION"

// RollbackResult is rizome profile rollback.
type RollbackResult struct {
	Profile  string `json:"profile"`
	File     string `json:"file"`
	Restored int    `json:"restored_revision"`
	Revision int    `json:"revision"`
}

// RollbackProfile writes back the selection of an earlier revision (PF-5).
func (p *Project) RollbackProfile(name string, revision int) (*RollbackResult, model.Errors) {
	all, err := profile.Load(os.DirFS(p.Dir), p.Cfg.Project.ProfilesDir)
	if err != nil {
		return nil, Fail(CodeFiles, err.Error(), "fix the profile file")
	}
	cur := all[name]
	if cur == nil {
		return nil, Fail(profile.CodeUnknownProfile, "profile "+name+" does not exist", "check profiles/")
	}
	if p.Repo == nil || !p.Repo.HasHead() {
		return nil, Fail(CodeGit, "no Git history to take the revision from", "commit first (git commit)")
	}
	var old []byte
	var oldFile string
	err = p.Repo.History(p.Cfg.Project.ProfilesDir, func(fsys fs.FS) bool {
		past, err := profile.Load(fsys, p.Cfg.Project.ProfilesDir)
		if err != nil || past[name] == nil || past[name].Revision != revision {
			return false
		}
		oldFile = past[name].File
		old, err = fs.ReadFile(fsys, oldFile)
		return err == nil
	})
	if err != nil {
		return nil, Fail(CodeGit, err.Error(), "")
	}
	if old == nil {
		return nil, Fail(CodeUnknownRevision, fmt.Sprintf("profile %s has no revision %d in Git history", name, revision), "git log -p -- "+cur.File)
	}
	file := filepath.Join(p.Dir, filepath.FromSlash(cur.File))
	src, err := os.ReadFile(file)
	if err != nil {
		return nil, Fail(CodeFiles, err.Error(), "")
	}
	now, diags := hclwrite.ParseConfig(openBlock(src, cur.File, name), cur.File, hcl.InitialPos)
	then, more := hclwrite.ParseConfig(old, oldFile, hcl.InitialPos)
	if diags = append(diags, more...); diags.HasErrors() {
		return nil, Fail(CodeFiles, diags.Error(), "fix the profile file")
	}
	body := now.Body().FirstMatchingBlock("profile", []string{name}).Body()
	was := then.Body().FirstMatchingBlock("profile", []string{name}).Body()
	for _, attr := range []string{"extends", "features", "nodes", "exclude"} {
		if a := was.GetAttribute(attr); a != nil {
			body.SetAttributeRaw(attr, a.Expr().BuildTokens(nil))
		} else {
			body.RemoveAttribute(attr)
		}
	}
	body.SetAttributeValue("revision", cty.NumberIntVal(int64(cur.Revision+1)))
	if err := os.WriteFile(file, hclwrite.Format(now.Bytes()), 0o644); err != nil {
		return nil, Fail(CodeFiles, err.Error(), "")
	}
	return &RollbackResult{Profile: name, File: cur.File, Restored: revision, Revision: cur.Revision + 1}, nil
}

func openBlock(src []byte, file, name string) []byte {
	f, diags := hclsyntax.ParseConfig(src, file, hcl.InitialPos)
	if diags.HasErrors() {
		return src
	}
	for _, b := range f.Body.(*hclsyntax.Body).Blocks {
		open, end := b.OpenBraceRange, b.CloseBraceRange
		if b.Type == "profile" && slices.Equal(b.Labels, []string{name}) && open.Start.Line == end.Start.Line {
			return slices.Concat(src[:open.End.Byte], []byte("\n"), src[open.End.Byte:end.Start.Byte], []byte("\n"), src[end.Start.Byte:])
		}
	}
	return src
}
