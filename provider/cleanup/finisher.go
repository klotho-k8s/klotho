package cleanup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
)

// Candidate is one provider resource the finisher considered, as observed.
type Candidate struct {
	Kind string
	ID   string
	Name string
	// Tags are the tags/labels the resource carries, normalized so that klotho's
	// ownership tag appears as Tags[OwnerTagKey]=<cluster> when the provider's
	// native tag says the resource belongs to the cluster (Gate 1).
	Tags map[string]string
	// Owned is the provider's confirmation that the resource is natively owned
	// by this cluster's klotho/Cluster API run (Gate 2): its own owned-tag, or
	// for CAPD a container carrying a CAPD role label. The default is false.
	Owned bool
	// OwnedWhy says why Owned is false, for the report.
	OwnedWhy string
	// Order is the deletion tier: lower tiers are deleted first (workers before
	// control plane, instances before subnets before VPC). Equal tiers keep
	// enumeration order.
	Order int
}

// Resource returns the candidate as a Resource.
func (c Candidate) Resource() Resource { return Resource{Kind: c.Kind, ID: c.ID, Name: c.Name} }

// ErrKept is wrapped by a Driver's Delete to say a resource was deliberately
// left in place (for example a shared network still in use). The finisher
// records it as kept, not as a failure and not as residue.
var ErrKept = errors.New("kept")

// Driver is what a provider supplies to the finisher.
type Driver interface {
	// Enumerate lists every resource that may belong to the cluster, with the
	// evidence for gates 1 and 2 filled in. It must not delete anything and
	// should include resources from Payload.Plan that still exist.
	Enumerate(ctx context.Context, p Payload) ([]Candidate, error)
	// Delete removes one resource. A resource that is already gone is success.
	// It may wrap ErrKept to leave a resource in place.
	Delete(ctx context.Context, p Payload, c Candidate) error
	// Exists reports whether the resource is still present, to verify zero
	// residue after the deletes.
	Exists(ctx context.Context, p Payload, c Candidate) (bool, error)
}

// Action is what the finisher decided for a candidate.
type Action string

// The two actions. The default is keep.
const (
	ActionDelete Action = "delete"
	ActionKeep   Action = "keep"
)

// Decision is the outcome of the three gates for one candidate.
type Decision struct {
	Candidate Candidate
	Action    Action
	// Reason is why the resource is kept, or which gates it passed.
	Reason string
}

// Decide applies the three-gate rule. The default is keep.
func Decide(p Payload, c Candidate) Decision {
	key, val := p.TagParts()
	switch {
	case p.Denied(c.ID, c.Name):
		return Decision{c, ActionKeep, "in the bring-your-own denylist (gate 3)"}
	case key == "" || c.Tags[key] != val:
		return Decision{c, ActionKeep, "does not carry the klotho tag " + p.Tag + " (gate 1)"}
	case !c.Owned:
		why := c.OwnedWhy
		if why == "" {
			why = "not confirmed as provider-owned"
		}
		return Decision{c, ActionKeep, why + " (gate 2)"}
	}
	return Decision{c, ActionDelete, "klotho tag, provider-owned, not denylisted"}
}

// Options control Run.
type Options struct {
	// Report receives the plan and progress. Nil discards it.
	Report io.Writer
	// Confirm, when set, is shown the decisions after the plan is printed and
	// returns whether to proceed. Nil proceeds (a detached host has no human).
	Confirm func([]Decision) bool
	// DryRun prints the plan and deletes nothing.
	DryRun bool
}

// Failure is a resource that could not be deleted.
type Failure struct {
	Resource Resource
	Err      string
}

// KeptResource is a Resource left in place and why.
type KeptResource struct {
	Resource Resource
	Reason   string
}

