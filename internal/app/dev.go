package app

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/eularixs/rizome/adapters/postgres"
	"github.com/eularixs/rizome/internal/config"
	"github.com/eularixs/rizome/internal/core/model"
	"github.com/jackc/pgx/v5"
)

// CodeNotDevDatabase refuses a database that rizome dev up did not make.
const CodeNotDevDatabase = "NOT_DEV_DATABASE"

const devTarget = "local"

const devTable = postgres.StateSchema + ".dev_database"

// DevResult is rizome dev up.
type DevResult struct {
	Database  string `json:"database"`
	Branch    string `json:"branch"`
	MergeBase string `json:"merge_base"`
	Created   bool   `json:"created"`
}

// DevDownResult is rizome dev down.
type DevDownResult struct {
	Database string `json:"database"`
	Dropped  bool   `json:"dropped"`
}

type devRecord struct {
	Database string `json:"database"`
	Branch   string `json:"branch"`
}

type devMarker struct {
	branch, worktree string
	ready            bool
}

type devServer struct {
	url  string
	base string
}

var nonDBName = regexp.MustCompile(`[^a-z0-9]+`)

func devName(base, branch string) string {
	cut := func(s string, n int) string {
		s = strings.Trim(nonDBName.ReplaceAllString(strings.ToLower(s), "_"), "_")
		return s[:min(len(s), n)]
	}
	sum := sha256.Sum256([]byte(base + "\x00" + branch))
	return cut(base, 20) + "_" + cut(branch, 33) + "_" + hex.EncodeToString(sum[:4])
}

func loopback(host string) bool {
	if host == "localhost" || strings.HasPrefix(host, "/") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func localDevServer(t *config.Target) (devServer, model.Errors) {
	var s devServer
	if t == nil {
		return s, Fail(CodeNoTarget, "rizome.hcl has no target \""+devTarget+"\"", "add target \""+devTarget+"\" { url = ... } to rizome.hcl")
	}
	if t.URL == "" {
		return s, Fail(CodeNoTarget, "target "+devTarget+" has no URL (is its environment variable set?)", "export the variable named in rizome.hcl")
	}
	if !strings.HasPrefix(t.URL, "postgres://") && !strings.HasPrefix(t.URL, "postgresql://") {
		return s, Fail(CodeBadInput, "target "+devTarget+" must be a postgres:// URL", "change its url in rizome.hcl")
	}
	c, err := pgx.ParseConfig(t.URL)
	if err != nil {
		return s, Fail(CodeBadInput, "target "+devTarget+": "+err.Error(), "fix its url")
	}
	hosts := []string{c.Host}
	for _, f := range c.Fallbacks {
		hosts = append(hosts, f.Host)
	}
	for _, h := range hosts {
		if !loopback(h) {
			return s, Fail(CodeNotAllowed, "target "+devTarget+" points at "+h+", which is not this machine", "point it at a Postgres on localhost")
		}
	}
	s = devServer{url: t.URL, base: c.Database}
	if s.base == "" {
		s.base = c.User
	}
	return s, nil
}

func (s devServer) database(name string) (string, model.Errors) {
	bad := Fail(CodeBadInput, "cannot select database "+name+" through the URL of target "+devTarget, "use a plain postgres://user@host:port/database URL")
	u, err := url.Parse(s.url)
	if err != nil {
		return "", bad
	}
	q := u.Query()
	q.Del("dbname")
	q.Del("database")
	u.Path, u.RawPath, u.RawQuery = "/"+name, "", q.Encode()
	c, err := pgx.ParseConfig(u.String())
	if err != nil || c.Database != name {
		return "", bad
	}
	return u.String(), nil
}

func (s devServer) open(name string) (*sql.DB, model.Errors) {
	u, errs := s.database(name)
	if len(errs) > 0 {
		return nil, errs
	}
	db, err := sql.Open("pgx/v5", u)
	if err != nil {
		return nil, Fail(CodeTargetDown, err.Error(), "check that the local Postgres is up")
	}
	return db, nil
}

func (p *Project) devPath() string { return filepath.Join(p.Dir, ".rizome", "dev.json") }

func (p *Project) devRecord(s devServer) (*devRecord, model.Errors) {
	b, err := os.ReadFile(p.devPath())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	var r devRecord
	if err == nil {
		err = json.Unmarshal(b, &r)
	}
	if err != nil {
		return nil, Fail(CodeFiles, ".rizome/dev.json: "+err.Error(), "delete .rizome/dev.json, then rizome dev up")
	}
	if r.Database != devName(s.base, r.Branch) {
		return nil, Fail(CodeNotDevDatabase, ".rizome/dev.json names "+r.Database+", which is not the database rizome dev up makes for branch "+r.Branch+" and target "+devTarget,
			"delete .rizome/dev.json, then rizome dev up")
	}
	return &r, nil
}

func (p *Project) devURL(t *config.Target) (string, model.Errors) {
	if _, err := os.Stat(p.devPath()); errors.Is(err, fs.ErrNotExist) {
		return t.URL, nil
	}
	s, errs := localDevServer(t)
	if len(errs) > 0 {
		return "", errs
	}
	r, errs := p.devRecord(s)
	if len(errs) > 0 {
		return "", errs
	}
	if p.Notice != nil && p.devDatabase != r.Database {
		fmt.Fprintf(p.Notice, "%s: using database %s of this worktree (rizome dev up)\n", devTarget, r.Database)
	}
	p.devDatabase = r.Database
	return s.database(r.Database)
}

func (p *Project) worktreeDir() string {
	if d, err := filepath.EvalSymlinks(p.Dir); err == nil {
		return d
	}
	return p.Dir
}

func readMarker(ctx context.Context, db *sql.DB) (*devMarker, error) {
	var exists bool
	if err := db.QueryRowContext(ctx, "SELECT to_regclass('"+devTable+"') IS NOT NULL").Scan(&exists); err != nil || !exists {
		return nil, err
	}
	var m devMarker
	err := db.QueryRowContext(ctx, "SELECT branch, worktree, ready FROM "+devTable+" WHERE database = current_database()").Scan(&m.branch, &m.worktree, &m.ready)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &m, err
}

func databaseExists(ctx context.Context, admin *sql.DB, name string) (bool, error) {
	var ok bool
	err := admin.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM pg_database WHERE datname = $1)", name).Scan(&ok)
	return ok, err
}

