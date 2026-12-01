package secret

import (
	"context"
	"fmt"
	"maps"
	"reflect"
	"strings"

	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1 "k8s.io/api/core/v1"
	apiErrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type Getter interface {
	GetSecret(ctx context.Context, objectKey client.ObjectKey) (corev1.Secret, error)
}

type Updater interface {
	UpdateSecret(ctx context.Context, secret corev1.Secret) error
}

type Creator interface {
	CreateSecret(ctx context.Context, secret corev1.Secret) error
}

type Deleter interface {
	DeleteSecret(ctx context.Context, key client.ObjectKey) error
}

type GetUpdater interface {
	Getter
	Updater
}

type GetUpdateCreator interface {
	Getter
	Updater
	Creator
}

type GetUpdateCreateDeleter interface {
	Getter
	Updater
	Creator
	Deleter
}

func ReadKey(ctx context.Context, getter Getter, key string, objectKey client.ObjectKey) (string, error) {
	data, err := ReadStringData(ctx, getter, objectKey)
	if err != nil {
		return "", err
	}
	if val, ok := data[key]; ok {
		return val, nil
	}
	return "", fmt.Errorf(`key "%s" not present in the Secret %s/%s`, key, objectKey.Namespace, objectKey.Name)
}

// ReadByteData reads the Data field of the secret with the given objectKey
func ReadByteData(ctx context.Context, getter Getter, objectKey client.ObjectKey) (map[string][]byte, error) {
	secret, err := getter.GetSecret(ctx, objectKey)
	if err != nil {
		return nil, err
	}
	return secret.Data, nil
}

// ReadStringData reads the StringData field of the secret with the given objectKey
func ReadStringData(ctx context.Context, getter Getter, key client.ObjectKey) (map[string]string, error) {
	secret, err := getter.GetSecret(ctx, key)
	if err != nil {
		return nil, err
	}

	return dataToStringData(secret.Data), nil
}

func dataToStringData(data map[string][]byte) map[string]string {
	stringData := make(map[string]string)
	for k, v := range data {
		stringData[k] = string(v)
	}
	return stringData
}

// UpdateField updates a single field in the secret with the provided objectKey
func UpdateField(ctx context.Context, getUpdater GetUpdater, objectKey client.ObjectKey, key, value string) error {
	secret, err := getUpdater.GetSecret(ctx, objectKey)
	if err != nil {
		return err
	}
	secret.Data[key] = []byte(value)
	return getUpdater.UpdateSecret(ctx, secret)
}

// CreateOrUpdate creates the Secret if it doesn't exist, other wise it updates it
func CreateOrUpdate(ctx context.Context, getUpdateCreator GetUpdateCreator, secret corev1.Secret) error {
	if err := getUpdateCreator.UpdateSecret(ctx, secret); err != nil {
		if SecretNotExist(err) {
			return getUpdateCreator.CreateSecret(ctx, secret)
		} else {
			return err
		}
	}
	return nil
}

// OwnerConflictError reports that a Secret exists and is not controlled by the
// resource that wants to write it.
type OwnerConflictError struct {
	NamespacedName types.NamespacedName
}

func (e OwnerConflictError) Error() string {
	return fmt.Sprintf("secret %s/%s already exists and is not managed by the operator", e.NamespacedName.Namespace, e.NamespacedName.Name)
}

// CheckOwned returns an OwnerConflictError unless the Secret's controller owner
// reference has the UID in ownerRefs[0].
func CheckOwned(s corev1.Secret, ownerRefs []metav1.OwnerReference) error {
	key := types.NamespacedName{Name: s.Name, Namespace: s.Namespace}
	if len(ownerRefs) == 0 {
		return fmt.Errorf("no owner references provided for secret %s/%s", key.Namespace, key.Name)
	}
	ref := metav1.GetControllerOf(&s)
	if ref == nil || ref.UID != ownerRefs[0].UID {
		return OwnerConflictError{NamespacedName: key}
	}
	return nil
}

// CreateOrUpdateIfOwned creates the Secret when it does not exist. When it
// exists, its controller owner reference must have the UID in ownerRefs[0].
// The update carries the resourceVersion read during the check, so a Secret
// changed after the check (including an ownerReference change in place)
// conflicts instead of being overwritten.
func CreateOrUpdateIfOwned(ctx context.Context, c GetUpdateCreator, desired corev1.Secret, ownerRefs []metav1.OwnerReference) error {
	if len(ownerRefs) == 0 {
		return fmt.Errorf("no owner references provided for secret %s/%s", desired.Namespace, desired.Name)
	}
	key := types.NamespacedName{Name: desired.Name, Namespace: desired.Namespace}
	// Set the references we check, so a create and an update both carry them.
	desired.OwnerReferences = ownerRefs

	existing, err := c.GetSecret(ctx, key)
	if err != nil {
		if !apiErrors.IsNotFound(err) {
			return err
		}
		if err := c.CreateSecret(ctx, desired); err != nil {
			if !apiErrors.IsAlreadyExists(err) {
				return err
			}
			// A concurrent reconcile of this same resource may have created it.
			// Refuse only when the winner is a different resource.
			created, getErr := c.GetSecret(ctx, key)
			if getErr != nil {
				return err
			}
			if err := CheckOwned(created, ownerRefs); err != nil {
				return err
			}
			return nil
		}
		return nil
	}

	if err := CheckOwned(existing, ownerRefs); err != nil {
		return err
	}

	desired.ResourceVersion = existing.ResourceVersion
	return c.UpdateSecret(ctx, desired)
}

// HasAllKeys returns true if the provided secret contains an element for every
// key provided. False if a single element is absent
func HasAllKeys(secret corev1.Secret, keys ...string) bool {
	for _, key := range keys {
		if _, ok := secret.Data[key]; !ok {
			return false
		}
	}
	return true
}

// EnsureSecretWithKey makes sure the Secret with the given name has a key with the given value if the key is not already present.
// if the key is present, it will return the existing value associated with this key.
func EnsureSecretWithKey(ctx context.Context, secretGetUpdateCreateDeleter GetUpdateCreateDeleter, nsName types.NamespacedName, ownerReferences []metav1.OwnerReference, key, value string) (string, error) {
	existingSecret, err0 := secretGetUpdateCreateDeleter.GetSecret(ctx, nsName)
	if err0 != nil {
		if SecretNotExist(err0) {
			s := Builder().
				SetNamespace(nsName.Namespace).
				SetName(nsName.Name).
				SetField(key, value).
				SetOwnerReferences(ownerReferences).
				Build()

			if err1 := secretGetUpdateCreateDeleter.CreateSecret(ctx, s); err1 != nil {
				return "", err1
			}
			return value, nil
		}
		return "", err0
	}
	return string(existingSecret.Data[key]), nil
}

// Exists return whether a secret with the given namespaced name exists
func Exists(ctx context.Context, secretGetter Getter, nsName types.NamespacedName) (bool, error) {
	_, err := secretGetter.GetSecret(ctx, nsName)
	if err != nil {
		if apiErrors.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// CreateOrUpdateIfNeeded creates a secret if it doesn't exist, or updates it if needed.
func CreateOrUpdateIfNeeded(ctx context.Context, getUpdateCreator GetUpdateCreator, secret corev1.Secret) error {
	// Check if the secret exists
	oldSecret, err := getUpdateCreator.GetSecret(ctx, types.NamespacedName{Name: secret.Name, Namespace: secret.Namespace})
	if err != nil {
		if apiErrors.IsNotFound(err) {
			if createErr := getUpdateCreator.CreateSecret(ctx, secret); createErr != nil {
				if !apiErrors.IsAlreadyExists(createErr) {
					return createErr
				}
				// we are here, would mean that the earlier get failed (resource is not available) but there are chances
				// that the cache was not caught up. if createErr says already exists, update the secret.
				return updateExistingSecret(ctx, getUpdateCreator, secret)
			}
			return nil
		}
		return err
	}

	// Our secret builder never sets or uses secret.stringData, so we should only rely on secret.Data.
	// Labels are compared too: a copy written before an ownership label existed has the same data,
	// and skipping it would leave the label off.
	if reflect.DeepEqual(secret.Data, oldSecret.Data) && maps.Equal(secret.Labels, oldSecret.Labels) {
		return nil
	}

	// They are different so we need to update it
	return getUpdateCreator.UpdateSecret(ctx, secret)
}

// updateExistingSecret updates the secret with the data of the one given, keeping the version of the
// secret that is stored, which an update requires.
func updateExistingSecret(ctx context.Context, getUpdateCreator GetUpdateCreator, secret corev1.Secret) error {
	existing, err := getUpdateCreator.GetSecret(ctx, types.NamespacedName{Name: secret.Name, Namespace: secret.Namespace})
	if err != nil {
		return err
	}
	secret.ResourceVersion = existing.ResourceVersion
	return getUpdateCreator.UpdateSecret(ctx, secret)
}

func SecretNotExist(err error) bool {
	if err == nil {
		return false
	}
	return apiErrors.IsNotFound(err) || strings.Contains(err.Error(), "secret not found")
}
