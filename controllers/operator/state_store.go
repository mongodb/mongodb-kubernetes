package operator

import (
	"context"
	"encoding/json"
	"fmt"

	"go.uber.org/zap"
	"golang.org/x/xerrors"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1"
	"github.com/mongodb/mongodb-kubernetes/pkg/kube"
	kubernetesClient "github.com/mongodb/mongodb-kubernetes/pkg/kube/client"
	"github.com/mongodb/mongodb-kubernetes/pkg/kube/configmap"
)

const (
	stateKey         = "state"
	deletionStateKey = "deletion"

	deletionStateWriteAttempts = 5
)

// DeletionState is the immutable bookkeeping snapshot captured before destructive cleanup starts.
// It lives next to the deployment state in the resource's state ConfigMap so a retried deletion can
// keep targeting the same Ops Manager processes, hosts and clusters even after the CR has changed.
type DeletionState struct {
	// OwnerUID identifies the resource incarnation that created this snapshot. A snapshot from a
	// different incarnation (for example a re-created resource with the same name) is never reused.
	OwnerUID     string   `json:"ownerUID"`
	ProcessNames []string `json:"processNames"`
	Hostnames    []string `json:"hostnames"`
	ClusterNames []string `json:"clusterNames"`
}

// StateStore is a wrapper for a custom, per-resource deployment state required for the operator to reconciler the resource correctly.
// It handles serialization/deserialization of any deployment state structure of type S.
// The deployment state is saved to a config map <resourceName>-state in the resource's namespace in the operator's cluster.
type StateStore[S any] struct {
	namespace       string
	resourceName    string
	ownerLabels     map[string]string
	ownerReferences []metav1.OwnerReference
	ownerUID        string
	client          kubernetesClient.Client

	data                     map[string]string
	loaded                   bool
	persistedOwnerReferences []metav1.OwnerReference
}

// ownerUIDFromReferences returns the UID of the owner that the state ConfigMap belongs to.
func ownerUIDFromReferences(ownerReferences []metav1.OwnerReference) string {
	for _, ownerReference := range ownerReferences {
		if ownerReference.UID != "" {
			return string(ownerReference.UID)
		}
	}
	return ""
}

// NewStateStore constructs a new instance of the StateStore.
// It is intended to be instantiated with each execution of the Reconcile method and therefore it is not
// designed to be thread safe.
// - owner provides the namespace, name, and labels for the config map
// - ownerReferences are set on the config map to enable garbage collection when the owner is deleted
func NewStateStore[S any](owner v1.ResourceOwner, ownerReferences []metav1.OwnerReference, client kubernetesClient.Client) *StateStore[S] {
	return &StateStore[S]{
		namespace:       owner.GetNamespace(),
		resourceName:    owner.GetName(),
		ownerLabels:     owner.GetOwnerLabels(),
		ownerReferences: ownerReferences,
		ownerUID:        ownerUIDFromReferences(ownerReferences),
		client:          client,
		data:            map[string]string{},
	}
}

func (s *StateStore[S]) read(ctx context.Context) error {
	cm := corev1.ConfigMap{}
	if err := s.client.Get(ctx, kube.ObjectKey(s.namespace, s.getStateConfigMapName()), &cm); err != nil {
		return err
	}

	s.data = cm.Data
	s.persistedOwnerReferences = cm.OwnerReferences
	// An empty or hand-edited ConfigMap can carry nil Data; setDataValue would
	// panic writing into a nil map.
	if s.data == nil {
		s.data = map[string]string{}
	}
	s.loaded = true
	return nil
}

// ensureLoaded reads the existing state ConfigMap once when the store has not interacted with it
// yet. WriteState replaces the whole ConfigMap Data, so a store that never read it would otherwise
// silently drop keys persisted by another path, including the deletion snapshot.
func (s *StateStore[S]) ensureLoaded(ctx context.Context) error {
	if s.loaded {
		return nil
	}
	if err := s.read(ctx); err != nil {
		if errors.IsNotFound(err) {
			s.loaded = true
			s.data = map[string]string{}
			return nil
		}
		return err
	}
	return nil
}