func (p *Project) ownMarker(ctx context.Context, db *sql.DB, name, branch string) (*devMarker, model.Errors) {
	m, err := readMarker(ctx, db)
	if err != nil {
		return nil, Fail(CodeTargetDown, err.Error(), "")
	}
	if m == nil {
		return nil, Fail(CodeNotDevDatabase, "database "+name+" exists but rizome dev up did not make it", "rename or remove that database yourself; rizome will not touch it")
	}
	if m.branch != branch || m.worktree != p.worktreeDir() {
		return nil, Fail(CodeNotDevDatabase, "database "+name+" belongs to branch "+m.branch+" of "+m.worktree, "run rizome dev down there, or use another branch name")
	}
	return m, nil
}

// DevUp gives this worktree its own local database, with the schema at the merge base.
func (p *Project) DevUp(ctx context.Context) (*DevResult, model.Errors) {
	tcfg := p.Cfg.Target(devTarget)
	s, errs := localDevServer(tcfg)
	if len(errs) > 0 {
		return nil, errs
	}
	if p.Repo == nil || !p.Repo.HasHead() {
		return nil, Fail(CodeGit, "dev up needs a Git repository with a commit", "git commit, then rizome dev up")
	}
	branch := p.Repo.Branch()
	if branch == "" {
		return nil, Fail(CodeGit, "HEAD is detached, so there is no branch to name the database after", "git switch -c <branch>, then rizome dev up")
	}
	rec, errs := p.devRecord(s)
	if len(errs) > 0 {
		return nil, errs
	}
	if rec != nil && rec.Branch != branch {
		return nil, Fail(CodeExists, "this worktree already has database "+rec.Database+" for branch "+rec.Branch, "rizome dev down, then rizome dev up")
	}
	base, errs := p.MergeBase(p.Cfg.Project.Base)
	if len(errs) > 0 {
		return nil, errs
	}
	name := devName(s.base, branch)
	admin, errs := s.open("postgres")
	if len(errs) > 0 {
		return nil, errs
	}
	defer admin.Close()
	exists, err := databaseExists(ctx, admin, name)
	if err != nil {
		return nil, Fail(CodeTargetDown, err.Error(), "check that the local Postgres is up")
	}
	quoted := pgx.Identifier{name}.Sanitize()
	if !exists {
		if _, err := admin.ExecContext(ctx, "CREATE DATABASE "+quoted); err != nil {
			return nil, Fail(CodeTargetDown, "create database "+name+": "+err.Error(), "the user of target "+devTarget+" needs CREATEDB")
		}
	}
	drop := func() {
		if !exists {
			_, _ = admin.ExecContext(context.WithoutCancel(ctx), "DROP DATABASE IF EXISTS "+quoted+" WITH (FORCE)")
		}
	}
	db, errs := s.open(name)
	if len(errs) > 0 {
		drop()
		return nil, errs
	}
	defer db.Close()
	if !exists {
		if err := p.mark(ctx, db, branch); err != nil {
			db.Close()
			drop()
			return nil, Fail(CodeTargetDown, "mark database "+name+": "+err.Error(), "")
		}
	}
	m, errs := p.ownMarker(ctx, db, name, branch)
	if len(errs) > 0 {
		return nil, errs
	}
	if !m.ready {
		dbURL, errs := s.database(name)
		if len(errs) == 0 {
			var r *ApplyResult
			r, errs = p.Apply(ctx, PlanOptions{DB: dbURL, AllowHazards: []string{"all"},
				DesiredOptions: DesiredOptions{To: base.Commit, Profile: tcfg.Profile}}, "rizome dev up")
			if len(errs) == 0 {
				errs = r.Errors
			}
		}
		if len(errs) == 0 {
			if _, err := db.ExecContext(ctx, "UPDATE "+devTable+" SET ready = true"); err != nil {
				errs = Fail(CodeTargetDown, err.Error(), "")
			}
		}
		if len(errs) > 0 {
			db.Close()
			drop()
			return nil, prefix(errs, "applying the schema at the merge base: ")
		}
	}
	b, _ := json.MarshalIndent(devRecord{Database: name, Branch: branch}, "", "  ")
	if err := os.MkdirAll(filepath.Dir(p.devPath()), 0o755); err != nil {
		return nil, Fail(CodeFiles, err.Error(), "")
	}
	if err := os.WriteFile(p.devPath(), append(b, '\n'), 0o644); err != nil {
		return nil, Fail(CodeFiles, err.Error(), "")
	}
	return &DevResult{Database: name, Branch: branch, MergeBase: base.Name, Created: !exists}, nil
}

