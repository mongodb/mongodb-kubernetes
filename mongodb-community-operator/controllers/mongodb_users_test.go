package controllers

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/types"

	apiErrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1"
	mdbv1 "github.com/mongodb/mongodb-kubernetes/mongodb-community-operator/api/v1"
	kubeClient "github.com/mongodb/mongodb-kubernetes/pkg/kube/client"
	"github.com/mongodb/mongodb-kubernetes/pkg/kube/secret"
)

func secretOwnershipScramUser(name, scram string) mdbv1.MongoDBUser {
	return mdbv1.MongoDBUser{
		Name:                       name,
		DB:                         "admin",
		PasswordSecretRef:          v1.SecretKeyReference{Name: "password-secret-name"},
		Roles:                      []mdbv1.Role{},
		ScramCredentialsSecretName: scram,
	}
}

func secretOwnershipReconciler(t *testing.T, mdb *mdbv1.MongoDBCommunity) *ReplicaSetReconciler {
	t.Helper()
	mgr := kubeClient.NewManager(context.Background(), mdb)
	require.NoError(t, createUserPasswordSecret(context.Background(), mgr.Client, *mdb, "password-secret-name", "pass"))
	return NewReconciler(mgr, "fake-mongodbRepoUrl", "fake-mongodbImage", "ubi8", "fake-agentImage", "fake-versionUpgradeHookImage", "fake-readinessProbeImage")
}

func TestNewClusterUsesHashedConnectionStringName(t *testing.T) {
	ctx := context.Background()
	mdb := newScramReplicaSet(secretOwnershipScramUser("testUser", "testuser-scram"))
	mdb.UID = "mdb-uid"
	r := secretOwnershipReconciler(t, &mdb)

	require.NoError(t, r.updateConnectionStringSecrets(ctx, mdb))

	authUser := mdb.GetAuthUsers()[0]
	legacy := mdb.Spec.Users[0].GetLegacyConnectionStringSecretName(mdb.Name)
	require.NotEqual(t, legacy, authUser.ConnectionStringSecretName)

	_, err := r.client.GetSecret(ctx, types.NamespacedName{Name: authUser.ConnectionStringSecretName, Namespace: mdb.Namespace})
	require.NoError(t, err)
	_, err = r.client.GetSecret(ctx, types.NamespacedName{Name: legacy, Namespace: mdb.Namespace})
	require.True(t, apiErrors.IsNotFound(err), "the pre-hash name must not be created for a new cluster")
}

func TestOwnedLegacyConnectionStringNameIsReused(t *testing.T) {
	ctx := context.Background()
	mdb := newScramReplicaSet(secretOwnershipScramUser("testUser", "testuser-scram"))
	mdb.UID = "mdb-uid"
	r := secretOwnershipReconciler(t, &mdb)

	authUser := mdb.GetAuthUsers()[0]
	legacy := mdb.Spec.Users[0].GetLegacyConnectionStringSecretName(mdb.Name)
	require.NotEqual(t, legacy, authUser.ConnectionStringSecretName)

	existing := secret.Builder().
		SetName(legacy).
		SetNamespace(mdb.Namespace).
		SetField("username", "testUser").
		SetOwnerReferences(mdb.GetOwnerReferences()).
		Build()
	require.NoError(t, r.client.CreateSecret(ctx, existing))

	require.NoError(t, r.updateConnectionStringSecrets(ctx, mdb))

	// Cleanup runs in the same reconcile, after the write. It must keep the
	// Secret the write path chose, even though a hashed name also exists.
	r.cleanupConnectionStringSecrets(ctx, mdb, mdb.Spec)

	updated, err := r.client.GetSecret(ctx, types.NamespacedName{Name: legacy, Namespace: mdb.Namespace})
	require.NoError(t, err)
	require.Equal(t, "testUser", string(updated.Data["username"]))

	_, err = r.client.GetSecret(ctx, types.NamespacedName{Name: authUser.ConnectionStringSecretName, Namespace: mdb.Namespace})
	require.True(t, apiErrors.IsNotFound(err), "an owned legacy name must not get a second secret")
}