func (s *StateStore[S]) write(ctx context.Context, log *zap.SugaredLogger) error {
	dataCM := configmap.Builder().
		SetName(s.getStateConfigMapName()).
		SetLabels(s.ownerLabels).
		SetOwnerReferences(s.ownerReferences).
		SetNamespace(s.namespace).
		SetData(s.data).
		Build()

	log.Debugf("Saving deployment state to %s config map: %s", s.getStateConfigMapName(), s.data)
	return configmap.CreateOrUpdate(ctx, s.client, dataCM)
}

func (s *StateStore[S]) getStateConfigMapName() string {
	return fmt.Sprintf("%s-state", s.resourceName)
}

func (s *StateStore[S]) WriteState(ctx context.Context, state *S, log *zap.SugaredLogger) error {
	if err := s.ensureLoaded(ctx); err != nil {
		return err
	}
	if err := s.prepareNormalWrite(log); err != nil {
		return err
	}
	if err := s.setDataValue(stateKey, state); err != nil {
		return err
	}
	return s.write(ctx, log)
}

// expectedOwnerReference returns the reference this store writes for its own incarnation. With an
// authoritative UID it is the reference carrying that UID. Without one (legacy or test fixtures),
// a single fully-populated reference still establishes the logical identity, but never a prior
// incarnation UID. Other references are not evidence about this resource.
func (s *StateStore[S]) expectedOwnerReference() *metav1.OwnerReference {
	if s.ownerUID != "" {
		for i := range s.ownerReferences {
			if string(s.ownerReferences[i].UID) == s.ownerUID {
				return &s.ownerReferences[i]
			}
		}
		return nil
	}
	if len(s.ownerReferences) == 1 && s.ownerReferences[0].Kind != "" && s.ownerReferences[0].Name != "" {
		return &s.ownerReferences[0]
	}
	return nil
}

// ownerIdentityGroup returns the API group of an owner reference, falling back to the raw
// apiVersion when it cannot be parsed.
func ownerIdentityGroup(apiVersion string) string {
	groupVersion, err := schema.ParseGroupVersion(apiVersion)
	if err != nil {
		return apiVersion
	}
	return groupVersion.Group
}

// sameLogicalOwnerIdentity reports whether two references point at the same logical resource
// identity (API group, kind and name), regardless of incarnation UID.
func sameLogicalOwnerIdentity(expected, candidate metav1.OwnerReference) bool {
	return expected.Kind == candidate.Kind &&
		expected.Name == candidate.Name &&
		ownerIdentityGroup(expected.APIVersion) == ownerIdentityGroup(candidate.APIVersion)
}

// prepareNormalWrite rejects a state ConfigMap that is owned by a foreign logical resource, before
// any state or owner reference is rewritten. Only the same API group, kind and name may be adopted;
// a previous incarnation of that identity has its deletion snapshot dropped, while references of
// unrelated co-owners are preserved. A same-name resource of another kind may still be alive and
// finalizing, so its state and snapshot are never treated as stale merely because the UIDs differ.
func (s *StateStore[S]) prepareNormalWrite(log *zap.SugaredLogger) error {
	raw, hasSnapshot := s.data[deletionStateKey]

	expected := s.expectedOwnerReference()
	if expected == nil {
		// Without an authoritative current owner there is no way to attribute existing ownership.
		if hasSnapshot || len(s.persistedOwnerReferences) > 0 {
			return s.unprovenDeletionOwnerError(snapshotOwnerUID(raw))
		}
		return nil
	}

	priorIncarnationUIDs := make([]string, 0, len(s.persistedOwnerReferences))
	currentIncarnationFound := false
	foreignOwnerFound := false
	for _, ref := range s.persistedOwnerReferences {
		if sameLogicalOwnerIdentity(*expected, ref) {
			if string(ref.UID) == s.ownerUID {
				currentIncarnationFound = true
			} else if ref.UID != "" {
				priorIncarnationUIDs = append(priorIncarnationUIDs, string(ref.UID))
			}
			continue
		}
		foreignOwnerFound = true
	}

	if foreignOwnerFound && len(priorIncarnationUIDs) == 0 && !currentIncarnationFound {
		return s.unprovenDeletionOwnerError(snapshotOwnerUID(raw))
	}

	if !hasSnapshot {
		if foreignOwnerFound {
			s.mergePersistedCoOwners(expected)
		}
		return nil
	}

	snapshotOwner := snapshotOwnerUID(raw)
	if snapshotOwner != "" && snapshotOwner == s.ownerUID {
		// Snapshot of the active incarnation: a normal state write must not lose cleanup targets
		// while the finalizer is still being removed.
		if foreignOwnerFound {
			s.mergePersistedCoOwners(expected)
		}
		return nil
	}

	if snapshotOwner == "" {
		if len(priorIncarnationUIDs) > 0 {
			s.adoptPreviousIncarnation(expected, log)
			return nil
		}
		if currentIncarnationFound {
			// A malformed snapshot of the active incarnation is kept; deletion reads fail closed.
			if foreignOwnerFound {
				s.mergePersistedCoOwners(expected)
			}
			return nil
		}
		return s.unprovenDeletionOwnerError(snapshotOwner)
	}

	if !containsOwnerUID(priorIncarnationUIDs, snapshotOwner) {
		return s.unprovenDeletionOwnerError(snapshotOwner)
	}

	s.adoptPreviousIncarnation(expected, log)
	return nil
}

