package mdb_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	mdbv1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/mdb"
	"github.com/mongodb/mongodb-kubernetes/test/envtest/env"
)

// setExternalDomainMinLength sets or clears minLength on spec.externalAccess.externalDomain in the
// installed MongoDB CRD, so a test can store "" the way an older CRD allowed.
func setExternalDomainMinLength(t *testing.T, k8sClient client.Client, minLength *int64) {
	t.Helper()
	ctx := context.Background()

	crd := &unstructured.Unstructured{}
	crd.SetGroupVersionKind(schema.GroupVersionKind{Group: "apiextensions.k8s.io", Version: "v1", Kind: "CustomResourceDefinition"})
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKey{Name: "mongodb.mongodb.com"}, crd))

	versions, _, err := unstructured.NestedSlice(crd.Object, "spec", "versions")
	require.NoError(t, err)
	path := []string{"schema", "openAPIV3Schema", "properties", "spec", "properties", "externalAccess", "properties", "externalDomain", "minLength"}
	for i := range versions {
		version := versions[i].(map[string]any)
		if minLength == nil {
			unstructured.RemoveNestedField(version, path...)
		} else {
			require.NoError(t, unstructured.SetNestedField(version, *minLength, path...))
		}
	}
	require.NoError(t, unstructured.SetNestedSlice(crd.Object, versions, "spec", "versions"))
	require.NoError(t, k8sClient.Update(ctx, crd))
}

func TestEmptyExternalDomainSurvivesCRDUpgrade(t *testing.T) {
	ctx := context.Background()
	k8sClient := env.Shared(t).Client
	one := int64(1)

	setExternalDomainMinLength(t, k8sClient, nil)
	t.Cleanup(func() { setExternalDomainMinLength(t, k8sClient, &one) })

	withEmptyDomain := func(rs *mdbv1.MongoDB) {
		rs.Spec.ExternalAccessConfiguration = &mdbv1.ExternalAccessConfiguration{ExternalDomain: new("")}
	}

	rs := newMongoDB(t, withEmptyDomain)
	require.Eventually(t, func() bool { return k8sClient.Create(ctx, rs) == nil }, 10*time.Second, 100*time.Millisecond,
		"the older schema without minLength must accept an empty externalDomain")

	setExternalDomainMinLength(t, k8sClient, &one)
	require.Eventually(t, func() bool { return k8sClient.Create(ctx, newMongoDB(t, withEmptyDomain)) != nil }, 10*time.Second, 100*time.Millisecond,
		"the upgraded schema must reject an empty externalDomain on create")

	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(rs), rs))
	rs.Spec.LogLevel = mdbv1.LogLevel("WARN")
	require.NoError(t, k8sClient.Update(ctx, rs), "an unrelated update must pass while the stored empty externalDomain is unchanged")

	rs.Spec.ExternalAccessConfiguration = nil
	require.NoError(t, k8sClient.Update(ctx, rs), "removing the empty externalDomain must be allowed")
	assert.Nil(t, rs.Spec.ExternalAccessConfiguration)
}