func TestForeignLegacyConnectionStringNameIsNotAdopted(t *testing.T) {
	ctx := context.Background()
	mdb := newScramReplicaSet(secretOwnershipScramUser("testUser", "testuser-scram"))
	mdb.UID = "mdb-uid"
	r := secretOwnershipReconciler(t, &mdb)

	authUser := mdb.GetAuthUsers()[0]
	legacy := mdb.Spec.Users[0].GetLegacyConnectionStringSecretName(mdb.Name)

	foreign := secret.Builder().
		SetName(legacy).
		SetNamespace(mdb.Namespace).
		SetField("username", "foreign").
		SetOwnerReferences([]metav1.OwnerReference{{
			APIVersion: mdbv1.GroupVersion.String(),
			Kind:       "MongoDBCommunity",
			Name:       "another",
			UID:        "another-uid",
			Controller: new(true),
		}}).
		Build()
	require.NoError(t, r.client.CreateSecret(ctx, foreign))

	require.NoError(t, r.updateConnectionStringSecrets(ctx, mdb),
		"a foreign legacy name must not block the hashed name")

	created, err := r.client.GetSecret(ctx, types.NamespacedName{Name: authUser.ConnectionStringSecretName, Namespace: mdb.Namespace})
	require.NoError(t, err)
	require.Equal(t, "testUser", string(created.Data["username"]))

	untouched, err := r.client.GetSecret(ctx, types.NamespacedName{Name: legacy, Namespace: mdb.Namespace})
	require.NoError(t, err)
	require.Equal(t, "foreign", string(untouched.Data["username"]))
}

// A user that used to set an explicit name equal to the legacy generated name,
// then unset it, keeps the Secret the write path still updates.
func TestExplicitLegacyNameIsKeptWhenUnset(t *testing.T) {
	ctx := context.Background()
	mdb := newScramReplicaSet(secretOwnershipScramUser("testUser", "testuser-scram"))
	mdb.UID = "mdb-uid"
	r := secretOwnershipReconciler(t, &mdb)

	legacy := mdb.Spec.Users[0].GetLegacyConnectionStringSecretName(mdb.Name)
	lastApplied := mdb.Spec.DeepCopy()
	lastApplied.Users[0].ConnectionStringSecretName = legacy

	existing := secret.Builder().
		SetName(legacy).
		SetNamespace(mdb.Namespace).
		SetField("username", "testUser").
		SetOwnerReferences(mdb.GetOwnerReferences()).
		Build()
	require.NoError(t, r.client.CreateSecret(ctx, existing))

	require.NoError(t, r.updateConnectionStringSecrets(ctx, mdb))
	r.cleanupConnectionStringSecrets(ctx, mdb, *lastApplied)

	updated, err := r.client.GetSecret(ctx, types.NamespacedName{Name: legacy, Namespace: mdb.Namespace})
	require.NoError(t, err, "cleanup must keep the Secret the write path selected")
	require.Equal(t, "testUser", string(updated.Data["username"]))
}

// A chosen name equal to the hashed name is explicit, so the legacy fallback
// must not override it.
func TestExplicitHashedNameIsNotReplacedByLegacy(t *testing.T) {
	ctx := context.Background()
	mdb := newScramReplicaSet(secretOwnershipScramUser("testUser", "testuser-scram"))
	mdb.UID = "mdb-uid"
	generated := mdb.Spec.Users[0].GetConnectionStringSecretName(mdb.Namespace, mdb.Name)
	mdb.Spec.Users[0].ConnectionStringSecretName = generated
	r := secretOwnershipReconciler(t, &mdb)

	legacy := mdb.Spec.Users[0].GetLegacyConnectionStringSecretName(mdb.Name)
	existing := secret.Builder().
		SetName(legacy).
		SetNamespace(mdb.Namespace).
		SetField("username", "testUser").
		SetOwnerReferences(mdb.GetOwnerReferences()).
		Build()
	require.NoError(t, r.client.CreateSecret(ctx, existing))

	require.NoError(t, r.updateConnectionStringSecrets(ctx, mdb))

	created, err := r.client.GetSecret(ctx, types.NamespacedName{Name: generated, Namespace: mdb.Namespace})
	require.NoError(t, err, "an explicit name must be used even when it equals the hashed name")
	require.Equal(t, "testUser", string(created.Data["username"]))
}

