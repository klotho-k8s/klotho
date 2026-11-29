package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/urfave/cli/v3"

	"github.com/klotho-k8s/klotho"
	"github.com/klotho-k8s/klotho/provider/cleanup"
)

// exitNotGone is the exit status of `klotho cleanup --once` (and the default
// single-shot mode) when the cluster API still answers, so a scheduler or a
// Lambda knows to re-invoke later rather than treat it as a failure.
const exitNotGone = 3

func newCleanupCommand() *cli.Command {
	return &cli.Command{
		Name:      "cleanup",
		Usage:     "Reclaim what klotho created for a deleted cluster (the teardown finisher)",
		ArgsUsage: "[<name>]",
		Description: "A self-managed cluster's Cluster API controllers die with its last\n" +
			"control-plane node, so some resources outlive a delete. cleanup runs from\n" +
			"outside the cluster, after it is gone, and removes exactly what klotho owns.\n" +
			"A resource is deleted only if it carries klotho's tag, the provider confirms\n" +
			"it is owned, and it is not in the bring-your-own denylist; anything else is\n" +
			"kept. The plan (will delete / will keep) is printed before anything is\n" +
			"destroyed, and the state record is removed only when zero residue is\n" +
			"confirmed.\n\n" +
			"  klotho cleanup <name>                    payload from the state record\n" +
			"  klotho cleanup --from-payload file.json  self-contained, for a detached host\n\n" +
			"By default it checks once that the cluster API is gone and exits " + fmt.Sprint(exitNotGone) + " if not.\n" +
			"--watch waits for it to go away first.",
		Flags: []cli.Flag{
			&cli.StringFlag{
				Name:  "from-payload",
				Usage: "read the cleanup payload (JSON) from this file instead of the state record; \"-\" reads stdin",
			},
			&cli.BoolFlag{
				Name:  "export-payload",
				Usage: "print the cluster's cleanup payload as JSON and exit",
			},
			&cli.BoolFlag{
				Name:  "watch",
				Usage: "long-poll until the cluster API is gone, then sweep",
			},
			&cli.BoolFlag{
				Name:  "once",
				Usage: "single shot: if the cluster API is gone, sweep; otherwise exit " + fmt.Sprint(exitNotGone) + " to be re-invoked (the default)",
			},
			&cli.DurationFlag{
				Name:  "watch-timeout",
				Usage: "with --watch, give up after this long (default: wait until interrupted)",
			},
			&cli.BoolFlag{
				Name:  "force",
				Usage: "skip the cluster-gone check; you assert the cluster is gone",
			},
			&cli.BoolFlag{
				Name:  "dry-run",
				Usage: "print the plan and delete nothing",
			},
			&cli.BoolFlag{
				Name:    "yes",
				Aliases: []string{"y"},
				Usage:   "do not ask for confirmation after printing the plan",
			},
		},
		Action: runCleanup,
	}
}

func runCleanup(ctx context.Context, c *cli.Command) error {
	if c.Bool("watch") && c.Bool("once") {
		return errors.New("cleanup: --watch and --once are mutually exclusive")
	}
	var payload *cleanup.Payload
	name := ""
	if f := c.String("from-payload"); f != "" {
		var b []byte
		var err error
		if f == "-" {
			b, err = io.ReadAll(stdin(c))
		} else {
			b, err = os.ReadFile(f)
		}
		if err != nil {
			return fmt.Errorf("cleanup: reading payload: %w", err)
		}
		p, err := cleanup.Parse(b)
		if err != nil {
			return err
		}
		payload, name = &p, p.Cluster
		if c.Args().Len() > 0 && c.Args().First() != name {
			return fmt.Errorf("cleanup: payload is for cluster %q, not %q", name, c.Args().First())
		}
	} else {
		var err error
		if name, err = clusterNameArg(c); err != nil {
			return err
		}
	}

	a, err := newApp(c)
	if err != nil {
		return err
	}
	provider, cp := providerProxmox, cpKubeadm
	if payload != nil {
		provider = payload.Provider
	} else {
		st, err := klotho.Load(ctx, a.deps(), name)
		if err != nil {
			return err
		}
		if st.Reserved {
			return fmt.Errorf("cleanup: %s is only a reservation; run \"klotho delete %s\"", name, name)
		}
		provider = st.Spec.Provider
		if st.Spec.ControlPlane != "" {
			cp = st.Spec.ControlPlane
		}
		if c.Bool("export-payload") {
			p := st.Cleanup
			if p == nil {
				return fmt.Errorf("cleanup: the record of %s carries no cleanup payload (created before the finisher, or the provider has none)", name)
			}
			b, err := p.Marshal()
			if err != nil {
				return err
			}
			_, _ = fmt.Fprintln(stdout(c), string(b))
			return nil
		}
	}
	deps, err := a.withProviders(provider, cp, "")
	if err != nil {
		return err
	}

	opts := klotho.CleanupOptions{
		Payload:      payload,
		Watch:        c.Bool("watch"),
		WatchTimeout: c.Duration("watch-timeout"),
		AssumeGone:   c.Bool("force"),
		Run:          cleanup.Options{Report: stderr(c), DryRun: c.Bool("dry-run")},
	}
	if !c.Bool("yes") {
		opts.Run.Confirm = func([]cleanup.Decision) bool { return confirmCleanup(c, name) }
	}
	res, err := klotho.Cleanup(ctx, deps, name, opts)
	switch {
	case errors.Is(err, klotho.ErrNotGone):
		return cli.Exit(fmt.Sprintf("cleanup: %s: %v (re-invoke later, or use --watch)", name, err), exitNotGone)
	case err != nil:
		return err
	case res.Declined:
		_, _ = fmt.Fprintln(stderr(c), "aborted")
		return nil
	case res.DryRun:
		return nil
	}
	_ = os.Remove(filepath.Join(a.cfg.CredentialsDir(), name+".json"))
	_, _ = fmt.Fprintf(stdout(c), "cleaned up %s: %d deleted, %d kept, zero residue\n", name, len(res.Deleted), len(res.Kept))
	return nil
}

// confirmCleanup asks whether to proceed once the plan has been printed.
func confirmCleanup(c *cli.Command, name string) bool {
	_, _ = fmt.Fprintf(stderr(c), "Delete the resources above for %s? [y/N] ", name)
	answer, _ := bufio.NewReader(stdin(c)).ReadString('\n')
	answer = strings.ToLower(strings.TrimSpace(answer))
	return answer == "y" || answer == "yes"
}