// snapshotOwnerUID returns the owner UID named by a deletion snapshot, or an empty string when the
// value is absent or cannot be parsed.
func snapshotOwnerUID(raw string) string {
	if raw == "" {
		return ""
	}
	snapshot := &DeletionState{}
	if err := json.Unmarshal([]byte(raw), snapshot); err != nil {
		return ""
	}
	return snapshot.OwnerUID
}

func containsOwnerUID(uids []string, uid string) bool {
	for _, candidate := range uids {
		if candidate == uid {
			return true
		}
	}
	return false
}

// adoptPreviousIncarnation drops the previous incarnation's deletion key and replaces its owner
// reference with the current one, preserving references belonging to other logical owners.
func (s *StateStore[S]) adoptPreviousIncarnation(expected *metav1.OwnerReference, log *zap.SugaredLogger) {
	delete(s.data, deletionStateKey)
	s.mergePersistedCoOwners(expected)
	log.Infof("Adopting state ConfigMap %s/%s from a previous incarnation while preserving co-owner references", s.namespace, s.getStateConfigMapName())
}

// mergePersistedCoOwners keeps owner references of unrelated logical owners that were already on
// the state ConfigMap. References of this resource identity are replaced by the current one, and
// the current reference is never duplicated.
func (s *StateStore[S]) mergePersistedCoOwners(expected *metav1.OwnerReference) {
	ownerReferences := make([]metav1.OwnerReference, 0, len(s.ownerReferences)+len(s.persistedOwnerReferences))
	ownerReferences = append(ownerReferences, s.ownerReferences...)
	for _, ref := range s.persistedOwnerReferences {
		if sameLogicalOwnerIdentity(*expected, ref) {
			continue
		}
		if string(ref.UID) == s.ownerUID || hasOwnerReferenceUID(ownerReferences, string(ref.UID)) {
			continue
		}
		ownerReferences = append(ownerReferences, ref)
	}
	s.ownerReferences = ownerReferences
}

func hasOwnerReferenceUID(ownerReferences []metav1.OwnerReference, uid string) bool {
	for _, ref := range ownerReferences {
		if string(ref.UID) == uid {
			return true
		}
	}
	return false
}

func (s *StateStore[S]) unprovenDeletionOwnerError(snapshotOwnerUID string) error {
	return xerrors.Errorf("deletion state in %s/%s (owner UID %q) cannot be attributed to this resource incarnation; refusing to rewrite the state ConfigMap because it may belong to a live foreign owner", s.namespace, s.getStateConfigMapName(), snapshotOwnerUID)
}

func (s *StateStore[S]) ReadState(ctx context.Context) (*S, error) {
	state := new(S)

	// If we don't find the state ConfigMap, return an error
	if err := s.read(ctx); err != nil {
		return nil, err
	}

	// Deserialize the state
	if ok, err := s.getDataValue(stateKey, state); err != nil {
		return nil, err
	} else if !ok {
		// if we don't have state key it's like we don't have state at all
		return nil, errors.NewNotFound(schema.GroupResource{}, s.getStateConfigMapName())
	} else {
		return state, nil
	}
}