// Two users can normalize to one legacy name, so neither may adopt it. Each
// user gets a distinct hashed name and the ambiguous Secret is left alone.
func TestLegacyNameIsNotSharedByTwoUsers(t *testing.T) {
	ctx := context.Background()
	mdb := newScramReplicaSet(secretOwnershipScramUser("alice", "alice-scram"), secretOwnershipScramUser("Alice", "upper-alice-scram"))
	mdb.UID = "mdb-uid"
	r := secretOwnershipReconciler(t, &mdb)

	legacy := mdb.Spec.Users[0].GetLegacyConnectionStringSecretName(mdb.Name)
	require.Equal(t, legacy, mdb.Spec.Users[1].GetLegacyConnectionStringSecretName(mdb.Name))

	existing := secret.Builder().
		SetName(legacy).
		SetNamespace(mdb.Namespace).
		SetField("username", "alice").
		SetOwnerReferences(mdb.GetOwnerReferences()).
		Build()
	require.NoError(t, r.client.CreateSecret(ctx, existing))

	require.NoError(t, r.updateConnectionStringSecrets(ctx, mdb))

	shared, err := r.client.GetSecret(ctx, types.NamespacedName{Name: legacy, Namespace: mdb.Namespace})
	require.NoError(t, err)
	require.Equal(t, "alice", string(shared.Data["username"]))

	lowerName := mdb.Spec.Users[0].GetConnectionStringSecretName(mdb.Namespace, mdb.Name)
	upperName := mdb.Spec.Users[1].GetConnectionStringSecretName(mdb.Namespace, mdb.Name)
	require.NotEqual(t, lowerName, upperName)
	for name, want := range map[string]string{lowerName: "alice", upperName: "Alice"} {
		created, err := r.client.GetSecret(ctx, types.NamespacedName{Name: name, Namespace: mdb.Namespace})
		require.NoError(t, err)
		require.Equal(t, want, string(created.Data["username"]))
	}
}

func TestLegacyConnectionStringIsKeptUntilReplacementIsWritten(t *testing.T) {
	ctx := context.Background()
	mdb := newScramReplicaSet(secretOwnershipScramUser("alice", "alice-scram"), secretOwnershipScramUser("Alice", "upper-alice-scram"))
	mdb.UID = "mdb-uid"
	passwordRef := mdb.Spec.Users[0].PasswordSecretRef
	mdb.Spec.Users[0].PasswordSecretRef = v1.SecretKeyReference{Name: "missing-password"}
	r := secretOwnershipReconciler(t, &mdb)

	legacy := mdb.Spec.Users[0].GetLegacyConnectionStringSecretName(mdb.Name)
	require.Equal(t, legacy, mdb.Spec.Users[1].GetLegacyConnectionStringSecretName(mdb.Name))

	existing := secret.Builder().
		SetName(legacy).
		SetNamespace(mdb.Namespace).
		SetField("username", "alice").
		SetField("connectionString.standard", "mongodb://alice:old-password@my-rs-0.my-ns.svc.cluster.local:27017").
		SetOwnerReferences(mdb.GetOwnerReferences()).
		Build()
	require.NoError(t, r.client.CreateSecret(ctx, existing))

	lastApplied := mdb.Spec.DeepCopy()
	lastApplied.Users = lastApplied.Users[:1]

	require.NoError(t, r.updateConnectionStringSecrets(ctx, mdb))
	r.cleanupConnectionStringSecrets(ctx, mdb, *lastApplied)

	kept, err := r.client.GetSecret(ctx, types.NamespacedName{Name: legacy, Namespace: mdb.Namespace})
	require.NoError(t, err, "cleanup must keep the legacy Secret until alice has a replacement")
	require.Equal(t, "alice", string(kept.Data["username"]))
	require.Equal(t, existing.Data["connectionString.standard"], kept.Data["connectionString.standard"])

	lastApplied = mdb.Spec.DeepCopy()
	mdb.Spec.Users[0].PasswordSecretRef = passwordRef
	require.NoError(t, r.updateConnectionStringSecrets(ctx, mdb))

	replacement := mdb.Spec.Users[0].GetConnectionStringSecretName(mdb.Namespace, mdb.Name)
	written, err := r.client.GetSecret(ctx, types.NamespacedName{Name: replacement, Namespace: mdb.Namespace})
	require.NoError(t, err)
	require.Equal(t, "alice", string(written.Data["username"]))
	require.NotEmpty(t, string(written.Data["connectionString.standard"]))

	r.cleanupConnectionStringSecrets(ctx, mdb, *lastApplied)

	_, err = r.client.GetSecret(ctx, types.NamespacedName{Name: legacy, Namespace: mdb.Namespace})
	require.True(t, apiErrors.IsNotFound(err), "cleanup must remove the legacy Secret once the replacement is written")
}

