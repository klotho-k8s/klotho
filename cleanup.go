package klotho

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/klotho-k8s/klotho/pkg/cluster"
	"github.com/klotho-k8s/klotho/provider/backend"
	"github.com/klotho-k8s/klotho/provider/cleanup"
	"github.com/klotho-k8s/klotho/provider/infrastructure"
)

// ErrNotGone is returned by Cleanup when the cluster's API still answers and
// the caller did not assert it is gone. Nothing was deleted; re-invoke later.
var ErrNotGone = errors.New("the cluster API is still reachable; nothing was cleaned up")

// ErrUnreclaimed is returned by Cleanup when owned resources remain after the
// sweep. The state record is kept, flagged with them, so a later `klotho
// cleanup` (or a look at `klotho list`) can finish the job.
var ErrUnreclaimed = errors.New("owned resources remain unreclaimed")

// BuildCleanupPayload builds the teardown record persisted in the state at
// create time: the generic fields (cluster, provider, klotho tag, the resources
// recorded in state, a watch hint on the API endpoint) completed by the
// provider when it implements infrastructure.PayloadEnricher. It returns nil
// when the provider does not support the finisher (infrastructure.Cleaner).
func BuildCleanupPayload(st *cluster.State, infra infrastructure.Provider) *cleanup.Payload {
	if _, ok := infra.(infrastructure.Cleaner); !ok || st == nil {
		return nil
	}
	p := cleanup.Payload{
		Version:  cleanup.PayloadVersion,
		Cluster:  st.Spec.Name,
		Provider: infra.Name(),
		Tag:      cleanup.TagFor(st.Spec.Name),
		Watch:    cleanup.WatchHint{Kind: cleanup.WatchNone},
	}
	for _, r := range st.Resources {
		p.Plan = append(p.Plan, cleanup.Resource{Kind: r.Kind, ID: r.ID, Name: r.Name})
	}
	ep := st.Endpoint
	if st.ClientEndpoint.Host != "" {
		ep = st.ClientEndpoint
	}
	if ep.Host != "" && ep.Port != 0 {
		p.Watch = cleanup.WatchHint{
			Kind:    cleanup.WatchTCP,
			Address: net.JoinHostPort(ep.Host, strconv.Itoa(ep.Port)),
		}
	}
	if e, ok := infra.(infrastructure.PayloadEnricher); ok {
		p = e.EnrichCleanupPayload(st, p)
	}
	return &p
}

// CleanupOptions control Cleanup.
type CleanupOptions struct {
	// Payload, when set, is used instead of the one in the state record (the
	// self-contained payload of a detached host). The record, if the backend
	// still has one, is updated or cleared best-effort.
	Payload *cleanup.Payload
	// Watch long-polls until the cluster API has been gone for the payload's
	// grace window, then sweeps. Without it Cleanup makes a single check and
	// returns ErrNotGone when the cluster still answers.
	Watch bool
	// WatchTimeout bounds Watch; zero waits until ctx ends.
	WatchTimeout time.Duration
	// AssumeGone skips the gone check: the caller (a delete that already saw the
	// API die, or an operator with --force) asserts the cluster is gone.
	AssumeGone bool
	// Run is passed to the provider's finisher: Report, Confirm, DryRun.
	Run cleanup.Options
}

