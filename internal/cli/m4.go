package cli

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/eularixs/rizome/internal/app"
	"github.com/spf13/cobra"
)

type planFlags struct {
	o        app.PlanOptions
	hazards  string
	out      string
	insecure bool
}

func (f *planFlags) bind(c *cobra.Command, apply bool) {
	c.Flags().StringVar(&f.o.DB, "db", "", "target name from rizome.hcl, or a postgres:// URL (required)")
	c.Flags().StringVar(&f.o.To, "to", "", "version (profile/x.y.z) or Git ref; default: the working tree")
	c.Flags().StringVar(&f.o.Profile, "profile", "", "ship only this profile's nodes (default: the target's profile, else all)")
	c.Flags().StringVar(&f.o.Bundle, "bundle", "", "plan from a bundle directory (offline)")
	c.Flags().StringVar(&f.o.PubKey, "pubkey", os.Getenv("RIZOME_SIGNING_PUBKEY"), "public key that signed the bundle")
	c.Flags().BoolVar(&f.insecure, "insecure-skip-signature", false, "do not verify the bundle signature")
	c.Flags().StringVar(&f.hazards, "allow-hazards", "", "approve hazards: comma-separated types, or all")
	c.Flags().BoolVar(&f.o.SkipBackfill, "skip-backfill", false, "expand: do not copy old rows into the new column")
	if apply {
		c.Flags().StringVar(&f.o.Reviewed, "plan", "", "reviewed plan JSON (from rizome plan --out); apply refuses if the live plan differs")
		c.Flags().BoolVar(&f.o.Approve, "approve", false, "approve an apply to a target with require_approval")
		c.Flags().IntVar(&f.o.BatchSize, "batch-size", 5000, "expand: rows per backfill transaction")
		c.Flags().DurationVar(&f.o.BatchDelay, "batch-delay", 100*time.Millisecond, "expand: pause between backfill batches")
		c.Flags().StringVar(&f.o.Phase, "phase", "", "expand (default: expand and swap) or contract (drop the old column of swapped changes)")
		c.Flags().BoolVar(&f.o.Abort, "abort", false, "remove a change that has not swapped yet")
		c.Flags().BoolVar(&f.o.ForceContract, "force", false, "contract even if rows have an old value and no new one (needs --allow-hazards DELETES_DATA)")
	} else {
		c.Flags().StringVar(&f.out, "out", "", "also write the plan JSON here (for apply --plan)")
	}
	_ = c.MarkFlagRequired("db")
}

func (f *planFlags) prepare(g *globals, o *out) error {
	if f.hazards != "" {
		f.o.AllowHazards = strings.Split(f.hazards, ",")
	}
	if f.o.Bundle != "" {
		g.project = f.o.Bundle // a bundle is a project of its own
		if f.o.PubKey == "" && !f.insecure {
			return fail(o, app.Fail(app.CodeNoKey, "a bundle needs --pubkey to verify its signature", "pass --pubkey <vendor>.pub"))
		}
		if f.insecure {
			f.o.PubKey = ""
		}
	}
	return nil
}

func printPlan(w io.Writer, r *app.PlanResult) {
	db := ""
	if r.Database != "" {
		db = ", database " + r.Database
	}
	fprintf(w, "target    %s (Postgres %d%s)\n", r.Target, r.Major, db)
	fprintf(w, "current   %s snapshot %s\n", orNone(r.Current.Version), orNone(r.Current.Snapshot))
	fprintf(w, "desired   %s snapshot %s\n", r.Desired.Name, r.Desired.Snapshot)
	if len(r.Drift) == 0 {
		fprintf(w, "drift     none\n")
	} else {
		fprintf(w, "drift     %d node(s)\n", len(r.Drift))
	}
	okReq := 0
	for _, q := range r.Requirements {
		if q.OK {
			okReq++
		}
	}
	fprintf(w, "requires  %d/%d met\n", okReq, len(r.Requirements))
	okGates := 0
	for _, q := range r.Gates {
		if q.OK {
			okGates++
		}
	}
	fprintf(w, "gates     %d/%d passed\n", okGates, len(r.Gates))
	if r.DiffersFromReviewed != nil {
		fprintf(w, "differs from reviewed plan? %v\n", *r.DiffersFromReviewed)
	}
	if len(r.Changes) > 0 {
		fprintf(w, "\nchanges (%d):\n", len(r.Changes))
		var rows [][]string
		for _, ch := range r.Changes {
			rows = append(rows, []string{ch.ID, ch.Base + " -> " + ch.New, ch.Op})
		}
		table(w, rows)
	}
	for _, u := range r.Overrides {
		if u.Used {
			fprintf(w, "override  %s: used instead of the generated plan\n", u.Changeset)
		} else {
			fprintf(w, "override  %s: not used (%s); the generated plan is used\n", u.Changeset, u.Reason)
		}
	}
	for _, u := range r.Operations {
		line := u.Status
		if u.Reason != "" {
			line += " (" + u.Reason + ")"
		}
		fprintf(w, "operation %s of %s: %s\n", u.Name, u.Changeset, line)
	}
	if r.Plan != nil {
		fprintf(w, "\ncost: %s\n", r.Plan.Cost)
		for _, h := range r.Plan.Hazards {
			fprintf(w, "  ! %s: %s\n", h.Type, h.Message)
		}
		if r.Plan.Empty() && len(r.Expand) == 0 {
			fprintf(w, "\nnothing to do\n")
		} else {
			fprintf(w, "\n%s", r.SQL)
		}
	}
}

