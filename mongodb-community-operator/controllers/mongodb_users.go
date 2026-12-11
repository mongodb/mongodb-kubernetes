package controllers

import (
	"context"
	"fmt"

	"k8s.io/apimachinery/pkg/types"

	apiErrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	mdbv1 "github.com/mongodb/mongodb-kubernetes/mongodb-community-operator/api/v1"
	"github.com/mongodb/mongodb-kubernetes/pkg/authentication/authtypes"
	"github.com/mongodb/mongodb-kubernetes/pkg/kube/secret"
	"github.com/mongodb/mongodb-kubernetes/pkg/util/constants"
)

// ensureUserResources will check that the configured user password secrets can be found
// and will start monitor them so that the reconcile process is triggered every time these secrets are updated
func (r ReplicaSetReconciler) ensureUserResources(ctx context.Context, mdb mdbv1.MongoDBCommunity) error {
	for _, user := range mdb.GetAuthUsers() {
		if user.Database != constants.ExternalDB {
			secretNamespacedName := types.NamespacedName{Name: user.PasswordSecretName, Namespace: mdb.Namespace}
			if _, err := secret.ReadKey(ctx, r.client, user.PasswordSecretKey, secretNamespacedName); err != nil {
				if apiErrors.IsNotFound(err) {
					// check for SCRAM secret as well
					scramSecretName := types.NamespacedName{Name: user.ScramCredentialsSecretName, Namespace: mdb.Namespace}
					_, err = r.client.GetSecret(ctx, scramSecretName)
					if apiErrors.IsNotFound(err) {
						return fmt.Errorf(`user password secret: %s and scram secret: %s not found`, secretNamespacedName, scramSecretName)
					}
					r.log.Errorf(`user password secret "%s" not found: %s`, secretNamespacedName, err)
					continue
				}
				return err
			}
			r.secretWatcher.Watch(ctx, secretNamespacedName, mdb.NamespacedName())
		}
	}

	return nil
}

// connectionStringSecretName returns the Secret name this user writes to. A
// generated name is the hashed name, unless this resource already controls a
// Secret under the pre-hash name for this same user and the hashed name does
// not exist yet.
func (r ReplicaSetReconciler) connectionStringSecretName(ctx context.Context, mdb mdbv1.MongoDBCommunity, user authtypes.User) (string, error) {
	if user.ConnectionStringSecretNameExplicit {
		return user.ConnectionStringSecretName, nil
	}

	// GetAuthUsers already resolved the generated name for this user.
	generated := user.ConnectionStringSecretName
	specUser := mdbv1.MongoDBUser{DB: user.Database, Name: user.Username}
	legacy := specUser.GetLegacyConnectionStringSecretName(mdb.Name)
	if legacy == generated {
		return generated, nil
	}

	// One legacy name can match several users. It then represents at most one of
	// them, so none may reuse it. Only users that write to the same namespace can
	// compete for this Secret. An explicit user competes through the name it
	// asked for, a generated user through the legacy name.
	legacyClaims := 0
	for _, u := range mdb.GetAuthUsers() {
		if u.ConnectionStringSecretNamespace != user.ConnectionStringSecretNamespace {
			continue
		}
		claimed := u.ConnectionStringSecretName
		if !u.ConnectionStringSecretNameExplicit {
			claimed = (mdbv1.MongoDBUser{DB: u.Database, Name: u.Username}).GetLegacyConnectionStringSecretName(mdb.Name)
		}
		if claimed == legacy {
			legacyClaims++
		}
	}
	if legacyClaims > 1 {
		return generated, nil
	}

	legacySecret, err := r.client.GetSecret(ctx, types.NamespacedName{Name: legacy, Namespace: user.ConnectionStringSecretNamespace})
	if err != nil {
		if apiErrors.IsNotFound(err) {
			return generated, nil
		}
		return "", err
	}
	// Two users can normalize to one legacy name. Keep the Secret only for the
	// user it stores, so the other user gets a distinct hashed name.
	if !metav1.IsControlledBy(&legacySecret, &mdb) || string(legacySecret.Data["username"]) != user.Username {
		return generated, nil
	}

	// Keep the legacy name only while the hashed name does not exist, so two
	// Secrets never describe one user.
	if _, err := r.client.GetSecret(ctx, types.NamespacedName{Name: generated, Namespace: user.ConnectionStringSecretNamespace}); apiErrors.IsNotFound(err) {
		return legacy, nil
	} else if err != nil {
		return "", err
	}
	return generated, nil
}

// updateConnectionStringSecrets updates secrets where user specific connection strings are stored.
// The client applications can mount these secrets and connect to the mongodb cluster
func (r ReplicaSetReconciler) updateConnectionStringSecrets(ctx context.Context, mdb mdbv1.MongoDBCommunity) error {
	// Check every target secret and read every password before writing anything. A failed
	// reconcile skips cleanup, so failing on a later user would orphan earlier writes.
	type userWithPassword struct {
		user      authtypes.User
		name      string
		namespace string
		pwd       string
	}
	var toWrite []userWithPassword

	for _, user := range mdb.GetAuthUsers() {
		secretName, err := r.connectionStringSecretName(ctx, mdb, user)
		if err != nil {
			return err
		}

		existingSecret, err := r.client.GetSecret(ctx, types.NamespacedName{
			Name:      secretName,
			Namespace: user.ConnectionStringSecretNamespace,
		})
		if err != nil && !apiErrors.IsNotFound(err) {
			return err
		}
		if err == nil && !metav1.IsControlledBy(&existingSecret, &mdb) {
			return secret.OwnerConflictError{NamespacedName: types.NamespacedName{
				Name:      secretName,
				Namespace: user.ConnectionStringSecretNamespace,
			}}
		}

		pwd := ""
		if user.Database != constants.ExternalDB {
			passwordSecret := types.NamespacedName{Name: user.PasswordSecretName, Namespace: mdb.Namespace}
			pwd, err = secret.ReadKey(ctx, r.client, user.PasswordSecretKey, passwordSecret)
			if err != nil {
				if apiErrors.IsNotFound(err) {
					// users may delete the password secret once the resource is running, in
					// which case the existing connection string secret is left untouched
					r.log.Debugf("Skipping connection string secret %s: required password secret not found", secretName)
					continue
				}
				return err
			}
		}
		toWrite = append(toWrite, userWithPassword{
			user:      user,
			name:      secretName,
			namespace: user.ConnectionStringSecretNamespace,
			pwd:       pwd,
		})
	}

	for _, u := range toWrite {
		connectionStringSecret := secret.Builder().
			SetName(u.name).
			SetNamespace(u.namespace).
			SetAnnotations(u.user.ConnectionStringSecretAnnotations).
			SetField("connectionString.standard", mdb.MongoAuthUserURI(u.user, u.pwd)).
			SetField("connectionString.standardSrv", mdb.MongoAuthUserSRVURI(u.user, u.pwd)).
			SetField("username", u.user.Username).
			SetField("password", u.pwd).
			SetOwnerReferences(mdb.GetOwnerReferences()).
			Build()

		if err := secret.CreateOrUpdateIfOwned(ctx, r.client, connectionStringSecret, mdb.GetOwnerReferences()); err != nil {
			return err
		}

		secretNamespacedName := types.NamespacedName{Name: connectionStringSecret.Name, Namespace: connectionStringSecret.Namespace}
		r.secretWatcher.Watch(ctx, secretNamespacedName, mdb.NamespacedName())
	}

	return nil
}
