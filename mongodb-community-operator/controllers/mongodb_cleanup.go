package controllers

import (
	"context"
	"slices"

	"k8s.io/apimachinery/pkg/types"

	apiErrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sClient "sigs.k8s.io/controller-runtime/pkg/client"

	mdbv1 "github.com/mongodb/mongodb-kubernetes/mongodb-community-operator/api/v1"
	"github.com/mongodb/mongodb-kubernetes/pkg/util/constants"
)

// deleteOwnedSecret deletes a Secret only when this MongoDBCommunity controls it.
// The delete carries the UID and resourceVersion read during the check, so a
// Secret replaced or re-owned after the check is left alone.
func (r *ReplicaSetReconciler) deleteOwnedSecret(ctx context.Context, mdb mdbv1.MongoDBCommunity, name string) {
	secretName := types.NamespacedName{Name: name, Namespace: mdb.Namespace}

	existing, err := r.client.GetSecret(ctx, secretName)
	if err != nil {
		if apiErrors.IsNotFound(err) {
			r.log.Debugf("Secret %s was already deleted", name)
		} else {
			r.log.Warnf("Could not read secret %s before cleanup: %s", name, err)
		}
		return
	}
	if !metav1.IsControlledBy(&existing, &mdb) {
		r.log.Warnf("Skipping cleanup of secret %s: it is not managed by MongoDBCommunity %s", name, mdb.Name)
		return
	}

	if err := r.client.Delete(ctx, &existing, k8sClient.Preconditions{
		UID:             &existing.UID,
		ResourceVersion: &existing.ResourceVersion,
	}); err != nil {
		if apiErrors.IsNotFound(err) {
			r.log.Debugf("Secret %s was already deleted", name)
		} else if apiErrors.IsConflict(err) {
			r.log.Warnf("Skipping cleanup of secret %s: it changed after the owner check", name)
		} else {
			r.log.Warnf("Could not cleanup old secret %s: %s", name, err)
		}
	} else {
		r.log.Debugf("Successfully cleaned up secret: %s", name)
	}
}

// cleanupPemSecret cleans up the old pem secret generated for the agent certificate.
func (r *ReplicaSetReconciler) cleanupPemSecret(ctx context.Context, mdb mdbv1.MongoDBCommunity, lastAppliedMDBSpec mdbv1.MongoDBCommunitySpec) {
	if mdb.Spec.GetAgentAuthMode() == lastAppliedMDBSpec.GetAgentAuthMode() {
		return
	}

	if !mdb.Spec.IsAgentX509() && lastAppliedMDBSpec.IsAgentX509() {
		agentCertSecret := lastAppliedMDBSpec.GetAgentCertificateRef()
		r.deleteOwnedSecret(ctx, mdb, agentCertSecret+"-pem")
	}
}

// cleanupScramSecrets cleans up old scram secrets based on the last successful applied mongodb spec.
func (r *ReplicaSetReconciler) cleanupScramSecrets(ctx context.Context, mdb mdbv1.MongoDBCommunity, lastAppliedMDBSpec mdbv1.MongoDBCommunitySpec) {
	secretsToDelete := getScramSecretsToDelete(mdb.Spec, lastAppliedMDBSpec)

	for _, s := range secretsToDelete {
		r.deleteOwnedSecret(ctx, mdb, s)
	}
}

