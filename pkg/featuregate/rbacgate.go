// Package featuregate is the home for day-2 optional-feature gates: features the
// operator enables based on day-2 state (such as RBAC presence on a member cluster)
// rather than install-time values.
package featuregate

import (
	"context"
	"fmt"
	"sync"

	"go.uber.org/zap"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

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

type registeredWatch struct {
	ctrl controller.Controller
	obj  client.Object
	h    handler.TypedEventHandler[client.Object, reconcile.Request]
}

// RBACGate gates an optional feature on a member-cluster entry being registered in the
// multicluster.Provider and its ServiceAccount holding the required RBAC there. Enabled is
// a pure predicate: it verifies the requirement via SelfSubjectAccessReview on every call,
// so granting or revoking the RBAC takes effect on the next probe.
type RBACGate struct {
	clusterName string
	provider    *multicluster.Provider
	req         RBACRequirement
	log         *zap.SugaredLogger

	mu            sync.Mutex
	watches       []registeredWatch
	attachedEntry *multicluster.Entry
}

// NewRBACGate returns a gate for the member cluster clusterName and registers an OnAdd
// hook on provider that attaches the registered watches as soon as that cluster's entry
// appears with the required RBAC. An empty clusterName means the gate can never be
// enabled.
func NewRBACGate(ctx context.Context, clusterName string, provider *multicluster.Provider, req RBACRequirement, log *zap.SugaredLogger) *RBACGate {
	g := &RBACGate{clusterName: clusterName, provider: provider, req: req, log: log}
	if provider != nil && clusterName != "" {
		provider.RegisterHooks(ctx, multicluster.Hooks{
			OnAdd: func(ctx context.Context, addedClusterName string, _ multicluster.Entry) {
				if addedClusterName != g.clusterName {
					return
				}
				if enabled, reason := g.Enabled(ctx); !enabled {
					g.log.Debugf("RBAC gate for %s.%s is disabled: %s", g.req.Resource, g.req.Group, reason)
					return
				}
				g.EnsureWatches(ctx)
			},
		})
	}
	return g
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

// AddWatch registers a watch for obj with the given controller; the watch is attached to
// the member cluster entry's cache by EnsureWatches. Registration usually happens at
// controller setup, before any member entry exists.
func (g *RBACGate) AddWatch(ctrl controller.Controller, obj client.Object, h handler.TypedEventHandler[client.Object, reconcile.Request]) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.watches = append(g.watches, registeredWatch{ctrl: ctrl, obj: obj, h: h})
}

// EnsureWatches attaches the registered watches to the member cluster entry's cache if not
// already attached for that entry. Attachment happens once per entry value: a new entry
// (e.g. after credential rotation) differs by value and re-attaches, while dead sources
// from the old entry are harmless.
func (g *RBACGate) EnsureWatches(ctx context.Context) {
	if g.provider == nil || g.clusterName == "" {
		return
	}
	entry, ok := g.provider.Get(g.clusterName)
	if !ok {
		return
	}

	g.mu.Lock()
	defer g.mu.Unlock()
	if g.attachedEntry != nil && *g.attachedEntry == entry {
		return
	}
	for _, w := range g.watches {
		if err := w.ctrl.Watch(source.Kind(entry.Cluster.GetCache(), w.obj, w.h)); err != nil {
			g.log.Errorf("failed to attach watch for %T on member cluster %q: %s", w.obj, g.clusterName, err)
		}
	}
	g.attachedEntry = &entry
}