// Result is the outcome of one finisher run.
type Result struct {
	// Deleted are resources removed in this run.
	Deleted []Resource
	// Kept are resources deliberately left alone, with the reason.
	Kept []KeptResource
	// Failed are deletes that errored.
	Failed []Failure
	// Residue are owned resources that were slated for deletion and are still
	// present afterwards (failed, or reappeared). Empty means zero residue.
	Residue []Resource
	// Declined is set when Confirm said no; nothing was deleted.
	Declined bool
	// DryRun is set when nothing was deleted because of Options.DryRun.
	DryRun bool
}

// Clean reports whether the cluster's owned resources are fully reclaimed.
func (r Result) Clean() bool {
	return !r.Declined && !r.DryRun && len(r.Residue) == 0 && len(r.Failed) == 0
}

// Run is the finisher loop: enumerate, apply the three gates, print the plan,
// delete in dependency order, then verify zero residue. It is idempotent (a
// second run finds nothing to do) and tolerates resources that are already
// gone. It returns an error only when it cannot enumerate; deletion problems
// are reported in the Result.
func Run(ctx context.Context, p Payload, d Driver, o Options) (Result, error) {
	var res Result
	if err := p.Validate(); err != nil {
		return res, err
	}
	w := o.Report
	if w == nil {
		w = io.Discard
	}
	cands, err := d.Enumerate(ctx, p)
	if err != nil {
		return res, fmt.Errorf("cleanup %s: enumerating: %w", p.Cluster, err)
	}
	decisions := make([]Decision, 0, len(cands))
	for _, c := range cands {
		decisions = append(decisions, Decide(p, c))
	}
	sort.SliceStable(decisions, func(i, j int) bool { return decisions[i].Candidate.Order < decisions[j].Candidate.Order })

	var del []Decision
	for _, dc := range decisions {
		if dc.Action == ActionDelete {
			del = append(del, dc)
		} else {
			res.Kept = append(res.Kept, KeptResource{dc.Candidate.Resource(), dc.Reason})
		}
	}
	printPlan(w, p, del, res.Kept)
	if len(del) == 0 {
		return res, nil
	}
	if o.DryRun {
		res.DryRun = true
		return res, nil
	}
	if o.Confirm != nil && !o.Confirm(decisions) {
		res.Declined = true
		return res, nil
	}

	for _, dc := range del {
		c := dc.Candidate
		err := d.Delete(ctx, p, c)
		switch {
		case err == nil:
			_, _ = fmt.Fprintf(w, "deleted %s\n", c.Resource())
			res.Deleted = append(res.Deleted, c.Resource())
		case errors.Is(err, ErrKept):
			_, _ = fmt.Fprintf(w, "kept    %s: %v\n", c.Resource(), err)
			res.Kept = append(res.Kept, KeptResource{c.Resource(), err.Error()})
		default:
			_, _ = fmt.Fprintf(w, "FAILED  %s: %v\n", c.Resource(), err)
			res.Failed = append(res.Failed, Failure{c.Resource(), err.Error()})
		}
	}

	// Verify zero residue: every resource slated for deletion and not
	// deliberately kept must be gone.
	kept := map[Resource]bool{}
	for _, k := range res.Kept {
		kept[k.Resource] = true
	}
	for _, dc := range del {
		c := dc.Candidate
		if kept[c.Resource()] {
			continue
		}
		ok, err := d.Exists(ctx, p, c)
		if err != nil || ok {
			res.Residue = append(res.Residue, c.Resource())
		}
	}
	return res, nil
}

func printPlan(w io.Writer, p Payload, del []Decision, kept []KeptResource) {
	_, _ = fmt.Fprintf(w, "cleanup plan for %s (%s, %s)\n", p.Cluster, p.Provider, p.Tag)
	if len(del) == 0 {
		_, _ = fmt.Fprintln(w, "  will delete: nothing")
	}
	for _, d := range del {
		_, _ = fmt.Fprintf(w, "  will delete: %s\n", d.Candidate.Resource())
	}
	for _, k := range kept {
		_, _ = fmt.Fprintf(w, "  will keep:   %s -- %s\n", k.Resource, strings.TrimSpace(k.Reason))
	}
}