// cleanupConnectionStringSecrets cleans up old connection string secrets based on the last successful applied mongodb spec.
// Only secrets controlled by this MongoDBCommunity are deleted, so a spec that once named a foreign secret cannot remove it.
func (r *ReplicaSetReconciler) cleanupConnectionStringSecrets(ctx context.Context, mdb mdbv1.MongoDBCommunity, lastAppliedMDBSpec mdbv1.MongoDBCommunitySpec) {
	// Never delete the Secret a current user resolves to. An upgraded cluster
	// keeps using an owned legacy Secret, so it is not stale.
	inUse := map[string]struct{}{}
	for _, user := range mdb.GetAuthUsers() {
		name, err := r.connectionStringSecretName(ctx, mdb, user)
		if err != nil {
			r.log.Warnf("Skipping connection string secret cleanup: could not resolve the secret for user %s: %s", user.Username, err)
			return
		}
		inUse[name] = struct{}{}

		// A user can resolve to a name without a usable Secret, for example
		// when its password source is gone and the write is skipped. Keep the
		// owned legacy Secret that still serves that user until the replacement
		// is written. Cleanup deletes in this namespace, so the legacy name must
		// belong to a user that writes here.
		legacy := (mdbv1.MongoDBUser{DB: user.Database, Name: user.Username}).GetLegacyConnectionStringSecretName(mdb.Name)
		if legacy == name || user.ConnectionStringSecretNamespace != mdb.Namespace {
			continue
		}
		replacement, err := r.client.GetSecret(ctx, types.NamespacedName{Name: name, Namespace: user.ConnectionStringSecretNamespace})
		if err != nil && !apiErrors.IsNotFound(err) {
			r.log.Warnf("Skipping connection string secret cleanup: could not read the replacement for user %s: %s", user.Username, err)
			return
		}
		if err == nil && metav1.IsControlledBy(&replacement, &mdb) &&
			len(replacement.Data["connectionString.standard"]) > 0 &&
			string(replacement.Data["username"]) == user.Username {
			continue
		}

		legacySecret, err := r.client.GetSecret(ctx, types.NamespacedName{Name: legacy, Namespace: mdb.Namespace})
		if err != nil {
			if !apiErrors.IsNotFound(err) {
				r.log.Warnf("Skipping connection string secret cleanup: could not read secret %s: %s", legacy, err)
				return
			}
			continue
		}
		if metav1.IsControlledBy(&legacySecret, &mdb) && string(legacySecret.Data["username"]) == user.Username {
			inUse[legacy] = struct{}{}
		}
	}

	for _, s := range getConnectionStringSecretsToDelete(mdb.Spec, lastAppliedMDBSpec, mdb.Name, mdb.Namespace) {
		if _, ok := inUse[s]; ok {
			continue
		}
		r.deleteOwnedSecret(ctx, mdb, s)
	}
}

func getScramSecretsToDelete(currentMDBSpec mdbv1.MongoDBCommunitySpec, lastAppliedMDBSpec mdbv1.MongoDBCommunitySpec) []string {
	type user struct {
		db   string
		name string
	}
	m := map[user]string{}
	var secretsToDelete []string

	for _, mongoDBUser := range currentMDBSpec.Users {
		if mongoDBUser.DB == constants.ExternalDB {
			continue
		}
		m[user{db: mongoDBUser.DB, name: mongoDBUser.Name}] = mongoDBUser.GetScramCredentialsSecretName()
	}

	for _, mongoDBUser := range lastAppliedMDBSpec.Users {
		if mongoDBUser.DB == constants.ExternalDB {
			continue
		}
		currentScramSecretName, ok := m[user{db: mongoDBUser.DB, name: mongoDBUser.Name}]
		if !ok { // not used anymore
			secretsToDelete = append(secretsToDelete, mongoDBUser.GetScramCredentialsSecretName())
		} else if currentScramSecretName != mongoDBUser.GetScramCredentialsSecretName() { // have changed
			secretsToDelete = append(secretsToDelete, mongoDBUser.GetScramCredentialsSecretName())
		}
	}
	return secretsToDelete
}

func getConnectionStringSecretsToDelete(currentMDBSpec mdbv1.MongoDBCommunitySpec, lastAppliedMDBSpec mdbv1.MongoDBCommunitySpec, resourceName, resourceNamespace string) []string {
	type user struct {
		db   string
		name string
	}
	m := map[user]string{}
	var secretsToDelete []string

	add := func(name string) {
		if !slices.Contains(secretsToDelete, name) {
			secretsToDelete = append(secretsToDelete, name)
		}
	}

	for _, mongoDBUser := range currentMDBSpec.Users {
		if mongoDBUser.DB == constants.ExternalDB {
			continue
		}
		m[user{db: mongoDBUser.DB, name: mongoDBUser.Name}] = mongoDBUser.GetConnectionStringSecretName(resourceNamespace, resourceName)
	}

	for _, mongoDBUser := range lastAppliedMDBSpec.Users {
		if mongoDBUser.DB == constants.ExternalDB {
			continue
		}
		currentConnectionStringSecretName, isCurrent := m[user{db: mongoDBUser.DB, name: mongoDBUser.Name}]
		name := mongoDBUser.GetConnectionStringSecretName(resourceNamespace, resourceName)
		if !isCurrent || name != currentConnectionStringSecretName {
			add(name)
		}
		if mongoDBUser.ConnectionStringSecretName == "" {
			add(mongoDBUser.GetLegacyConnectionStringSecretName(resourceName))
		}
	}
	return secretsToDelete
}