// Cleanup is the teardown finisher: it waits for (or checks) the cluster to be
// gone, runs the provider's finisher over the payload, and, when zero residue
// is confirmed, removes the state record. It is the one path every host uses
// (operator's machine, `delete --watch`, a sidecar, a Lambda); only the
// credentials of deps.Infra and the payload's watch hint differ per host.
//
// The record is kept, flagged TeardownUnreclaimed with what remains, whenever
// the sweep leaves residue or fails, and is only removed on a clean result.
func Cleanup(ctx context.Context, deps Deps, name string, opts CleanupOptions) (cleanup.Result, error) {
	var res cleanup.Result
	if err := deps.check(false); err != nil {
		return res, err
	}
	if deps.Infra == nil {
		return res, errors.New("klotho: an infrastructure provider is required to clean up a cluster")
	}
	cl, ok := deps.Infra.(infrastructure.Cleaner)
	if !ok {
		return res, fmt.Errorf("provider %q does not support klotho cleanup", deps.Infra.Name())
	}
	log := deps.log().With("cluster", name)

	st, err := Load(ctx, deps, name)
	switch {
	case err == nil:
		if st.Reserved {
			return res, fmt.Errorf("cluster %s is only a reservation; run \"klotho delete %s\"", name, name)
		}
	case errors.Is(err, backend.ErrNotFound) && opts.Payload != nil:
		st = nil
	default:
		return res, err
	}

	var payload cleanup.Payload
	switch {
	case opts.Payload != nil:
		payload = *opts.Payload
	case st.Cleanup != nil:
		payload = *st.Cleanup
	default:
		// A record written before the finisher existed: derive the payload.
		payload = *BuildCleanupPayload(st, deps.Infra)
	}
	if err := payload.Validate(); err != nil {
		return res, err
	}
	if payload.Cluster != name {
		return res, fmt.Errorf("cleanup payload is for cluster %q, not %q", payload.Cluster, name)
	}
	if payload.Provider != deps.Infra.Name() {
		return res, fmt.Errorf("cleanup payload is for provider %q, not %q", payload.Provider, deps.Infra.Name())
	}

	switch {
	case opts.AssumeGone:
	case opts.Watch:
		log.Info("waiting for the cluster API to go away", "watch", payload.Watch.Kind, "address", payload.Watch.Address)
		err := cleanup.Watch(ctx, payload.Watch, deps.poll(), opts.WatchTimeout, func(f string, a ...any) { log.Info(fmt.Sprintf(f, a...)) })
		if err != nil {
			return res, err
		}
	default:
		if !cleanup.Gone(ctx, payload.Watch) {
			return res, ErrNotGone
		}
	}

	res, err = cl.Cleanup(ctx, payload, opts.Run)
	if err != nil {
		return res, err
	}
	if res.Declined || res.DryRun {
		return res, nil
	}
	if res.Clean() {
		if st != nil {
			if deps.Payload != nil {
				if err := deps.Payload.Remove(ctx, name); err != nil {
					return res, fmt.Errorf("removing payload of %s: %w", name, err)
				}
			}
			if err := deps.Store.Delete(ctx, name); err != nil && !errors.Is(err, backend.ErrNotFound) {
				return res, fmt.Errorf("removing record of %s: %w", name, err)
			}
		}
		log.Info("cleaned up; zero owned residue", "deleted", len(res.Deleted), "kept", len(res.Kept))
		return res, nil
	}

	var left []cleanup.Resource
	left = append(left, res.Residue...)
	for _, f := range res.Failed {
		dup := false
		for _, r := range left {
			dup = dup || r == f.Resource
		}
		if !dup {
			left = append(left, f.Resource)
		}
	}
	msg := fmt.Sprintf("%d owned resource(s) unreclaimed", len(left))
	if st != nil {
		st.Teardown = &cluster.Teardown{Phase: cluster.TeardownUnreclaimed, Unreclaimed: left, Message: msg, UpdatedAt: deps.now()}
		if err := deps.saveState(ctx, st); err != nil {
			log.Warn("could not flag the unreclaimed resources in the record", "err", err)
		}
	}
	var parts []string
	for _, r := range left {
		parts = append(parts, r.String())
	}
	return res, fmt.Errorf("%w: %s (the record is kept; re-run \"klotho cleanup %s\")", ErrUnreclaimed, strings.Join(parts, ", "), name)
}

// saveState seals and writes a record.
func (d Deps) saveState(ctx context.Context, st *cluster.State) error {
	rec, err := d.Codec.Seal(st)
	if err != nil {
		return err
	}
	return d.Store.Save(ctx, st.Spec.Name, rec)
}

// markDeleting records, before anything is torn down, that a delete began and
// the payload the finisher needs, so an interrupted delete leaves a record that
// says so. It is a no-op for a provider without the finisher.
func markDeleting(ctx context.Context, deps Deps, st *cluster.State, log *slog.Logger) {
	if _, ok := deps.Infra.(infrastructure.Cleaner); !ok {
		return
	}
	if st.Cleanup == nil {
		st.Cleanup = BuildCleanupPayload(st, deps.Infra)
	}
	st.Teardown = &cluster.Teardown{Phase: cluster.TeardownDeleting, UpdatedAt: deps.now()}
	if err := deps.saveState(ctx, st); err != nil {
		log.Warn("could not flag the record as deleting", "err", err)
	}
}

// finish runs the finisher for a delete that has already decided the cluster is
// gone (or never reachable) and removes the record on a clean result.
func finish(ctx context.Context, deps Deps, name string, log *slog.Logger) error {
	_, err := Cleanup(ctx, deps, name, CleanupOptions{
		AssumeGone: true,
		Run:        cleanup.Options{Report: logWriter{log}},
	})
	return err
}

// logWriter adapts a logger to the finisher's plan/progress writer.
type logWriter struct{ log *slog.Logger }

var _ io.Writer = logWriter{}

func (w logWriter) Write(b []byte) (int, error) {
	for _, line := range strings.Split(strings.TrimRight(string(b), "\n"), "\n") {
		if line != "" {
			w.log.Info(line)
		}
	}
	return len(b), nil
}