// bundleCache keeps the hash cache of a bundle outside the bundle.
func bundleCache(p *app.Project, f *planFlags) {
	if f.o.Bundle == "" {
		return
	}
	dir, err := os.UserCacheDir()
	if err != nil {
		dir = os.TempDir()
	}
	p.UseCache(filepath.Join(dir, "rizome", "bundles"))
}

func orNone(s string) string {
	if s == "" {
		return "(none)"
	}
	return s
}

func planCmd(g *globals) *cobra.Command {
	f := &planFlags{}
	c := &cobra.Command{
		Use:   "plan",
		Short: "Plan against the live database (read-only)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			o := g.out("plan")
			if err := f.prepare(g, o); err != nil {
				return err
			}
			p, err := g.open(o)
			if p == nil {
				return err
			}
			bundleCache(p, f)
			r, errs := p.Plan(cmd.Context(), f.o)
			if len(errs) > 0 {
				return fail(o, errs)
			}
			if f.out != "" {
				b, _ := json.MarshalIndent(r, "", "  ")
				if err := os.WriteFile(f.out, b, 0o644); err != nil {
					return fail(o, app.Fail(app.CodeFiles, err.Error(), ""))
				}
			}
			next := "rizome apply --db " + f.o.DB
			if f.out != "" {
				next += " --plan " + f.out
			}
			o.warnings = r.Warnings
			return o.done(r, r.Errors, false, func(w io.Writer) { printPlan(w, r) }, next)
		},
	}
	f.bind(c, false)
	return c
}

func applyCmd(g *globals) *cobra.Command {
	f := &planFlags{}
	c := &cobra.Command{
		Use:   "apply",
		Short: "Guarded apply: lock, drift, base, requirements, gates, execute, record",
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runApply(cmd, g, f, "apply")
		},
	}
	f.bind(c, true)
	return c
}

func runApply(cmd *cobra.Command, g *globals, f *planFlags, name string) error {
	o := g.out(name)
	if err := f.prepare(g, o); err != nil {
		return err
	}
	p, err := g.open(o)
	if p == nil {
		return err
	}
	bundleCache(p, f)
	r, errs := p.Apply(cmd.Context(), f.o, "rizome "+strings.Join(os.Args[1:], " "))
	if len(errs) > 0 {
		return fail(o, errs)
	}
	return o.done(r, r.Errors, false, func(w io.Writer) {
		if r.Desired == nil {
			for _, e := range r.Expand {
				fprintf(w, "%s %s: %s\n", e.Phase, e.Column, e.From+" -> "+e.To)
			}
			if len(r.Expand) == 0 {
				fprintf(w, "nothing to do\n")
			}
			return
		}
		printPlan(w, &r.PlanResult)
		if r.Applied {
			fprintf(w, "\napplied; %s now records snapshot %s\n", f.o.DB, r.Desired.Snapshot)
		} else {
			fprintf(w, "\nnothing was changed\n")
		}
	}, "")
}

