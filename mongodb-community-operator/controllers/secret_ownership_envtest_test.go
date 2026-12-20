//go:build envtest

package controllers

import (
	"context"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"

	corev1 "k8s.io/api/core/v1"
	k8sErrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sClient "sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1"
	mdbv1 "github.com/mongodb/mongodb-kubernetes/mongodb-community-operator/api/v1"
	"github.com/mongodb/mongodb-kubernetes/mongodb-community-operator/controllers/watch"
	kubernetesClient "github.com/mongodb/mongodb-kubernetes/pkg/kube/client"
	"github.com/mongodb/mongodb-kubernetes/pkg/kube/secret"
	"github.com/mongodb/mongodb-kubernetes/test/envtest/env"
)

func TestMain(m *testing.M) {
	os.Exit(env.RunShared(m, env.WithCRDs("mongodbcommunity.mongodb.com_mongodbcommunity.yaml")))
}

func newSecretOwnershipEnv(t *testing.T) (*ReplicaSetReconciler, k8sClient.Client) {
	t.Helper()
	testEnv := env.Shared(t)
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, mdbv1.AddToScheme(scheme))
	c, err := k8sClient.New(testEnv.Config, k8sClient.Options{Scheme: scheme})
	require.NoError(t, err)

	secretWatcher := watch.New()
	configMapWatcher := watch.New()
	r := &ReplicaSetReconciler{
		client:           kubernetesClient.NewClient(c),
		scheme:           scheme,
		log:              zap.S(),
		secretWatcher:    &secretWatcher,
		configMapWatcher: &configMapWatcher,
	}
	return r, c
}

func secretOwnershipNamespace(t *testing.T, c k8sClient.Client) string {
	t.Helper()
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "secret-ownership-"}}
	require.NoError(t, c.Create(context.Background(), ns))
	return ns.Name
}

func secretOwnershipUser(name, db, passwordSecret, scramSecret string) mdbv1.MongoDBUser {
	return mdbv1.MongoDBUser{
		Name:                       name,
		DB:                         db,
		PasswordSecretRef:          v1.SecretKeyReference{Name: passwordSecret},
		Roles:                      []mdbv1.Role{},
		ScramCredentialsSecretName: scramSecret,
	}
}

func secretOwnershipMDB(t *testing.T, c k8sClient.Client, ns, name string, users []mdbv1.MongoDBUser, auth mdbv1.Authentication) *mdbv1.MongoDBCommunity {
	t.Helper()
	mdb := &mdbv1.MongoDBCommunity{
		TypeMeta: metav1.TypeMeta{
			APIVersion: mdbv1.GroupVersion.String(),
			Kind:       "MongoDBCommunity",
		},
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec: mdbv1.MongoDBCommunitySpec{
			Type:     mdbv1.ReplicaSet,
			Members:  3,
			Version:  "6.0.5",
			Security: mdbv1.Security{Authentication: auth},
			Users:    users,
		},
	}
	require.NoError(t, c.Create(context.Background(), mdb))
	// A direct client does not repopulate TypeMeta from the response. The cached
	// client used by the controller does, and GetOwnerReferences reads Kind.
	mdb.APIVersion = mdbv1.GroupVersion.String()
	mdb.Kind = "MongoDBCommunity"
	return mdb
}

func secretOwnershipSecret(t *testing.T, c k8sClient.Client, ns, name string, data map[string]string, owner *mdbv1.MongoDBCommunity) *corev1.Secret {
	t.Helper()
	s := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		StringData: data,
	}
	if owner != nil {
		s.OwnerReferences = owner.GetOwnerReferences()
	}
	require.NoError(t, c.Create(context.Background(), s))
	return s
}

func secretOwnershipGet(t *testing.T, c k8sClient.Client, ns, name string) (*corev1.Secret, error) {
	t.Helper()
	s := &corev1.Secret{}
	err := c.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: name}, s)
	return s, err
}

