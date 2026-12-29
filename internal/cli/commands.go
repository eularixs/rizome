package cli

import (
	"io"
	"strconv"
	"strings"

	"github.com/eularixs/rizome/internal/app"
	"github.com/spf13/cobra"
)

func featureCmd(g *globals) *cobra.Command {
	return &cobra.Command{
		Use:   "feature <label>",
		Short: "Nodes with a feature label",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			o := g.out("feature")
			p, err := g.open(o)
			if p == nil {
				return err
			}
			r, errs := p.Feature(cmd.Context(), args[0])
			if len(errs) > 0 {
				return fail(o, errs)
			}
			return o.done(r, nil, false, func(w io.Writer) {
				fprintf(w, "feature %s (%d):\n", r.Feature, len(r.Nodes))
				var rows [][]string
				for _, n := range r.Nodes {
					rows = append(rows, []string{n.Node, string(n.Kind), n.File})
				}
				table(w, rows)
			}, "")
		},
	}
}

func matrixCmd(g *globals) *cobra.Command {
	var prof string
	c := &cobra.Command{
		Use:   "matrix",
		Short: "Nodes per target: same, differs, missing or unreachable",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			o := g.out("matrix")
			p, err := g.open(o)
			if p == nil {
				return err
			}
			r, errs := p.Matrix(cmd.Context(), prof)
			if len(errs) > 0 {
				return fail(o, errs)
			}
			o.warnings = r.Warnings
			return o.done(r, nil, false, func(w io.Writer) {
				rows := [][]string{append([]string{"node"}, r.Targets...)}
				for _, n := range r.Nodes {
					row := []string{n.Node}
					for _, t := range r.Targets {
						row = append(row, n.Cells[t])
					}
					rows = append(rows, row)
				}
				table(w, rows)
			}, "")
		},
	}
	c.Flags().StringVar(&prof, "profile", "", "limit to a profile's nodes")
	return c
}

func profileCmd(g *globals) *cobra.Command {
	c := &cobra.Command{Use: "profile", Short: "Profiles"}
	c.AddCommand(&cobra.Command{
		Use:   "rollback <profile> <revision>",
		Short: "Restore the selection of an earlier revision from Git history",
		Args:  cobra.ExactArgs(2),
		RunE: func(_ *cobra.Command, args []string) error {
			o := g.out("profile rollback")
			rev, err := strconv.Atoi(args[1])
			if err != nil {
				return fail(o, app.Fail(app.CodeBadInput, "revision "+args[1]+" is not a number", "rizome profile rollback "+args[0]+" 1"))
			}
			p, err := g.open(o)
			if p == nil {
				return err
			}
			r, errs := p.RollbackProfile(args[0], rev)
			if len(errs) > 0 {
				return fail(o, errs)
			}
			return o.done(r, nil, false, func(w io.Writer) {
				fprintf(w, "profile %s: restored the selection of revision %d as revision %d (%s)\n", r.Profile, r.Restored, r.Revision, r.File)
			}, "rizome resolve "+r.Profile)
		},
	})
	return c
}

func devCmd(g *globals) *cobra.Command {
	c := &cobra.Command{Use: "dev", Short: "One local database per Git worktree"}
	c.AddCommand(&cobra.Command{
		Use:   "up",
		Short: "Create this worktree's database from the schema at the merge base",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			o := g.out("dev up")
			p, err := g.open(o)
			if p == nil {
				return err
			}
			r, errs := p.DevUp(cmd.Context())
			if len(errs) > 0 {
				return fail(o, errs)
			}
			return o.done(r, nil, false, func(w io.Writer) {
				state := "created"
				if !r.Created {
					state = "already there"
				}
				fprintf(w, "database %s %s for branch %s (%s)\n", r.Database, state, r.Branch, r.MergeBase)
			}, "rizome apply --db local")
		},
	}, &cobra.Command{
		Use:   "down",
		Short: "Drop the database that dev up created for this worktree",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			o := g.out("dev down")
			p, err := g.open(o)
			if p == nil {
				return err
			}
			r, errs := p.DevDown(cmd.Context())
			if len(errs) > 0 {
				return fail(o, errs)
			}
			return o.done(r, nil, false, func(w io.Writer) {
				if r.Dropped {
					fprintf(w, "dropped database %s\n", r.Database)
				} else {
					fprintf(w, "database %s is already gone\n", r.Database)
				}
			}, "")
		},
	})
	return c
}

func skillsCmd(g *globals) *cobra.Command {
	c := &cobra.Command{Use: "skills", Short: "Agent skill and rule files"}
	var agents string
	update := &cobra.Command{
		Use:   "update",
		Short: "Refresh the agent files that exist, keeping the local section",
		Args:  cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			o := g.out("skills update")
			p, err := g.open(o)
			if p == nil {
				return err
			}
			var list []string
			if agents != "" {
				list = strings.Split(agents, ",")
			}
			r, errs := p.UpdateSkills(list)
			if len(errs) > 0 {
				return fail(o, errs)
			}
			return o.done(r, nil, false, func(w io.Writer) {
				if len(r.Written) == 0 {
					fprintf(w, "no agent files to update\n")
				}
				for _, f := range r.Written {
					fprintf(w, "wrote %s\n", f)
				}
			}, "")
		},
	}
	update.Flags().StringVar(&agents, "agents", "", "claude,cursor,codex (default: every one that exists)")
	c.AddCommand(update)
	return c
}
