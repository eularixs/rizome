package app

import (
	"context"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/eularixs/rizome/adapters/postgres"
	"github.com/eularixs/rizome/internal/core/hclfile"
	"github.com/eularixs/rizome/internal/core/model"
)

// Statuses of a database after rizome product install.
const (
	StatusInstalled = "installed"
	StatusAlready   = "already_installed"
	StatusFailed    = "failed"
	StatusUntouched = "untouched"
)

var databaseName = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// ProductRelease pins one version per database of a product.
type ProductRelease struct {
	Product   string            `hcl:"name,label"`
	Release   string            `hcl:"release"`
	Databases []ProductDatabase `hcl:"database,block"`
}

// ProductDatabase is one database of a product release.
type ProductDatabase struct {
	Name    string `hcl:"name,label"`
	Bundle  string `hcl:"bundle"`
	Version string `hcl:"version"`
}

// ProductOptions configure rizome product install.
type ProductOptions struct {
	Release      string
	Dir          string
	DBs          []string
	PubKey       string
	AllowHazards []string
	Log          io.Writer
	Prepare      func(*Project)
}

// ProductResult is rizome product install.
type ProductResult struct {
	Product   string           `json:"product"`
	Release   string           `json:"release"`
	File      string           `json:"file"`
	Installed bool             `json:"installed"`
	Databases []*ProductStatus `json:"databases"`
	Errors    model.Errors     `json:"-"`
}

// ProductStatus is one database of a ProductResult.
type ProductStatus struct {
	Name    string      `json:"name"`
	Version string      `json:"version"`
	Status  string      `json:"status"`
	Check   *PlanResult `json:"check,omitempty"`
}

type productTarget struct {
	ProductDatabase
	url, key string
	project  *Project
	desired  *Desired
	target   *postgres.Target
	session  *postgres.Session
	status   *ProductStatus
}

// ProductInstall installs a product release. Every database is locked and
// checked before any of them changes; then they are applied in file order.
func ProductInstall(ctx context.Context, o ProductOptions) (*ProductResult, model.Errors) {
	file, rel, errs := loadProductRelease(o.Dir, o.Release)
	if len(errs) > 0 {
		return nil, errs
	}
	targets, errs := productTargets(rel, o.DBs)
	if len(errs) > 0 {
		return nil, errs
	}
	for _, t := range targets {
		e := t.load(ctx, filepath.Dir(file), o)
		errs = append(errs, prefix(e, t.Name+": ")...)
	}
	if len(errs) > 0 {
		return nil, errs
	}

	locking := slices.Clone(targets)
	slices.SortFunc(locking, func(a, b *productTarget) int { return strings.Compare(a.key, b.key) })
	defer func() {
		for _, t := range targets {
			if t.session != nil {
				t.session.Unlock()
			}
			if t.target != nil {
				t.target.Close()
			}
		}
	}()
	for _, t := range locking {
		if errs := t.lock(ctx); len(errs) > 0 {
			return nil, prefix(errs, t.Name+": ")
		}
	}

	res := &ProductResult{Product: rel.Product, Release: rel.Release, File: file}
	for _, t := range targets {
		t.status = &ProductStatus{Name: t.Name, Version: t.Version, Status: StatusUntouched}
		res.Databases = append(res.Databases, t.status)
		pr, e := t.project.planOn(ctx, t.target, PlanOptions{DB: t.Name, AllowHazards: o.AllowHazards, BatchDelay: 100 * time.Millisecond}, t.desired)
		if len(e) > 0 {
			errs = append(errs, prefix(e, t.Name+": ")...)
			continue
		}
		res.Errors = append(res.Errors, prefix(pr.Errors, t.Name+": ")...)
		res.Errors = append(res.Errors, prefix(pr.Warnings, t.Name+": ")...)
		pr.Errors, pr.Warnings = nil, nil
		t.status.Check = pr
		if pr.Current.Version == t.desired.Version && pr.Current.Snapshot == t.desired.Snapshot && pr.Plan.Empty() && len(pr.Changes) == 0 {
			t.status.Status = StatusAlready
		}
	}
	if len(errs) > 0 {
		return nil, append(errs, res.Errors...)
	}
	if len(res.Errors) > 0 {
		return res, nil
	}

	command := "rizome product install " + rel.Product + "/" + rel.Release
	for _, t := range targets {
		if t.status.Status == StatusAlready {
			continue
		}
		if err := t.project.execute(ctx, t.target, t.session, t.desired, t.status.Check, command+" ("+t.Name+")"); err != nil {
			t.status.Status = StatusFailed
			res.Errors = append(res.Errors, &model.Error{Code: CodeApplyFailed, Msg: t.Name + ": " + err.Error() + "; " + summary(res.Databases),
				Fix: "fix the cause, then run the same rizome product install again; installed databases are left as they are"})
			return res, nil
		}
		t.status.Status = StatusInstalled
	}
	res.Installed = true
	return res, nil
}

func summary(dbs []*ProductStatus) string {
	names := map[string][]string{}
	for _, d := range dbs {
		s := d.Status
		if s == StatusAlready {
			s = StatusInstalled
		}
		names[s] = append(names[s], d.Name)
	}
	var out []string
	for _, s := range []string{StatusInstalled, StatusFailed, StatusUntouched} {
		list := "none"
		if len(names[s]) > 0 {
			list = strings.Join(names[s], ", ")
		}
		out = append(out, s+": "+list)
	}
	return strings.Join(out, "; ")
}

