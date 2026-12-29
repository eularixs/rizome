package cli

import (
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/eularixs/rizome/internal/app"
	"github.com/spf13/cobra"
)

func productCmd(g *globals) *cobra.Command {
	var o app.ProductOptions
	var hazards string
	var insecure bool
	install := &cobra.Command{
		Use:   "install <file|product/release> --db <database>=<url> ...",
		Short: "Install a product release: check every database, then apply each bundle",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			out := g.out("product install")
			if o.PubKey == "" && !insecure {
				return fail(out, app.Fail(app.CodeNoKey, "a bundle needs --pubkey to verify its signature", "pass --pubkey <vendor>.pub"))
			}
			if insecure {
				o.PubKey = ""
			}
			if hazards != "" {
				o.AllowHazards = strings.Split(hazards, ",")
			}
			o.Release, o.Dir, o.Log = args[0], g.project, g.stderr
			if g.json {
				o.Log = io.Discard
			}
			cache, err := os.UserCacheDir()
			if err != nil {
				cache = os.TempDir()
			}
			o.Prepare = func(p *app.Project) {
				p.Notice = g.stderr
				p.UseCache(filepath.Join(cache, "rizome", "bundles"))
			}
			r, errs := app.ProductInstall(cmd.Context(), o)
			if len(errs) > 0 {
				return fail(out, errs)
			}
			out.warnings = r.Warnings
			return out.done(r, r.Errors, false, func(w io.Writer) { printProduct(w, r) }, "")
		},
	}
	install.Flags().StringArrayVar(&o.DBs, "db", nil, "<database>=<postgres URL>, once per database in the release")
	install.Flags().StringVar(&o.PubKey, "pubkey", os.Getenv("RIZOME_SIGNING_PUBKEY"), "public key that signed the bundles")
	install.Flags().BoolVar(&insecure, "insecure-skip-signature", false, "do not verify the bundle signatures")
	install.Flags().StringVar(&hazards, "allow-hazards", "", "approve hazards on every database: comma-separated types, or all")
	c := &cobra.Command{Use: "product", Short: "Product releases across several databases"}
	c.AddCommand(install)
	return c
}

func printProduct(w io.Writer, r *app.ProductResult) {
	fprintf(w, "product   %s/%s\n\n", r.Product, r.Release)
	var rows [][]string
	for _, d := range r.Databases {
		if d.Check != nil {
			fprintf(w, "database %s\n", d.Name)
			printPlan(w, d.Check)
			fprintf(w, "\n")
		}
		rows = append(rows, []string{d.Name, d.Version, d.Status})
	}
	table(w, rows)
}