// The legacy generated name joins resource, db, and user with '-'. Two different
// resources can produce one name. After the fix the names must differ and both
// writes must succeed.
func TestGeneratedConnectionStringNamesDoNotCollide(t *testing.T) {
	r, c := newSecretOwnershipEnv(t)
	ctx := context.Background()
	ns := secretOwnershipNamespace(t, c)

	// "a" + "b" + "c-d" and "a-b" + "c" + "d" both join to "a-b-c-d".
	victim := secretOwnershipMDB(t, c, ns, "a",
		[]mdbv1.MongoDBUser{secretOwnershipUser("c-d", "b", "victim-password", "victim-scram")},
		mdbv1.Authentication{Modes: []mdbv1.AuthMode{"SCRAM"}})
	attacker := secretOwnershipMDB(t, c, ns, "a-b",
		[]mdbv1.MongoDBUser{secretOwnershipUser("d", "c", "attacker-password", "attacker-scram")},
		mdbv1.Authentication{Modes: []mdbv1.AuthMode{"SCRAM"}})

	secretOwnershipSecret(t, c, ns, "victim-password", map[string]string{"password": "victim"}, nil)
	secretOwnershipSecret(t, c, ns, "attacker-password", map[string]string{"password": "attacker"}, nil)

	require.NoError(t, r.updateConnectionStringSecrets(ctx, *attacker))
	require.NoError(t, r.updateConnectionStringSecrets(ctx, *victim),
		"the victim write must not fail because another resource owns the generated name")

	victimName := victim.GetAuthUsers()[0].ConnectionStringSecretName
	attackerName := attacker.GetAuthUsers()[0].ConnectionStringSecretName
	require.NotEqual(t, victimName, attackerName, "generated names must differ per resource")

	victimSecret, err := secretOwnershipGet(t, c, ns, victimName)
	require.NoError(t, err)
	require.Equal(t, "c-d", string(victimSecret.Data["username"]))

	attackerSecret, err := secretOwnershipGet(t, c, ns, attackerName)
	require.NoError(t, err)
	require.Equal(t, "d", string(attackerSecret.Data["username"]))
}

// A reconciled resource writes its own Secret more than once. The ownership
// check must accept the Secret this resource created.
func TestConnectionStringSecretIsRewrittenOnReconcile(t *testing.T) {
	r, c := newSecretOwnershipEnv(t)
	ctx := context.Background()
	ns := secretOwnershipNamespace(t, c)

	mdb := secretOwnershipMDB(t, c, ns, "rewrite",
		[]mdbv1.MongoDBUser{secretOwnershipUser("alice", "admin", "alice-password", "alice-scram")},
		mdbv1.Authentication{Modes: []mdbv1.AuthMode{"SCRAM"}})
	secretOwnershipSecret(t, c, ns, "alice-password", map[string]string{"password": "pass"}, nil)

	require.NoError(t, r.updateConnectionStringSecrets(ctx, *mdb))
	name := mdb.GetAuthUsers()[0].ConnectionStringSecretName
	first, err := secretOwnershipGet(t, c, ns, name)
	require.NoError(t, err)
	require.Equal(t, mdb.UID, metav1.GetControllerOf(first).UID)

	require.NoError(t, r.updateConnectionStringSecrets(ctx, *mdb), "the operator must rewrite the Secret it owns")
	second, err := secretOwnershipGet(t, c, ns, name)
	require.NoError(t, err)
	require.Equal(t, first.Name, second.Name)
	require.Equal(t, "alice", string(second.Data["username"]))
	require.Equal(t, mdb.UID, metav1.GetControllerOf(second).UID)
}