func forceCmd(g *globals) *cobra.Command {
	f := &planFlags{}
	var ref string
	c := &cobra.Command{
		Use:   "force",
		Short: "Reset a dev target to a ref, ignoring drift (allow_force targets only; may drop data)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			f.o.Force, f.o.To = true, ref
			return runApply(cmd, g, f, "force")
		},
	}
	c.Flags().StringVar(&f.o.DB, "db", "", "target name (must have allow_force = true)")
	c.Flags().StringVar(&ref, "ref", "", "Git ref or version to reset to (default: the working tree)")
	c.Flags().StringVar(&f.o.Profile, "profile", "", "profile to ship")
	c.Flags().StringVar(&f.hazards, "allow-hazards", "", "approve HAND_WRITTEN_SQL (custom SQL); force allows every other hazard")
	_ = c.MarkFlagRequired("db")
	return c
}

func statusCmd(g *globals) *cobra.Command {
	var db string
	c := &cobra.Command{
		Use:   "status [<changeset>]",
		Short: "Applied version, drift, pending nodes, where a changeset is applied",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			o := g.out("status")
			p, err := g.open(o)
			if p == nil {
				return err
			}
			slug := ""
			if len(args) == 1 {
				slug = args[0]
			}
			r, errs := p.Status(cmd.Context(), db, slug)
			if len(errs) > 0 {
				return fail(o, errs)
			}
			return o.done(r, nil, false, func(w io.Writer) {
				fprintf(w, "target  %s\nversion %s  snapshot %s\nnodes   %d recorded\n", r.Target, orNone(r.Current.Version), orNone(r.Current.Snapshot), r.Nodes)
				fprintf(w, "drift   %d node(s)\n", len(r.Drift))
				for _, d := range r.Drift {
					if d.Stored == "-" {
						fprintf(w, "  %s added by hand to a managed table\n", d.Node)
						continue
					}
					fprintf(w, "  %s stored %s live %s\n", d.Node, d.Stored, d.Live)
				}
				fprintf(w, "pending %d node(s) (working tree vs target)\n", len(r.Pending))
				for _, ch := range r.Pending {
					fprintf(w, "  %s %s -> %s\n", ch.ID, ch.Base, ch.New)
				}
				if cs := r.Changeset; cs != nil {
					fprintf(w, "changeset %s applied: %v\n", cs.Slug, cs.Applied)
					for _, id := range sortedKeys(cs.Nodes) {
						fprintf(w, "  %s: %s\n", id, cs.Nodes[id])
					}
				}
			}, "")
		},
	}
	c.Flags().StringVar(&db, "db", "", "target")
	_ = c.MarkFlagRequired("db")
	return c
}

func pullCmd(g *globals) *cobra.Command {
	var db string
	var dry bool
	c := &cobra.Command{
		Use:   "pull",
		Short: "Import a database into state files, or turn its drift into file edits",
		RunE: func(cmd *cobra.Command, _ []string) error {
			o := g.out("pull")
			p, err := g.open(o)
			if p == nil {
				return err
			}
			r, errs := p.Pull(cmd.Context(), db, dry)
			if len(errs) > 0 {
				return fail(o, errs)
			}
			o.warnings = r.Warnings
			next := `rizome check, then rizome change "<intent>"`
			if r.Baseline != "" {
				next = "git add . && git commit -m 'Adopt schema'"
			}
			verb := "wrote"
			if dry {
				verb, next = "would write", "rizome pull --db "+db
			}
			return o.done(r, nil, false, func(w io.Writer) {
				for _, f := range r.Written {
					fprintf(w, "%s %s\n", verb, f)
				}
				if r.Baseline != "" {
					fprintf(w, "%s %s\n", verb, r.Baseline)
				}
				fprintf(w, "%d node(s) differ from schema/\n", len(r.Changed))
			}, next)
		},
	}
	c.Flags().StringVar(&db, "db", "", "trusted target or URL")
	c.Flags().BoolVar(&dry, "dry-run", false, "list files without writing")
	_ = c.MarkFlagRequired("db")
	return c
}

func hashesCmd(g *globals) *cobra.Command {
	var db string
	c := &cobra.Command{
		Use:   "hashes",
		Short: "Migration hash per node on a target (for the data app)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			o := g.out("hashes")
			p, err := g.open(o)
			if p == nil {
				return err
			}
			rows, errs := p.Hashes(cmd.Context(), db)
			if len(errs) > 0 {
				return fail(o, errs)
			}
			return o.done(rows, nil, false, func(w io.Writer) {
				var t [][]string
				for _, r := range rows {
					t = append(t, []string{r.Node + "@" + r.Hash, r.Version})
				}
				table(w, t)
			}, "")
		},
	}
	c.Flags().StringVar(&db, "db", "", "target")
	_ = c.MarkFlagRequired("db")
	return c
}

func sortedKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j] < out[j-1]; j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out
}
