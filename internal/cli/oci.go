package cli

import (
	"io"
	"os"
	"path/filepath"

	"github.com/eularixs/rizome/internal/app"
	"github.com/spf13/cobra"
)

func bundlePushCmd(g *globals) *cobra.Command {
	return &cobra.Command{
		Use:   "push <bundle directory> <host>/<repository>:<tag>",
		Short: "Publish a bundle to an OCI registry",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			o := g.out("bundle push")
			r, errs := app.PushBundle(cmd.Context(), args[0], args[1])
			if len(errs) > 0 {
				return fail(o, errs)
			}
			return o.done(r, nil, false, func(w io.Writer) {
				fprintf(w, "pushed %s\n%s\n", r.Version, r.Reference)
			}, "rizome bundle pull "+r.Reference+" --pubkey <key>.pub")
		},
	}
}

func bundlePullCmd(g *globals) *cobra.Command {
	var o app.BundlePullOptions
	var insecure bool
	c := &cobra.Command{
		Use:   "pull <host>/<repository>:<tag>|@<digest>",
		Short: "Fetch a bundle from an OCI registry and verify it",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			out := g.out("bundle pull")
			if o.PubKey == "" && !insecure {
				return fail(out, app.Fail(app.CodeNoKey, "a bundle needs --pubkey to verify its signature", "pass --pubkey <vendor>.pub"))
			}
			if insecure {
				o.PubKey = ""
			}
			o.Ref = args[0]
			if o.Out == "" {
				o.Out = filepath.Join(g.project, "dist")
			}
			r, errs := app.PullBundle(cmd.Context(), o)
			if len(errs) > 0 {
				return fail(out, errs)
			}
			return out.done(r, nil, false, func(w io.Writer) {
				fprintf(w, "wrote %s\n%s\n", r.Bundle, r.Digest)
			}, "rizome plan --bundle "+r.Bundle+" --pubkey <key>.pub --db <customer>")
		},
	}
	c.Flags().StringVar(&o.Out, "out", "", "output directory (default: dist/)")
	c.Flags().StringVar(&o.PubKey, "pubkey", os.Getenv("RIZOME_SIGNING_PUBKEY"), "public key that signed the bundle")
	c.Flags().BoolVar(&insecure, "insecure-skip-signature", false, "do not verify the bundle signature")
	return c
}