// An explicit name is user-chosen. A second resource must be refused and the
// first resource's data must survive.
func TestExplicitConnectionStringNameIsNotOverwritten(t *testing.T) {
	r, c := newSecretOwnershipEnv(t)
	ctx := context.Background()
	ns := secretOwnershipNamespace(t, c)

	victimUser := secretOwnershipUser("victim-user", "admin", "victim-password", "victim-scram")
	victimUser.ConnectionStringSecretName = "shared-conn"
	attackerUser := secretOwnershipUser("attacker-user", "admin", "attacker-password", "attacker-scram")
	attackerUser.ConnectionStringSecretName = "shared-conn"

	victim := secretOwnershipMDB(t, c, ns, "victim", []mdbv1.MongoDBUser{victimUser},
		mdbv1.Authentication{Modes: []mdbv1.AuthMode{"SCRAM"}})
	attacker := secretOwnershipMDB(t, c, ns, "attacker", []mdbv1.MongoDBUser{attackerUser},
		mdbv1.Authentication{Modes: []mdbv1.AuthMode{"SCRAM"}})

	secretOwnershipSecret(t, c, ns, "victim-password", map[string]string{"password": "victim"}, nil)
	secretOwnershipSecret(t, c, ns, "attacker-password", map[string]string{"password": "attacker"}, nil)

	require.NoError(t, r.updateConnectionStringSecrets(ctx, *victim))
	err := r.updateConnectionStringSecrets(ctx, *attacker)
	require.Error(t, err, "a foreign explicit name must be refused")

	s, err := secretOwnershipGet(t, c, ns, "shared-conn")
	require.NoError(t, err)
	require.Equal(t, "victim-user", string(s.Data["username"]))
}

// The lastSuccessfulConfiguration annotation is user-writable. A forged X509
// entry must not aim the pem cleanup at another resource's secret.
func TestForgedAnnotationDoesNotDeleteForeignPem(t *testing.T) {
	r, c := newSecretOwnershipEnv(t)
	ctx := context.Background()
	ns := secretOwnershipNamespace(t, c)

	victim := secretOwnershipMDB(t, c, ns, "victim",
		[]mdbv1.MongoDBUser{secretOwnershipUser("victim-user", "admin", "victim-password", "victim-scram")},
		mdbv1.Authentication{Modes: []mdbv1.AuthMode{"SCRAM"}})
	secretOwnershipSecret(t, c, ns, "victim-agent-pem", map[string]string{"victim-agent-pem": "victim-pem"}, victim)

	attacker := secretOwnershipMDB(t, c, ns, "attacker",
		[]mdbv1.MongoDBUser{secretOwnershipUser("attacker-user", "admin", "attacker-password", "attacker-scram")},
		mdbv1.Authentication{Modes: []mdbv1.AuthMode{"SCRAM"}})

	forgedLastApplied := mdbv1.MongoDBCommunitySpec{
		Type:  mdbv1.ReplicaSet,
		Users: attacker.Spec.Users,
		Security: mdbv1.Security{Authentication: mdbv1.Authentication{
			Modes:                  []mdbv1.AuthMode{"X509"},
			AgentMode:              "X509",
			AgentCertificateSecret: &corev1.LocalObjectReference{Name: "victim-agent"},
		}},
	}

	r.cleanupPemSecret(ctx, *attacker, forgedLastApplied)

	_, err := secretOwnershipGet(t, c, ns, "victim-agent-pem")
	require.NoError(t, err, "a foreign pem secret must survive cleanup")
}

