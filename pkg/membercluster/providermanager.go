package membercluster

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sync"
	"time"

	"go.uber.org/zap"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/cluster"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	restclient "k8s.io/client-go/rest"

	operatorv1 "github.com/mongodb/mongodb-kubernetes/api/operator/v1"
	"github.com/mongodb/mongodb-kubernetes/pkg/multicluster"
	"github.com/mongodb/mongodb-kubernetes/pkg/util"
)

// credentials holds everything derived from the MemberCluster CR's credential Secret.
type credentials struct {
	restConfig *restclient.Config
	// kubeconfigHash detects credential rotation: a changed hash with an unchanged CR
	// generation still rebuilds the entry.
	kubeconfigHash string
}

// providerManager owns the lifecycle of the operator's member-cluster provider entries,
// driven by the Reconciler.
type providerManager struct {
	client        client.Reader
	clientTimeout time.Duration
	provider      *multicluster.Provider
	// newCluster builds a cluster.Cluster for a member cluster's rest.Config, applying the
	// same options (scheme, watched namespaces) as any other member cluster.
	newCluster func(restConfig *restclient.Config) (cluster.Cluster, error)
	// baseCtx scopes the per-entry contexts: cancelling it (manager shutdown) stops every
	// member cluster's informers.
	baseCtx context.Context

	// opMu serialises whole ensure/remove operations, including their provider calls, so
	// the provider always reflects the latest m.entries commit. Start never takes it, so
	// shutdown does not block behind provider hooks.
	opMu sync.Mutex
	// mu guards the state shared with Start.
	mu sync.Mutex
	// entries tracks the live entry per MemberCluster CR (keyed by metadata.name).
	entries map[string]entryState
	// wg tracks the running per-entry cluster goroutines so on manager shutdown
	// we can wait to ensure all goroutines have finished.
	wg sync.WaitGroup
	// stopped is set before manager shutdown; ensure refuses new work once set.
	stopped bool
}

type entryState struct {
	clusterName    string
	cancel         context.CancelFunc
	generation     int64
	kubeconfigHash string
}

func newProviderManager(baseCtx context.Context, c client.Reader, clientTimeout time.Duration, provider *multicluster.Provider, newCluster func(restConfig *restclient.Config) (cluster.Cluster, error)) *providerManager {
	return &providerManager{
		client:        c,
		clientTimeout: clientTimeout,
		provider:      provider,
		newCluster:    newCluster,
		baseCtx:       baseCtx,
		entries:       map[string]entryState{},
	}
}

// Errors wrapping these sentinels are expected outcomes of sync rather than failures.
var (
	errClusterNameConflict = errors.New("cluster name conflict")
	errInvalidCredentials  = errors.New("invalid credentials")
)

// sync registers, rebuilds or deregisters mc's entry. Nothing at the API level enforces a
// unique spec.clusterName, so among all CRs claiming it (registered or not) the oldest
// wins, regardless of credential state or reconcile order. It returns nil when mc is
// registered, an error wrapping errClusterNameConflict or errInvalidCredentials for
// expected outcomes, and any other error for transient failures.
func (m *providerManager) sync(ctx context.Context, mc *operatorv1.MemberCluster, log *zap.SugaredLogger) error {
	var list operatorv1.MemberClusterList
	if err := m.client.List(ctx, &list, client.InNamespace(mc.Namespace)); err != nil {
		return err
	}
	if claimant := clusterNameClaimant(mc, list.Items); claimant != mc.Name {
		m.remove(ctx, mc.Name, log)
		return fmt.Errorf("%w: spec.clusterName %q is already claimed by MemberCluster %q", errClusterNameConflict, mc.Spec.ClusterName, claimant)
	}

	creds, err := m.loadCredentials(ctx, mc)
	if err != nil {
		// An entry from an earlier successful sync (if any) keeps running. The Secret watch
		// re-triggers the reconcile on any fix.
		return err
	}
	return m.ensure(ctx, mc, creds, log)
}

// loadCredentials reads the credential Secret referenced by the MemberCluster CR from
// the CR's namespace and derives the member cluster's rest.Config and a hash of the raw
// kubeconfig for rotation detection.
func (m *providerManager) loadCredentials(ctx context.Context, mc *operatorv1.MemberCluster) (*credentials, error) {
	secretName := mc.Spec.CredentialSecretRef.Name
	secret := &corev1.Secret{}
	if err := m.client.Get(ctx, types.NamespacedName{Name: secretName, Namespace: mc.Namespace}, secret); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, fmt.Errorf("%w: credential secret %q not found", errInvalidCredentials, secretName)
		}
		return nil, fmt.Errorf("reading credential secret %q: %v", secretName, err)
	}

	kubeconfig, ok := secret.Data[util.MemberClusterCredentialSecretKubeconfigKey]
	if !ok || len(kubeconfig) == 0 {
		return nil, fmt.Errorf("%w: credential secret %q has no %q key", errInvalidCredentials, secretName, util.MemberClusterCredentialSecretKubeconfigKey)
	}

	restConfig, err := clientcmd.RESTConfigFromKubeConfig(kubeconfig)
	if err != nil {
		return nil, fmt.Errorf("%w: building REST config from credential secret %q: %w", errInvalidCredentials, secretName, err)
	}
	restConfig.Timeout = m.clientTimeout

	sum := sha256.Sum256(kubeconfig)
	return &credentials{
		restConfig:     restConfig,
		kubeconfigHash: hex.EncodeToString(sum[:]),
	}, nil
}

