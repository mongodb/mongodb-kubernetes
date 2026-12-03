// Package featuregate is the home for day-2 optional-feature gates: features the
// operator enables based on day-2 state (such as RBAC presence on a member cluster)
// rather than install-time values.
package featuregate

import (
	"context"
	"fmt"

	authorizationv1 "k8s.io/api/authorization/v1"

	"github.com/mongodb/mongodb-kubernetes/pkg/multicluster"
)

// RBACRequirement describes the permissions a member ServiceAccount must hold for the
// gated feature to be enabled.
type RBACRequirement struct {
	Group    string
	Resource string
	Verbs    []string
}

// RBACGate gates an optional feature on a member-cluster entry being registered in the
// multicluster.Provider and its ServiceAccount holding the required RBAC there. It is
// stateless: Enabled verifies the requirement via SelfSubjectAccessReview on every call,
// so granting or revoking the RBAC takes effect on the next probe.
type RBACGate struct {
	clusterName string
	provider    *multicluster.Provider
	req         RBACRequirement
}

// NewRBACGate returns a gate for the member cluster clusterName. An empty clusterName
// means the gate can never be enabled.
func NewRBACGate(clusterName string, provider *multicluster.Provider, req RBACRequirement) *RBACGate {
	return &RBACGate{clusterName: clusterName, provider: provider, req: req}
}

// Enabled reports whether the member cluster's ServiceAccount currently holds the
// required RBAC, verified via SelfSubjectAccessReview on every call. When it does not,
// the returned reason says why; the reason is empty when enabled. It is a pure predicate:
// it mutates no state.
func (g *RBACGate) Enabled(ctx context.Context) (bool, string) {
	if g.provider == nil || g.clusterName == "" {
		return false, "no member cluster name is configured"
	}
	entry, ok := g.provider.Get(g.clusterName)
	if !ok {
		return false, fmt.Sprintf("member cluster %q is not registered", g.clusterName)
	}
	for _, verb := range g.req.Verbs {
		review := &authorizationv1.SelfSubjectAccessReview{
			Spec: authorizationv1.SelfSubjectAccessReviewSpec{
				ResourceAttributes: &authorizationv1.ResourceAttributes{
					Group:    g.req.Group,
					Resource: g.req.Resource,
					Verb:     verb,
				},
			},
		}
		if err := entry.Client.Create(ctx, review); err != nil {
			return false, fmt.Sprintf("could not check whether the ServiceAccount on member cluster %q may %s %s.%s: %s", g.clusterName, verb, g.req.Resource, g.req.Group, err)
		}
		if !review.Status.Allowed {
			return false, fmt.Sprintf("the ServiceAccount on member cluster %q is not allowed to %s %s.%s", g.clusterName, verb, g.req.Resource, g.req.Group)
		}
	}
	return true, ""
}