// The same forged annotation aimed at a foreign SCRAM secret.
func TestForgedAnnotationDoesNotDeleteForeignScram(t *testing.T) {
	r, c := newSecretOwnershipEnv(t)
	ctx := context.Background()
	ns := secretOwnershipNamespace(t, c)

	victim := secretOwnershipMDB(t, c, ns, "victim",
		[]mdbv1.MongoDBUser{secretOwnershipUser("victim-user", "admin", "victim-password", "victim-scram")},
		mdbv1.Authentication{Modes: []mdbv1.AuthMode{"SCRAM"}})
	secretOwnershipSecret(t, c, ns, "victim-scram-scram-credentials", map[string]string{
		"sha1-salt": "salt", "sha-1-server-key": "key", "sha-1-stored-key": "key",
		"sha256-salt": "salt", "sha-256-server-key": "key", "sha-256-stored-key": "key",
	}, victim)

	attacker := secretOwnershipMDB(t, c, ns, "attacker",
		[]mdbv1.MongoDBUser{secretOwnershipUser("attacker-user", "admin", "attacker-password", "attacker-scram")},
		mdbv1.Authentication{Modes: []mdbv1.AuthMode{"SCRAM"}})

	forgedLastApplied := mdbv1.MongoDBCommunitySpec{
		Type: mdbv1.ReplicaSet,
		Users: []mdbv1.MongoDBUser{
			secretOwnershipUser("victim-user", "admin", "victim-password", "victim-scram"),
		},
	}

	r.cleanupScramSecrets(ctx, *attacker, forgedLastApplied)

	_, err := secretOwnershipGet(t, c, ns, "victim-scram-scram-credentials")
	require.NoError(t, err, "a foreign scram secret must survive cleanup")
}

// ensureAgentCertSecret writes <agentCertificateSecret>-pem. A second resource
// naming the same source must not overwrite the first resource's pem secret.
func TestAgentPemIsNotOverwritten(t *testing.T) {
	r, c := newSecretOwnershipEnv(t)
	ctx := context.Background()
	ns := secretOwnershipNamespace(t, c)

	x509Auth := mdbv1.Authentication{
		Modes:                  []mdbv1.AuthMode{"X509"},
		AgentMode:              "X509",
		AgentCertificateSecret: &corev1.LocalObjectReference{Name: "victim-agent"},
	}
	victim := secretOwnershipMDB(t, c, ns, "victim",
		[]mdbv1.MongoDBUser{secretOwnershipUser("victim-user", "admin", "victim-password", "victim-scram")},
		x509Auth)
	secretOwnershipSecret(t, c, ns, "victim-agent-pem",
		map[string]string{"victim-agent-pem": "victim-pem"}, victim)

	attacker := secretOwnershipMDB(t, c, ns, "attacker",
		[]mdbv1.MongoDBUser{secretOwnershipUser("attacker-user", "admin", "attacker-password", "attacker-scram")},
		x509Auth)
	secretOwnershipSecret(t, c, ns, "victim-agent",
		map[string]string{"tls.crt": "attacker-cert", "tls.key": "attacker-key"}, nil)

	err := ensureAgentCertSecret(ctx, r.client, *attacker)
	require.Error(t, err, "a foreign pem secret must be refused")

	s, err := secretOwnershipGet(t, c, ns, "victim-agent-pem")
	require.NoError(t, err)
	require.Equal(t, "victim-pem", string(s.Data["victim-agent-pem"]))
}

// getHook runs after every GetSecret, so a test can change the Secret between
// the ownership read and the write the helper performs.
type getHook struct {
	secret.GetUpdateCreator
	afterGet func()
}

func (h *getHook) GetSecret(ctx context.Context, key types.NamespacedName) (corev1.Secret, error) {
	s, err := h.GetUpdateCreator.GetSecret(ctx, key)
	if h.afterGet != nil {
		after := h.afterGet
		h.afterGet = nil
		after()
	}
	return s, err
}