// WriteDeletionState persists the deletion snapshot next to the regular deployment state.
// A snapshot is immutable for a resource incarnation: an existing snapshot is never replaced,
// malformed or mismatching snapshots are never overwritten, and a snapshot from a different owner
// UID is rejected so cleanup cannot proceed against another incarnation's data.
//
// The state ConfigMap is created exclusively when absent. When it already exists, its fetched
// metadata and resource version are preserved and only the deletion key is updated; a conflict with
// an intervening writer is retried by re-reading and re-validating the snapshot.
func (s *StateStore[S]) WriteDeletionState(ctx context.Context, state *DeletionState, log *zap.SugaredLogger) error {
	if state == nil {
		return xerrors.New("cannot write nil deletion state")
	}
	if state.OwnerUID == "" {
		return xerrors.New("cannot write deletion state without an owner UID")
	}
	if err := s.requireCurrentOwnerUID(); err != nil {
		return err
	}
	if state.OwnerUID != s.ownerUID {
		return xerrors.Errorf("cannot write deletion state for owner UID %q into %s/%s owned by %q", state.OwnerUID, s.namespace, s.getStateConfigMapName(), s.ownerUID)
	}

	var lastErr error
	for attempt := 0; attempt < deletionStateWriteAttempts; attempt++ {
		err := s.writeDeletionStateOnce(ctx, state, log)
		if err == nil {
			return nil
		}
		if !errors.IsConflict(err) && !errors.IsAlreadyExists(err) {
			return err
		}
		lastErr = err
		log.Infof("Retrying deletion state write to %s/%s after an intervening writer: %s", s.namespace, s.getStateConfigMapName(), err)
	}

	return xerrors.Errorf("could not persist deletion state in %s/%s after %d attempts: %w", s.namespace, s.getStateConfigMapName(), deletionStateWriteAttempts, lastErr)
}

func (s *StateStore[S]) writeDeletionStateOnce(ctx context.Context, state *DeletionState, log *zap.SugaredLogger) error {
	cm, err := s.getStateConfigMap(ctx)
	if err != nil {
		if !errors.IsNotFound(err) {
			return err
		}

		// Create exclusively so a concurrent writer cannot be silently overwritten.
		newCM := configmap.Builder().
			SetName(s.getStateConfigMapName()).
			SetLabels(s.ownerLabels).
			SetOwnerReferences(s.ownerReferences).
			SetNamespace(s.namespace).
			Build()
		if err := s.setConfigMapDataValue(&newCM, deletionStateKey, state); err != nil {
			return err
		}
		if err := s.client.CreateConfigMap(ctx, newCM); err != nil {
			return err
		}
		s.syncDataFromConfigMap(&newCM)
		log.Infof("Saved deletion state to %s config map", s.getStateConfigMapName())
		return nil
	}

	if err := s.validateStateConfigMapOwnership(cm); err != nil {
		return err
	}

	existing, err := s.deletionStateFromConfigMap(cm)
	if err == nil {
		s.syncDataFromConfigMap(cm)
		log.Infof("Deletion state for owner UID %q already exists in %s/%s; retaining the original snapshot", existing.OwnerUID, s.namespace, s.getStateConfigMapName())
		return nil
	}
	if !errors.IsNotFound(err) {
		return err
	}

	if err := s.setConfigMapDataValue(cm, deletionStateKey, state); err != nil {
		return err
	}
	log.Debugf("Saving deletion state to %s config map: %s", s.getStateConfigMapName(), cm.Data)
	if err := s.client.UpdateConfigMap(ctx, *cm); err != nil {
		return err
	}
	s.syncDataFromConfigMap(cm)
	return nil
}