func loadProductRelease(dir, arg string) (string, *ProductRelease, model.Errors) {
	abs := func(f string) string {
		if filepath.IsAbs(f) {
			return f
		}
		return filepath.Join(dir, f)
	}
	file, byName := abs(arg), false
	if st, err := os.Stat(file); err != nil || st.IsDir() {
		parts := strings.Split(arg, "/")
		if len(parts) != 2 || !databaseName.MatchString(parts[0]) || parts[1] == "" || strings.HasSuffix(arg, ".hcl") {
			return "", nil, Fail(CodeFiles, "no product release file "+arg, "pass a file, or <product>/<release> for products/<product>/<release>.hcl")
		}
		file, byName = abs(filepath.Join("products", parts[0], parts[1]+".hcl")), true
	}
	b, err := os.ReadFile(file)
	if err != nil {
		return "", nil, Fail(CodeFiles, err.Error(), "pass a file, or <product>/<release> for products/<product>/<release>.hcl")
	}
	var f struct {
		Products []ProductRelease `hcl:"product,block"`
	}
	bad := func(msg string) (string, *ProductRelease, model.Errors) {
		return "", nil, Fail(CodeFiles, file+": "+msg, "fix the product release file")
	}
	if err := hclfile.Decode(file, b, &f); err != nil {
		return bad(err.Error())
	}
	if len(f.Products) != 1 {
		return bad("want exactly one product block")
	}
	r := &f.Products[0]
	if byName && r.Product+"/"+r.Release != arg {
		return bad("the file declares " + r.Product + "/" + r.Release + ", not " + arg)
	}
	if r.Product == "" || r.Release == "" || len(r.Databases) == 0 {
		return bad("a product needs a name, a release and at least one database")
	}
	seen := map[string]bool{}
	for _, d := range r.Databases {
		if !databaseName.MatchString(d.Name) || seen[d.Name] {
			return bad("database names must be unique and use letters, digits, _ or -: " + d.Name)
		}
		if d.Bundle == "" || d.Version == "" {
			return bad("database " + d.Name + " needs a bundle and a version")
		}
		seen[d.Name] = true
	}
	return file, r, nil
}

func productTargets(rel *ProductRelease, dbs []string) ([]*productTarget, model.Errors) {
	urls := map[string]string{}
	var errs model.Errors
	fail := func(code, msg string) {
		errs = append(errs, &model.Error{Code: code, Msg: msg, Fix: "pass --db <database>=<postgres URL> once for every database in the release file"})
	}
	known := func(name string) bool {
		return slices.ContainsFunc(rel.Databases, func(d ProductDatabase) bool { return d.Name == name })
	}
	for i, v := range dbs {
		name, raw, ok := strings.Cut(v, "=")
		switch {
		case !ok || !databaseName.MatchString(name):
			fail(CodeBadInput, "--db number "+strconv.Itoa(i+1)+" is not <database>=<url>")
		case !known(name):
			fail(CodeNoTarget, "the release has no database "+name)
		case urls[name] != "":
			fail(CodeBadInput, "--db "+name+" is given twice")
		case !strings.Contains(raw, "://"):
			fail(CodeBadInput, "--db "+name+" needs a postgres:// URL")
		default:
			urls[name] = raw
		}
	}
	var out []*productTarget
	used := map[string]string{}
	for _, d := range rel.Databases {
		raw := urls[d.Name]
		if raw == "" {
			if !slices.ContainsFunc(dbs, func(v string) bool { return strings.HasPrefix(v, d.Name+"=") }) {
				fail(CodeBadInput, "no --db for database "+d.Name)
			}
			continue
		}
		u, err := url.Parse(raw)
		if err != nil {
			fail(CodeBadInput, "--db "+d.Name+": the URL does not parse (percent-encode special characters)")
			continue
		}
		key := u.Host + u.Path + "?" + u.Query().Get("host") + "/" + u.Query().Get("dbname")
		if other := used[key]; other != "" {
			fail(CodeBadInput, "--db "+other+" and --db "+d.Name+" point to the same database")
			continue
		}
		used[key] = d.Name
		out = append(out, &productTarget{ProductDatabase: d, url: raw, key: key})
	}
	return out, errs
}

func (t *productTarget) load(ctx context.Context, base string, o ProductOptions) model.Errors {
	dir := t.Bundle
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(base, dir)
	}
	m, errs := VerifyBundle(dir, o.PubKey)
	if len(errs) > 0 {
		return errs
	}
	if m.Version != t.Version {
		return Fail(CodeVersionPins, "the release pins "+t.Version+" but the bundle "+t.Bundle+" is "+m.Version,
			"point the database at the bundle of the pinned version")
	}
	if m.Files["rizome.hcl"] == "" {
		return Fail(CodeSignature, "bundle has no rizome.hcl", "do not install this bundle; ask the vendor for a new one")
	}
	p, errs := Open(dir, o.Log)
	if len(errs) > 0 {
		return errs
	}
	if o.Prepare != nil {
		o.Prepare(p)
	}
	t.project = p
	t.desired, errs = p.ResolveDesired(ctx, DesiredOptions{Bundle: dir, PubKey: o.PubKey})
	return errs
}

func (t *productTarget) lock(ctx context.Context) model.Errors {
	target, err := postgres.OpenTarget(ctx, t.url)
	if err != nil {
		return Fail(CodeTargetDown, redact(err.Error(), t.url), "check the target URL and that the database is up")
	}
	t.target = target
	sess, errs := lockTarget(ctx, target)
	t.session = sess
	return errs
}

func redact(msg, raw string) string {
	msg = strings.ReplaceAll(msg, raw, "<url>")
	u, err := url.Parse(raw)
	if err != nil {
		return msg
	}
	pw, _ := u.User.Password()
	for _, secret := range []string{pw, u.Query().Get("password"), u.Query().Get("sslpassword")} {
		if secret != "" {
			msg = strings.ReplaceAll(msg, secret, "xxxxx")
		}
	}
	return msg
}