// An explicit name, or another target namespace, means the other user does not
// resolve to the legacy Secret. The only user that can claim it reuses it.
func TestLegacyNameIsReusedWhenNoOtherUserResolvesToIt(t *testing.T) {
	cases := map[string]func(*mdbv1.MongoDBUser){
		"explicit name": func(u *mdbv1.MongoDBUser) {
			u.ConnectionStringSecretName = "other-secret"
		},
		"other namespace": func(u *mdbv1.MongoDBUser) {
			u.ConnectionStringSecretNamespace = "other-namespace"
		},
	}

	for name, configure := range cases {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			mdb := newScramReplicaSet(secretOwnershipScramUser("alice", "alice-scram"), secretOwnershipScramUser("Alice", "upper-alice-scram"))
			configure(&mdb.Spec.Users[1])
			mdb.UID = "mdb-uid"
			r := secretOwnershipReconciler(t, &mdb)

			legacy := mdb.Spec.Users[0].GetLegacyConnectionStringSecretName(mdb.Name)
			require.Equal(t, legacy, mdb.Spec.Users[1].GetLegacyConnectionStringSecretName(mdb.Name))

			existing := secret.Builder().
				SetName(legacy).
				SetNamespace(mdb.Namespace).
				SetField("username", "alice").
				SetOwnerReferences(mdb.GetOwnerReferences()).
				Build()
			require.NoError(t, r.client.CreateSecret(ctx, existing))

			require.NoError(t, r.updateConnectionStringSecrets(ctx, mdb))

			reused, err := r.client.GetSecret(ctx, types.NamespacedName{Name: legacy, Namespace: mdb.Namespace})
			require.NoError(t, err)
			require.Equal(t, "alice", string(reused.Data["username"]))
			require.NotEmpty(t, string(reused.Data["connectionString.standard"]),
				"the only user that can claim the legacy name must reuse it")

			hashed := mdb.Spec.Users[0].GetConnectionStringSecretName(mdb.Namespace, mdb.Name)
			_, err = r.client.GetSecret(ctx, types.NamespacedName{Name: hashed, Namespace: mdb.Namespace})
			require.True(t, apiErrors.IsNotFound(err), "a hashed Secret must not be created next to the reused legacy Secret")
		})
	}
}

// An explicit name that is the legacy name targets the same Secret, so the
// generated user must use the hashed name and the explicit user keeps the name.
func TestLegacyNameIsKeptForAnExplicitUserInTheSameNamespace(t *testing.T) {
	ctx := context.Background()
	mdb := newScramReplicaSet(secretOwnershipScramUser("alice", "alice-scram"), secretOwnershipScramUser("Alice", "upper-alice-scram"))
	mdb.UID = "mdb-uid"

	legacy := mdb.Spec.Users[0].GetLegacyConnectionStringSecretName(mdb.Name)
	require.Equal(t, legacy, mdb.Spec.Users[1].GetLegacyConnectionStringSecretName(mdb.Name))
	mdb.Spec.Users[1].ConnectionStringSecretName = legacy

	r := secretOwnershipReconciler(t, &mdb)

	existing := secret.Builder().
		SetName(legacy).
		SetNamespace(mdb.Namespace).
		SetField("username", "alice").
		SetOwnerReferences(mdb.GetOwnerReferences()).
		Build()
	require.NoError(t, r.client.CreateSecret(ctx, existing))

	require.NoError(t, r.updateConnectionStringSecrets(ctx, mdb))

	explicit, err := r.client.GetSecret(ctx, types.NamespacedName{Name: legacy, Namespace: mdb.Namespace})
	require.NoError(t, err)
	require.Equal(t, "Alice", string(explicit.Data["username"]), "the explicit user keeps the name it asked for")

	hashed := mdb.Spec.Users[0].GetConnectionStringSecretName(mdb.Namespace, mdb.Name)
	generated, err := r.client.GetSecret(ctx, types.NamespacedName{Name: hashed, Namespace: mdb.Namespace})
	require.NoError(t, err, "the generated user must not share the explicit target")
	require.Equal(t, "alice", string(generated.Data["username"]))
}