// ensure registers the provider entry for mc, rebuilding it when the CR's generation or
// the credential hash changed. A resync or a status-only update (both leaving generation
// and hash unchanged) is a no-op.
func (m *providerManager) ensure(ctx context.Context, mc *operatorv1.MemberCluster, creds *credentials, log *zap.SugaredLogger) error {
	// Build the replacement before touching any state: construction is local (the
	// RESTMapper is lazy and the cache starts only at Start), and if it fails the old
	// entry keeps serving.
	memberCluster, err := m.newCluster(creds.restConfig)
	if err != nil {
		return fmt.Errorf("%w: creating member cluster client from credential secret %q: %w", errInvalidCredentials, mc.Spec.CredentialSecretRef.Name, err)
	}

	m.opMu.Lock()
	defer m.opMu.Unlock()
	m.mu.Lock()
	if m.stopped {
		// We are shutting down, so no need to start a new cluster.
		m.mu.Unlock()
		return nil
	}
	state, exists := m.entries[mc.Name]
	if exists && state.generation == mc.Generation && state.kubeconfigHash == creds.kubeconfigHash {
		m.mu.Unlock()
		return nil
	}
	// The provider must hold exactly one entry per clusterName. The new entry replaces mc's
	// own previous entry (its spec changed or its credentials were rotated) and any entry
	// another CR holds under the same clusterName (sync has already picked mc as the
	// claimant, e.g. an older CR was edited to claim a name a newer CR had registered).
	replaced := map[string]entryState{}
	for resourceName, other := range m.entries {
		if resourceName == mc.Name || other.clusterName == mc.Spec.ClusterName {
			replaced[resourceName] = other
			delete(m.entries, resourceName)
			// Cancelling is cheap and non-blocking, so it is safe under the lock.
			other.cancel()
		}
	}
	entryCtx, cancel := context.WithCancel(m.baseCtx)
	m.entries[mc.Name] = entryState{clusterName: mc.Spec.ClusterName, cancel: cancel, generation: mc.Generation, kubeconfigHash: creds.kubeconfigHash}

	// WaitGroup is required to track the per-entry cluster goroutines
	// so that manager can wait for them to finish during graceful shutdown.
	//
	// WaitGroup requires that its counter is incremented from zero before a Wait.
	// To statisfy this requirement we start the goroutine under the lock
	// before any potential shutdown when Wait is called.
	m.wg.Go(func() {
		if err := memberCluster.Start(entryCtx); err != nil {
			log.Errorf("Member cluster %q stopped with error: %s", mc.Spec.ClusterName, err)
		}
	})
	m.mu.Unlock()

	// Provider hooks (OnAdd/OnRemove) may block on channel sends, so they fire outside mu
	// (but under opMu, which keeps them ordered with the entries update above).
	for resourceName, other := range replaced {
		m.provider.Delete(ctx, other.clusterName, resourceName)
		if resourceName != mc.Name {
			log.Infof("MemberCluster %q is now ignored because MemberCluster %q uses the same spec.clusterName %q and takes precedence", resourceName, mc.Name, other.clusterName)
		}
	}
	m.provider.Set(ctx, mc.Spec.ClusterName, multicluster.Entry{
		Cluster:      memberCluster,
		Client:       memberCluster.GetClient(),
		ResourceName: mc.Name,
	})
	log.Infof("Member cluster %q registered", mc.Spec.ClusterName)
	return nil
}

// remove deregisters the entry built from the MemberCluster CR named resourceName (if any)
// and cancels its context, stopping the cluster's informers.
func (m *providerManager) remove(ctx context.Context, resourceName string, log *zap.SugaredLogger) {
	m.opMu.Lock()
	defer m.opMu.Unlock()
	m.mu.Lock()
	state, exists := m.entries[resourceName]
	if exists {
		delete(m.entries, resourceName)
	}
	m.mu.Unlock()

	if !exists {
		return
	}
	m.provider.Delete(ctx, state.clusterName, resourceName)
	state.cancel()
	log.Infof("Member cluster %q deregistered", state.clusterName)
}

// Start implements manager.Runnable: it blocks until the manager stops, then stops every
// live entry and waits for the per-entry cluster goroutines to drain, so the manager's
// graceful shutdown covers member-cluster teardown.
func (m *providerManager) Start(ctx context.Context) error {
	<-ctx.Done()

	m.mu.Lock()
	m.stopped = true
	cancels := make([]context.CancelFunc, 0, len(m.entries))
	for _, state := range m.entries {
		cancels = append(cancels, state.cancel)
	}
	m.mu.Unlock()

	for _, cancel := range cancels {
		cancel()
	}
	m.wg.Wait()
	return nil
}

// clusterNameClaimant deterministically resolves conflicts when multiple MemberCluster CRs
// use the same spec.clusterName, returning the name of the CR that takes precedence.
func clusterNameClaimant(mc *operatorv1.MemberCluster, others []operatorv1.MemberCluster) string {
	claimant := mc
	for i := range others {
		other := &others[i]
		if other.Name == mc.Name || other.Spec.ClusterName != mc.Spec.ClusterName {
			continue
		}
		if other.CreationTimestamp.Before(&claimant.CreationTimestamp) ||
			(other.CreationTimestamp.Equal(&claimant.CreationTimestamp) && other.Name < claimant.Name) {
			claimant = other
		}
	}
	return claimant.Name
}