func (p *Project) mark(ctx context.Context, db *sql.DB, branch string) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, q := range []string{
		"CREATE SCHEMA IF NOT EXISTS " + postgres.StateSchema,
		"CREATE TABLE " + devTable + ` (id boolean PRIMARY KEY DEFAULT true CHECK (id), database text NOT NULL,
  branch text NOT NULL, worktree text NOT NULL, ready boolean NOT NULL DEFAULT false, created_at timestamptz NOT NULL DEFAULT now())`,
	} {
		if _, err := tx.ExecContext(ctx, q); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO "+devTable+" (database, branch, worktree) VALUES (current_database(), $1, $2)", branch, p.worktreeDir()); err != nil {
		return err
	}
	return tx.Commit()
}

// DevDown drops the database dev up made for this worktree, and no other.
func (p *Project) DevDown(ctx context.Context) (*DevDownResult, model.Errors) {
	s, errs := localDevServer(p.Cfg.Target(devTarget))
	if len(errs) > 0 {
		return nil, errs
	}
	rec, errs := p.devRecord(s)
	if len(errs) > 0 {
		return nil, errs
	}
	branch := ""
	if rec != nil {
		branch = rec.Branch
	} else if p.Repo != nil {
		branch = p.Repo.Branch()
	}
	if branch == "" {
		return nil, Fail(CodeNotDevDatabase, "rizome dev up made no database for this worktree", "rizome dev up")
	}
	name := devName(s.base, branch)
	admin, errs := s.open("postgres")
	if len(errs) > 0 {
		return nil, errs
	}
	defer admin.Close()
	exists, err := databaseExists(ctx, admin, name)
	if err != nil {
		return nil, Fail(CodeTargetDown, err.Error(), "check that the local Postgres is up")
	}
	if exists {
		db, errs := s.open(name)
		if len(errs) > 0 {
			return nil, errs
		}
		_, errs = p.ownMarker(ctx, db, name, branch)
		db.Close()
		if len(errs) > 0 {
			return nil, errs
		}
		if _, err := admin.ExecContext(ctx, "DROP DATABASE "+pgx.Identifier{name}.Sanitize()+" WITH (FORCE)"); err != nil {
			return nil, Fail(CodeTargetDown, "drop database "+name+": "+err.Error(), "")
		}
	}
	if err := os.Remove(p.devPath()); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, Fail(CodeFiles, err.Error(), "")
	}
	return &DevDownResult{Database: name, Dropped: exists}, nil
}