// A legacy Secret belongs to the user it stores. A removed user can leave one
// under a name a current user normalizes to, and that user must not adopt it.
func TestLegacySecretForAnotherUserIsNotAdopted(t *testing.T) {
	ctx := context.Background()
	mdb := newScramReplicaSet(secretOwnershipScramUser("testUser", "testuser-scram"))
	mdb.UID = "mdb-uid"
	r := secretOwnershipReconciler(t, &mdb)

	legacy := mdb.Spec.Users[0].GetLegacyConnectionStringSecretName(mdb.Name)
	existing := secret.Builder().
		SetName(legacy).
		SetNamespace(mdb.Namespace).
		SetField("username", "removed-user").
		SetField("password", "old-password").
		SetOwnerReferences(mdb.GetOwnerReferences()).
		Build()
	require.NoError(t, r.client.CreateSecret(ctx, existing))

	require.NoError(t, r.updateConnectionStringSecrets(ctx, mdb))

	untouched, err := r.client.GetSecret(ctx, types.NamespacedName{Name: legacy, Namespace: mdb.Namespace})
	require.NoError(t, err)
	require.Equal(t, "removed-user", string(untouched.Data["username"]), "a legacy Secret for another user must not be written")

	generated := mdb.Spec.Users[0].GetConnectionStringSecretName(mdb.Namespace, mdb.Name)
	created, err := r.client.GetSecret(ctx, types.NamespacedName{Name: generated, Namespace: mdb.Namespace})
	require.NoError(t, err)
	require.Equal(t, "testUser", string(created.Data["username"]))
}

// Only the database case differs, so both the legacy name and the username are
// equal. Neither user may reuse the legacy Secret.
func TestLegacyNameWithTwoUsersIsNotAdopted(t *testing.T) {
	ctx := context.Background()
	lower := secretOwnershipScramUser("b", "b-scram")
	lower.DB = "admin"
	upper := secretOwnershipScramUser("b", "upper-b-scram")
	upper.DB = "Admin"
	mdb := newScramReplicaSet(lower, upper)
	mdb.UID = "mdb-uid"
	r := secretOwnershipReconciler(t, &mdb)

	legacy := mdb.Spec.Users[0].GetLegacyConnectionStringSecretName(mdb.Name)
	require.Equal(t, legacy, mdb.Spec.Users[1].GetLegacyConnectionStringSecretName(mdb.Name))

	existing := secret.Builder().
		SetName(legacy).
		SetNamespace(mdb.Namespace).
		SetField("username", "b").
		SetField("password", "old-password").
		SetOwnerReferences(mdb.GetOwnerReferences()).
		Build()
	require.NoError(t, r.client.CreateSecret(ctx, existing))

	require.NoError(t, r.updateConnectionStringSecrets(ctx, mdb))

	untouched, err := r.client.GetSecret(ctx, types.NamespacedName{Name: legacy, Namespace: mdb.Namespace})
	require.NoError(t, err)
	require.Equal(t, "old-password", string(untouched.Data["password"]), "an ambiguous legacy Secret must not be written")

	lowerName := mdb.Spec.Users[0].GetConnectionStringSecretName(mdb.Namespace, mdb.Name)
	upperName := mdb.Spec.Users[1].GetConnectionStringSecretName(mdb.Namespace, mdb.Name)
	require.NotEqual(t, lowerName, upperName)
	for _, name := range []string{lowerName, upperName} {
		created, err := r.client.GetSecret(ctx, types.NamespacedName{Name: name, Namespace: mdb.Namespace})
		require.NoError(t, err)
		require.Equal(t, "b", string(created.Data["username"]))
	}
}