// ReadDeletionState returns the deletion snapshot persisted in the state ConfigMap.
// A missing snapshot is reported as a NotFound error so callers can distinguish it from a malformed
// snapshot or a read failure, both of which are returned as errors.
func (s *StateStore[S]) ReadDeletionState(ctx context.Context) (*DeletionState, error) {
	if err := s.requireCurrentOwnerUID(); err != nil {
		return nil, err
	}

	cm, err := s.getStateConfigMap(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.validateStateConfigMapOwnership(cm); err != nil {
		return nil, err
	}

	state, err := s.deletionStateFromConfigMap(cm)
	if err != nil {
		return nil, err
	}
	s.syncDataFromConfigMap(cm)
	return state, nil
}

// syncDataFromConfigMap keeps the store's cache aligned with the last successfully read or written
// ConfigMap. StateStore.WriteState writes the whole cached map, so without this a later deployment
// state write would drop keys (such as the deletion snapshot) that were persisted by a separate
// ConfigMap read/update path.
func (s *StateStore[S]) syncDataFromConfigMap(cm *corev1.ConfigMap) {
	s.persistedOwnerReferences = cm.OwnerReferences
	if cm.Data == nil {
		s.data = map[string]string{}
		return
	}
	s.data = cm.Data
}

// requireCurrentOwnerUID makes deletion bookkeeping fail closed when the store cannot identify the
// current resource incarnation. Normal deployment state reads and writes do not use this check.
func (s *StateStore[S]) requireCurrentOwnerUID() error {
	if s.ownerUID == "" {
		return xerrors.Errorf("cannot read or write deletion state in %s/%s without an authoritative current owner UID", s.namespace, s.getStateConfigMapName())
	}
	return nil
}

// validateStateConfigMapOwnership rejects a state ConfigMap that belongs to a different resource
// incarnation. Additional owner references are allowed and preserved; a ConfigMap without owner
// references is preserved as-is rather than reparented.
func (s *StateStore[S]) validateStateConfigMapOwnership(cm *corev1.ConfigMap) error {
	if len(cm.OwnerReferences) == 0 {
		return nil
	}
	for _, ownerReference := range cm.OwnerReferences {
		if string(ownerReference.UID) == s.ownerUID {
			return nil
		}
	}
	return xerrors.Errorf("state ConfigMap %s/%s does not belong to the current owner UID %q", s.namespace, s.getStateConfigMapName(), s.ownerUID)
}

func (s *StateStore[S]) getStateConfigMap(ctx context.Context) (*corev1.ConfigMap, error) {
	cm := &corev1.ConfigMap{}
	if err := s.client.Get(ctx, kube.ObjectKey(s.namespace, s.getStateConfigMapName()), cm); err != nil {
		return nil, err
	}
	return cm, nil
}

func (s *StateStore[S]) deletionStateFromConfigMap(cm *corev1.ConfigMap) (*DeletionState, error) {
	jsonStr, ok := cm.Data[deletionStateKey]
	if !ok {
		return nil, errors.NewNotFound(schema.GroupResource{}, s.getStateConfigMapName())
	}

	state := &DeletionState{}
	if err := json.Unmarshal([]byte(jsonStr), state); err != nil {
		return nil, xerrors.Errorf("cannot unmarshal deletion state %s/%s key %s from the value: %s: %w", s.namespace, s.getStateConfigMapName(), deletionStateKey, jsonStr, err)
	}
	if state.OwnerUID == "" {
		return nil, xerrors.Errorf("deletion state in %s/%s has an empty owner UID", s.namespace, s.getStateConfigMapName())
	}
	if state.OwnerUID != s.ownerUID {
		return nil, xerrors.Errorf("deletion state in %s/%s belongs to owner UID %q, not %q", s.namespace, s.getStateConfigMapName(), state.OwnerUID, s.ownerUID)
	}

	return state, nil
}

func (s *StateStore[S]) getDataValue(key string, obj any) (bool, error) {
	if jsonStr, ok := s.data[key]; !ok {
		return false, nil
	} else {
		if err := json.Unmarshal([]byte(jsonStr), obj); err != nil {
			return true, xerrors.Errorf("cannot unmarshal deployment state %s/%s key %s from the value: %s: %w", s.namespace, s.getStateConfigMapName(), key, jsonStr, err)
		}
	}

	return true, nil
}

func (s *StateStore[S]) setDataValue(key string, value any) error {
	jsonStr, err := s.marshalDataValue(key, value)
	if err != nil {
		return err
	}
	s.data[key] = jsonStr
	return nil
}

func (s *StateStore[S]) setConfigMapDataValue(cm *corev1.ConfigMap, key string, value any) error {
	jsonStr, err := s.marshalDataValue(key, value)
	if err != nil {
		return err
	}
	if cm.Data == nil {
		cm.Data = map[string]string{}
	}
	cm.Data[key] = jsonStr
	return nil
}

func (s *StateStore[S]) marshalDataValue(key string, value any) (string, error) {
	jsonBytes, err := json.Marshal(value)
	if err != nil {
		return "", xerrors.Errorf("cannot marshal deployment state %s/%s key %s from the value: %v: %w", s.namespace, s.getStateConfigMapName(), key, value, err)
	}
	return string(jsonBytes), nil
}