// The update must carry the resourceVersion from the ownership read. A change
// between the read and the write conflicts instead of being overwritten.
func TestWriteConflictsWhenTheSecretChangesAfterTheRead(t *testing.T) {
	r, c := newSecretOwnershipEnv(t)
	ctx := context.Background()
	ns := secretOwnershipNamespace(t, c)

	owner := secretOwnershipMDB(t, c, ns, "owner",
		[]mdbv1.MongoDBUser{secretOwnershipUser("owner-user", "admin", "owner-password", "owner-scram")},
		mdbv1.Authentication{Modes: []mdbv1.AuthMode{"SCRAM"}})

	key := types.NamespacedName{Name: "raced", Namespace: ns}
	original := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace, OwnerReferences: owner.GetOwnerReferences()},
		StringData: map[string]string{"k": "before"},
	}
	require.NoError(t, c.Create(ctx, original))

	racing := &getHook{
		GetUpdateCreator: r.client,
		afterGet: func() {
			latest := &corev1.Secret{}
			require.NoError(t, c.Get(ctx, key, latest))
			latest.Data = map[string][]byte{"k": []byte("raced")}
			require.NoError(t, c.Update(ctx, latest))
		},
	}

	desired := secret.Builder().SetName(key.Name).SetNamespace(key.Namespace).SetField("k", "desired").Build()
	err := secret.CreateOrUpdateIfOwned(ctx, racing, desired, owner.GetOwnerReferences())
	require.Error(t, err)
	require.True(t, k8sErrors.IsConflict(err), "a stale resourceVersion must conflict, got %v", err)

	stored, err := secretOwnershipGet(t, c, ns, key.Name)
	require.NoError(t, err)
	require.Equal(t, "raced", string(stored.Data["k"]), "the concurrent write must survive")
}

// A Secret created between the read and the create is a competing writer, not
// ours. The helper must report an ownership conflict and leave it alone.
func TestCreateConflictsWhenTheSecretAppearsAfterTheRead(t *testing.T) {
	r, c := newSecretOwnershipEnv(t)
	ctx := context.Background()
	ns := secretOwnershipNamespace(t, c)

	owner := secretOwnershipMDB(t, c, ns, "owner",
		[]mdbv1.MongoDBUser{secretOwnershipUser("owner-user", "admin", "owner-password", "owner-scram")},
		mdbv1.Authentication{Modes: []mdbv1.AuthMode{"SCRAM"}})

	key := types.NamespacedName{Name: "raced-create", Namespace: ns}
	racing := &getHook{
		GetUpdateCreator: r.client,
		afterGet: func() {
			competing := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace},
				StringData: map[string]string{"k": "competing"},
			}
			require.NoError(t, c.Create(ctx, competing))
		},
	}

	desired := secret.Builder().SetName(key.Name).SetNamespace(key.Namespace).SetField("k", "desired").Build()
	err := secret.CreateOrUpdateIfOwned(ctx, racing, desired, owner.GetOwnerReferences())
	var conflict secret.OwnerConflictError
	require.ErrorAs(t, err, &conflict)

	stored, err := secretOwnershipGet(t, c, ns, key.Name)
	require.NoError(t, err)
	require.Equal(t, "competing", string(stored.Data["k"]))
}

// A concurrent reconcile of the same resource can win the create. That is not a
// foreign owner, so the helper must not report an ownership conflict.
func TestCreateRaceWithTheSameOwnerSucceeds(t *testing.T) {
	r, c := newSecretOwnershipEnv(t)
	ctx := context.Background()
	ns := secretOwnershipNamespace(t, c)

	owner := secretOwnershipMDB(t, c, ns, "owner",
		[]mdbv1.MongoDBUser{secretOwnershipUser("owner-user", "admin", "owner-password", "owner-scram")},
		mdbv1.Authentication{Modes: []mdbv1.AuthMode{"SCRAM"}})

	key := types.NamespacedName{Name: "raced-same-owner", Namespace: ns}
	racing := &getHook{
		GetUpdateCreator: r.client,
		afterGet: func() {
			winner := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace, OwnerReferences: owner.GetOwnerReferences()},
				StringData: map[string]string{"k": "winner"},
			}
			require.NoError(t, c.Create(ctx, winner))
		},
	}

	desired := secret.Builder().SetName(key.Name).SetNamespace(key.Namespace).SetField("k", "desired").Build()
	require.NoError(t, secret.CreateOrUpdateIfOwned(ctx, racing, desired, owner.GetOwnerReferences()))

	stored, err := secretOwnershipGet(t, c, ns, key.Name)
	require.NoError(t, err)
	require.Equal(t, "winner", string(stored.Data["k"]))
}
