package memberresources

import (
	"bytes"
	"errors"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"helm.sh/helm/v3/pkg/chartutil"
	"helm.sh/helm/v3/pkg/engine"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	utilyaml "k8s.io/apimachinery/pkg/util/yaml"

	helmchart "github.com/mongodb/mongodb-kubernetes/helm_chart"
	"github.com/mongodb/mongodb-kubernetes/pkg/resourcenames"
)

const diskChartDir = "../../../helm_chart"

// parseResources decodes a multi-document YAML manifest into Kubernetes objects. The
// documents are of mixed kinds (ServiceAccount/Secret/Role/ClusterRole/bindings), so we
// decode into unstructured objects and read fields via the typed accessors.
func parseResources(t *testing.T, manifest string) []*unstructured.Unstructured {
	t.Helper()
	var out []*unstructured.Unstructured
	dec := utilyaml.NewYAMLOrJSONDecoder(strings.NewReader(manifest), 4096)
	for {
		obj := &unstructured.Unstructured{}
		err := dec.Decode(obj)
		if errors.Is(err, io.EOF) {
			break
		}
		require.NoError(t, err, "failed to parse rendered manifest")
		// Skip empty documents (e.g. a leading/trailing "---").
		if obj.GetKind() == "" {
			continue
		}
		out = append(out, obj)
	}
	return out
}

func kindNames(rs []*unstructured.Unstructured) []string {
	var out []string
	for _, r := range rs {
		out = append(out, r.GetKind()+"/"+r.GetName())
	}
	return out
}

// resourceNames is the single source of truth for the names Render emits, keyed by semantic
// purpose rather than by naming convention. Tests identify resources through these fields so
// they keep isolating the operator RBAC from the workload RBAC once the workload names also
// become member-scoped.
type resourceNames struct {
	// Operator member RBAC: the operator role and its binding(s) share one name.
	operatorSA    string
	operatorToken string
	operatorRole  string

	// Telemetry RBAC, rendered by the dual-mode operator-roles-telemetry.yaml unless
	// operatorTelemetry is false.
	telemetryClusterRole string

	// ClusterMongoDBRole RBAC, rendered only when operatorClusterMongoDBRole is true.
	clusterMongoDBRoleClusterRole string

	// Database-workload RBAC, named in member mode so it is additive to the base installation's
	// workload RBAC. The Roles share their name with their RoleBindings; the ServiceAccounts
	// keep mck-member-* names that pods reference.
	workloadAppdbSA              string
	workloadDatabaseSA           string
	workloadOpsManagerSA         string
	workloadMetricsForwarderSA   string
	workloadAppdbRole            string
	workloadMetricsForwarderRole string
}

func expectedNames(operatorNamespace string) resourceNames {
	const prefix = "mck-member-"
	return resourceNames{
		operatorSA:    prefix + "sa",
		operatorToken: prefix + "token",
		operatorRole:  "mck:member:operator:" + operatorNamespace,

		telemetryClusterRole: "mck:member:telemetry:" + operatorNamespace,

		clusterMongoDBRoleClusterRole: "mck:member:clustermongodbrole:" + operatorNamespace,

		workloadAppdbSA:            prefix + "appdb",
		workloadDatabaseSA:         prefix + "database-pods",
		workloadOpsManagerSA:       prefix + "ops-manager",
		workloadMetricsForwarderSA: prefix + "metrics-forwarder",

		workloadAppdbRole:            "mck:member:appdb:" + operatorNamespace,
		workloadMetricsForwarderRole: "mck:member:metrics-forwarder:" + operatorNamespace,
	}
}

// resourceID identifies a rendered resource by kind, name and namespace. It is the unit of
// comparison for the full-resource-set assertion in TestRender.
type resourceID struct {
	Kind      string
	Name      string
	Namespace string
}

// resourceIDs maps parsed objects into comparable resourceID values.
func resourceIDs(rs []*unstructured.Unstructured) []resourceID {
	out := make([]resourceID, 0, len(rs))
	for _, r := range rs {
		out = append(out, resourceID{Kind: r.GetKind(), Name: r.GetName(), Namespace: r.GetNamespace()})
	}
	return out
}

// workloadResources returns the database-workload RBAC resources Render emits in
// each of the given namespaces: four ServiceAccounts, two Roles and two RoleBindings.
func workloadResources(n resourceNames, namespaces ...string) []resourceID {
	var out []resourceID
	for _, ns := range namespaces {
		out = append(out,
			resourceID{Kind: "ServiceAccount", Name: n.workloadAppdbSA, Namespace: ns},
			resourceID{Kind: "ServiceAccount", Name: n.workloadDatabaseSA, Namespace: ns},
			resourceID{Kind: "ServiceAccount", Name: n.workloadOpsManagerSA, Namespace: ns},
			resourceID{Kind: "ServiceAccount", Name: n.workloadMetricsForwarderSA, Namespace: ns},
			resourceID{Kind: "Role", Name: n.workloadAppdbRole, Namespace: ns},
			resourceID{Kind: "Role", Name: n.workloadMetricsForwarderRole, Namespace: ns},
			resourceID{Kind: "RoleBinding", Name: n.workloadAppdbRole, Namespace: ns},
			resourceID{Kind: "RoleBinding", Name: n.workloadMetricsForwarderRole, Namespace: ns},
		)
	}
	return out
}

// telemetryResources returns the telemetry ClusterRole/ClusterRoleBinding rendered by the
// dual-mode operator-roles-telemetry.yaml (both cluster-scoped, hence no namespace).
func telemetryResources(n resourceNames) []resourceID {
	return []resourceID{
		{Kind: "ClusterRole", Name: n.telemetryClusterRole, Namespace: ""},
		{Kind: "ClusterRoleBinding", Name: n.telemetryClusterRole, Namespace: ""},
	}
}

// operatorResources returns the resourceIDs of the operator member role and its bindings for
// the given scope: roleKind is "Role" (narrowed) or
// "ClusterRole" (cluster-scoped). In Role mode the role appears once per given
// namespace — same name, different namespace, because a RoleBinding cannot reference a
// Role in another namespace — with one RoleBinding per namespace pointing at the
// co-located Role. In ClusterRole mode the role is cluster-scoped and one RoleBinding
// lands in every given namespace — a single empty namespace denotes the
// cluster-scoped ClusterRoleBinding instead.
func operatorResources(n resourceNames, roleKind string, namespaces ...string) []resourceID {
	var out []resourceID
	if roleKind == "Role" {
		for _, ns := range namespaces {
			out = append(out,
				resourceID{Kind: "Role", Name: n.operatorRole, Namespace: ns},
				resourceID{Kind: "RoleBinding", Name: n.operatorRole, Namespace: ns},
			)
		}
		return out
	}
	out = append(out, resourceID{Kind: roleKind, Name: n.operatorRole, Namespace: ""})
	for _, ns := range namespaces {
		bindingKind := "RoleBinding"
		if ns == "" {
			bindingKind = "ClusterRoleBinding"
		}
		out = append(out, resourceID{Kind: bindingKind, Name: n.operatorRole, Namespace: ns})
	}
	return out
}

// TestRender asserts the full set of resources Render emits for each flag combination.
// workloadNamespaces drives workload RBAC placement and (in narrowed mode) the member SA's
// per-namespace bindings; operatorClusterScoped switches the member SA to a single ClusterRoleBinding.
// Note the asymmetry the expected sets encode: in narrowed mode the operator bindings cover
// the union of the workload namespaces and the member namespace, while the workload resources
// follow only the workload namespaces. Telemetry resources are present unless
// operatorTelemetry is false.
func TestRender(t *testing.T) {
	const memberNs = "mongodb"
	n := expectedNames(memberNs)

	tests := []struct {
		name                  string
		workload              []string
		operatorClusterScoped bool
		operatorTelemetry     bool
		wantRoleKind          string
		want                  []resourceID
	}{
		{
			name:              "defaults: workload namespace equals member namespace",
			workload:          []string{memberNs},
			operatorTelemetry: true,
			wantRoleKind:      "Role",
			want: append(append(append([]resourceID{
				{Kind: "ServiceAccount", Name: n.operatorSA, Namespace: memberNs},
				{Kind: "Secret", Name: n.operatorToken, Namespace: memberNs},
				{Kind: "ConfigMap", Name: resourcenames.MemberClusterIdentityConfigMapName, Namespace: memberNs},
			}, operatorResources(n, "Role", memberNs)...), telemetryResources(n)...), workloadResources(n, memberNs)...),
		},
		{
			// A single workload namespace that differs from the member namespace unions the
			// binding set to {ns1, mongodb}: the operator role is rendered as a Role once
			// per binding namespace with a RoleBinding per namespace, while the workload
			// RBAC lands in ns1 only.
			name:              "single workload namespace differs from member namespace",
			workload:          []string{"ns1"},
			operatorTelemetry: true,
			wantRoleKind:      "Role",
			want: append(append(append([]resourceID{
				{Kind: "ServiceAccount", Name: n.operatorSA, Namespace: memberNs},
				{Kind: "Secret", Name: n.operatorToken, Namespace: memberNs},
				{Kind: "ConfigMap", Name: resourcenames.MemberClusterIdentityConfigMapName, Namespace: memberNs},
			}, operatorResources(n, "Role", "ns1", memberNs)...), telemetryResources(n)...), workloadResources(n, "ns1")...),
		},
		{
			name:              "multiple workload namespaces",
			workload:          []string{"ns1", "ns2"},
			operatorTelemetry: true,
			wantRoleKind:      "Role",
			want: append(append(append([]resourceID{
				{Kind: "ServiceAccount", Name: n.operatorSA, Namespace: memberNs},
				{Kind: "Secret", Name: n.operatorToken, Namespace: memberNs},
				{Kind: "ConfigMap", Name: resourcenames.MemberClusterIdentityConfigMapName, Namespace: memberNs},
			}, operatorResources(n, "Role", "ns1", "ns2", memberNs)...), telemetryResources(n)...), workloadResources(n, "ns1", "ns2")...),
		},
		{
			name:                  "cluster-scoped with default workload namespaces",
			workload:              []string{memberNs},
			operatorClusterScoped: true,
			operatorTelemetry:     true,
			wantRoleKind:          "ClusterRole",
			want: append(append(append([]resourceID{
				{Kind: "ServiceAccount", Name: n.operatorSA, Namespace: memberNs},
				{Kind: "Secret", Name: n.operatorToken, Namespace: memberNs},
				{Kind: "ConfigMap", Name: resourcenames.MemberClusterIdentityConfigMapName, Namespace: memberNs},
			}, operatorResources(n, "ClusterRole", "")...), telemetryResources(n)...), workloadResources(n, memberNs)...),
		},
		{
			name:                  "cluster-scoped with explicit workload namespaces",
			workload:              []string{"ns1", "ns2"},
			operatorClusterScoped: true,
			operatorTelemetry:     true,
			wantRoleKind:          "ClusterRole",
			want: append(append(append([]resourceID{
				{Kind: "ServiceAccount", Name: n.operatorSA, Namespace: memberNs},
				{Kind: "Secret", Name: n.operatorToken, Namespace: memberNs},
				{Kind: "ConfigMap", Name: resourcenames.MemberClusterIdentityConfigMapName, Namespace: memberNs},
			}, operatorResources(n, "ClusterRole", "")...), telemetryResources(n)...), workloadResources(n, "ns1", "ns2")...),
		},
		{
			name:              "telemetry roles opted out",
			workload:          []string{memberNs},
			operatorTelemetry: false,
			wantRoleKind:      "Role",
			want: append(append([]resourceID{
				{Kind: "ServiceAccount", Name: n.operatorSA, Namespace: memberNs},
				{Kind: "Secret", Name: n.operatorToken, Namespace: memberNs},
				{Kind: "ConfigMap", Name: resourcenames.MemberClusterIdentityConfigMapName, Namespace: memberNs},
			}, operatorResources(n, "Role", memberNs)...), workloadResources(n, memberNs)...),
		},
	}

	// The operator binding must point at a role of wantRoleKind in every test case.
	operatorBindings := map[string]bool{
		n.operatorRole: true,
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			out, err := Render("test-cluster", memberNs, tc.workload, tc.operatorClusterScoped, tc.operatorTelemetry, false, "")
			require.NoError(t, err, "render failed")
			resources := parseResources(t, out)

			require.ElementsMatch(t, tc.want, resourceIDs(resources), "unexpected resources")

			for _, r := range resources {
				// Every member-mode resource — operator, telemetry and workload alike — carries
				// the rbac-version annotation the operator's RBAC validation relies on.
				assert.NotEmpty(t, r.GetAnnotations()["mongodb.com/rbac-version"], "%s/%s missing mongodb.com/rbac-version annotation", r.GetKind(), r.GetName())
				// The operator bindings point at the expected operator role scope (the workload
				// binding always references its own namespaced Role, so it is excluded here).
				if operatorBindings[r.GetName()] && (r.GetKind() == "RoleBinding" || r.GetKind() == "ClusterRoleBinding") {
					roleRefKind, _, _ := unstructured.NestedString(r.Object, "roleRef", "kind")
					assert.Equal(t, tc.wantRoleKind, roleRefKind, "%s/%s roleRef.kind", r.GetKind(), r.GetName())
				}
				// Without an imagePullSecrets argument, no ServiceAccount should carry one.
				if r.GetKind() == "ServiceAccount" {
					_, found, _ := unstructured.NestedSlice(r.Object, "imagePullSecrets")
					assert.False(t, found, "%s/%s should have no imagePullSecrets by default", r.GetKind(), r.GetName())
				}
			}
		})
	}
}

// rbacRule is a normalised view of a single RBAC policy rule; all slices are sorted so
// rules compare equal regardless of the order the template lists them in.
type rbacRule struct {
	apiGroups []string
	resources []string
	verbs     []string
}

func sortedStringField(t *testing.T, rule map[string]any, field string) []string {
	t.Helper()
	values, found, err := unstructured.NestedStringSlice(rule, field)
	require.NoError(t, err, "reading rule field %q", field)
	require.True(t, found, "rule missing field %q", field)
	sort.Strings(values)
	return values
}

// rulesOf extracts the policy rules of a Role/ClusterRole as sorted rbacRule values.
func rulesOf(t *testing.T, r *unstructured.Unstructured) []rbacRule {
	t.Helper()
	raw, found, err := unstructured.NestedSlice(r.Object, "rules")
	require.NoError(t, err, "%s/%s reading rules", r.GetKind(), r.GetName())
	require.True(t, found, "%s/%s has no rules", r.GetKind(), r.GetName())
	out := make([]rbacRule, 0, len(raw))
	for _, item := range raw {
		rule, ok := item.(map[string]any)
		require.True(t, ok, "%s/%s rule is not a map", r.GetKind(), r.GetName())
		out = append(out, rbacRule{
			apiGroups: sortedStringField(t, rule, "apiGroups"),
			resources: sortedStringField(t, rule, "resources"),
			verbs:     sortedStringField(t, rule, "verbs"),
		})
	}
	return out
}

// TestRender_OperatorRoleRules pins the exact rule content of the operator member role:
// the shared workload-management rules (including PVC resize) plus the multi-cluster-only
// deletecollection rules, and no central-only rules.
func TestRender_OperatorRoleRules(t *testing.T) {
	const memberNs = "mongodb"
	n := expectedNames(memberNs)

	out, err := Render("test-cluster", memberNs, []string{memberNs}, false, true, false, "")
	require.NoError(t, err, "render failed")

	var role *unstructured.Unstructured
	for _, r := range parseResources(t, out) {
		if r.GetKind() == "Role" && r.GetName() == n.operatorRole {
			role = r
		}
	}
	require.NotNil(t, role, "rendered resources missing %s", n.operatorRole)

	rules := rulesOf(t, role)
	assert.ElementsMatch(t, []rbacRule{
		{apiGroups: []string{""}, resources: []string{"services"}, verbs: []string{"create", "delete", "get", "list", "update", "watch"}},
		{apiGroups: []string{""}, resources: []string{"configmaps", "secrets"}, verbs: []string{"create", "delete", "get", "list", "update", "watch"}},
		{apiGroups: []string{"apps"}, resources: []string{"deployments", "statefulsets"}, verbs: []string{"create", "delete", "get", "list", "update", "watch"}},
		{apiGroups: []string{"batch"}, resources: []string{"jobs"}, verbs: []string{"create", "delete", "get", "list", "watch"}},
		{apiGroups: []string{""}, resources: []string{"pods"}, verbs: []string{"delete", "deletecollection", "get", "list", "watch"}},
		{apiGroups: []string{""}, resources: []string{"persistentvolumeclaims"}, verbs: []string{"list", "update", "watch"}},
		{apiGroups: []string{""}, resources: []string{"configmaps", "secrets", "services"}, verbs: []string{"deletecollection"}},
		{apiGroups: []string{"apps"}, resources: []string{"deployments", "statefulsets"}, verbs: []string{"deletecollection"}},
	}, rules, "operator role rules")

	// Belt-and-braces alongside the exact-match above: the member role must not leak any of the
	// central-only rules the base installation's operator role carries.
	centralOnlyGroups := map[string]bool{
		"mongodb.com":                  true,
		"mongodbcommunity.mongodb.com": true,
		"ai.mongodb.com":               true,
		"operator.mongodb.com":         true,
	}
	for _, rule := range rules {
		for _, group := range rule.apiGroups {
			assert.False(t, centralOnlyGroups[group], "member operator role must not contain central-only apiGroup %q", group)
		}
		assert.NotContains(t, rule.resources, "namespaces", "member operator role must not contain the central-only namespaces rule")
	}
}

func TestRender_ClusterMongoDBRole(t *testing.T) {
	const memberNs = "mongodb"
	n := expectedNames(memberNs)
	// The ClusterRole and its ClusterRoleBinding share one name.
	roleName := n.clusterMongoDBRoleClusterRole
	bindingName := roleName

	out, err := Render("test-cluster", memberNs, []string{memberNs}, false, true, false, "")
	require.NoError(t, err, "render failed")
	for _, r := range parseResources(t, out) {
		assert.NotContains(t, r.GetName(), "clustermongodbrole", "%s/%s rendered without operatorClusterMongoDBRole", r.GetKind(), r.GetName())
	}

	out, err = Render("test-cluster", memberNs, []string{memberNs}, false, true, true, "")
	require.NoError(t, err, "render failed")
	byKindAndName := map[string]*unstructured.Unstructured{}
	for _, r := range parseResources(t, out) {
		byKindAndName[r.GetKind()+"/"+r.GetName()] = r
	}
	require.Contains(t, byKindAndName, "ClusterRole/"+roleName, "rendered resources missing ClusterRole %s", roleName)
	require.Contains(t, byKindAndName, "ClusterRoleBinding/"+bindingName, "rendered resources missing ClusterRoleBinding %s", bindingName)

	role := byKindAndName["ClusterRole/"+roleName]
	assert.NotEmpty(t, role.GetAnnotations()["mongodb.com/rbac-version"], "%s missing mongodb.com/rbac-version annotation", roleName)
	assert.ElementsMatch(t, []rbacRule{
		{apiGroups: []string{"mongodb.com"}, resources: []string{"clustermongodbroles"}, verbs: []string{"get", "list", "watch"}},
	}, rulesOf(t, role), "%s rules", roleName)

	binding := byKindAndName["ClusterRoleBinding/"+bindingName]
	assert.NotEmpty(t, binding.GetAnnotations()["mongodb.com/rbac-version"], "%s missing mongodb.com/rbac-version annotation", bindingName)
	roleRefName, found, err := unstructured.NestedString(binding.Object, "roleRef", "name")
	require.NoError(t, err)
	require.True(t, found, "%s missing roleRef.name", bindingName)
	assert.Equal(t, roleName, roleRefName)
	subjects, found, err := unstructured.NestedSlice(binding.Object, "subjects")
	require.NoError(t, err)
	require.True(t, found, "%s missing subjects", bindingName)
	require.Len(t, subjects, 1)
	subject, ok := subjects[0].(map[string]any)
	require.True(t, ok, "%s subject is not a map", bindingName)
	assert.Equal(t, "ServiceAccount", subject["kind"])
	assert.Equal(t, "mck-member-sa", subject["name"])
	assert.Equal(t, memberNs, subject["namespace"])
}

// TestRender_ClusterScopedNamesDoNotCollide renders installs whose namespaces look like a purpose
// of another install's names and asserts that no object is rendered twice.
func TestRender_ClusterScopedNamesDoNotCollide(t *testing.T) {
	installs := []struct {
		namespace                  string
		operatorClusterScoped      bool
		operatorClusterMongoDBRole bool
	}{
		{namespace: "data", operatorClusterMongoDBRole: true},
		{namespace: "clustermongodbrole", operatorClusterScoped: true, operatorClusterMongoDBRole: true},
		{namespace: "telemetry", operatorClusterScoped: true},
		{namespace: "operator", operatorClusterScoped: true},
	}

	seen := map[string]string{}
	clusterScoped := 0
	for _, install := range installs {
		out, err := Render("test-cluster", install.namespace, []string{install.namespace}, install.operatorClusterScoped, true, install.operatorClusterMongoDBRole, "")
		require.NoError(t, err, "render failed for namespace %q", install.namespace)
		for _, r := range parseResources(t, out) {
			if r.GetNamespace() == "" {
				clusterScoped++
			}
			key := r.GetKind() + "/" + r.GetNamespace() + "/" + r.GetName()
			if prev, dup := seen[key]; dup {
				assert.Failf(t, "duplicate object", "%s rendered for namespaces %q and %q", key, prev, install.namespace)
			}
			seen[key] = install.namespace
		}
	}
	assert.Positive(t, clusterScoped, "no cluster-scoped objects were rendered, the check would be vacuous")
}

// TestBaseInstallClusterScopedNamesDoNotCollide renders the base chart (non-member) for installs whose
// operator names and namespaces can be concatenated into the same string, and asserts that no
// Role, RoleBinding, ClusterRole or ClusterRoleBinding is rendered twice.
func TestBaseInstallClusterScopedNamesDoNotCollide(t *testing.T) {
	chrt, err := loadEmbeddedChart()
	require.NoError(t, err)

	installs := []struct {
		operatorName   string
		namespace      string
		watchNamespace string
	}{
		{namespace: "mongodb"},
		{namespace: "mongodb-cluster-telemetry", watchNamespace: "*"},
		// "<name>-telemetry-<namespace>" and "<name>-role-<namespace>" are both
		// "team-telemetry-east-role-prod" when joined with hyphens.
		{operatorName: "team", namespace: "east-role-prod"},
		{operatorName: "team-telemetry-east", namespace: "prod", watchNamespace: "*"},
		// Differs from the "team"/"east-role-prod" install only in where the namespace ends
		// and the operator name begins, so it guards the ':' separator between them.
		{operatorName: "role-prod-team", namespace: "east"},
	}

	seen := map[string]string{}
	for _, install := range installs {
		operatorValues := map[string]any{
			"namespace":      install.namespace,
			"watchNamespace": install.watchNamespace,
			"telemetry":      map[string]any{"installClusterRole": true},
		}
		if install.operatorName != "" {
			operatorValues["name"] = install.operatorName
		}
		renderValues, err := chartutil.ToRenderValues(chrt, map[string]any{"operator": operatorValues}, chartutil.ReleaseOptions{Namespace: install.namespace}, chartutil.DefaultCapabilities)
		require.NoError(t, err)
		rendered, err := engine.Render(chrt, renderValues)
		require.NoError(t, err)

		owner := install.operatorName + "/" + install.namespace
		for _, content := range rendered {
			for _, r := range parseResources(t, content) {
				switch r.GetKind() {
				case "Role", "RoleBinding", "ClusterRole", "ClusterRoleBinding":
				default:
					continue
				}
				key := r.GetKind() + "/" + r.GetNamespace() + "/" + r.GetName()
				if prev, dup := seen[key]; dup && prev != owner {
					assert.Failf(t, "duplicate object", "%s rendered for installs %q and %q", key, prev, owner)
				}
				seen[key] = owner
			}
		}
	}
	assert.NotEmpty(t, seen, "no RBAC objects were rendered, the check would be vacuous")
	assert.Contains(t, seen, "ClusterRole//mck:base:operator:mongodb-cluster-telemetry:mongodb-kubernetes-operator", "cluster-wide operator ClusterRole not rendered")
	assert.Contains(t, seen, "ClusterRole//mck:base:telemetry:mongodb:mongodb-kubernetes-operator", "telemetry ClusterRole not rendered")
	assert.Contains(t, seen, "ClusterRole//mck:base:telemetry:east-role-prod:team", "telemetry ClusterRole not rendered")
	assert.Contains(t, seen, "ClusterRole//mck:base:operator:prod:team-telemetry-east", "cluster-wide operator ClusterRole not rendered")
	assert.Contains(t, seen, "Role/east-role-prod/mck:base:operator:east-role-prod:team", "namespaced operator Role not rendered")
	assert.Contains(t, seen, "RoleBinding/east-role-prod/mck:base:appdb:east-role-prod:team", "appdb RoleBinding not rendered")
	assert.Contains(t, seen, "ClusterRole//mck:base:webhook:mongodb:mongodb-kubernetes-operator", "webhook ClusterRole not rendered")
	assert.Contains(t, seen, "ClusterRoleBinding//mck:base:webhook:mongodb:mongodb-kubernetes-operator", "webhook ClusterRoleBinding not rendered")
}

// TestRender_ImagePullSecrets asserts that a non-empty imagePullSecrets argument is set on
// the workload ServiceAccounts only (the operator's own member SA carries no image pull
// secret, since it is not used to pull workload images).
func TestRender_ImagePullSecrets(t *testing.T) {
	const memberNs = "mongodb"
	n := expectedNames(memberNs)

	out, err := Render("test-cluster", memberNs, []string{memberNs}, false, true, false, "my-pull-secret")
	require.NoError(t, err, "render failed")
	resources := parseResources(t, out)

	workloadSAs := map[string]bool{
		n.workloadAppdbSA:      true,
		n.workloadDatabaseSA:   true,
		n.workloadOpsManagerSA: true,
	}

	var sawWorkloadSA int
	for _, r := range resources {
		if r.GetKind() != "ServiceAccount" {
			continue
		}
		pullSecrets, _, err := unstructured.NestedSlice(r.Object, "imagePullSecrets")
		require.NoError(t, err, "%s/%s reading imagePullSecrets", r.GetKind(), r.GetName())

		if workloadSAs[r.GetName()] {
			sawWorkloadSA++
			require.Len(t, pullSecrets, 1, "%s/%s imagePullSecrets", r.GetKind(), r.GetName())
			name, _, _ := unstructured.NestedString(pullSecrets[0].(map[string]any), "name")
			assert.Equal(t, "my-pull-secret", name, "%s/%s imagePullSecrets[0].name", r.GetKind(), r.GetName())
		} else if r.GetName() == n.operatorSA {
			assert.Empty(t, pullSecrets, "%s/%s should have no imagePullSecrets", r.GetKind(), r.GetName())
		}
	}
	assert.Equal(t, len(workloadSAs), sawWorkloadSA, "expected to see all workload ServiceAccounts")
}

func TestRender_IdentityConfigMap(t *testing.T) {
	const memberNs = "mongodb"

	for _, logicalName := range []string{"test-cluster", "my_cluster_1"} {
		t.Run(logicalName, func(t *testing.T) {
			out, err := Render(logicalName, memberNs, []string{memberNs}, false, true, false, "")
			require.NoError(t, err, "render failed")

			var identity *unstructured.Unstructured
			for _, r := range parseResources(t, out) {
				if r.GetKind() == "ConfigMap" && r.GetName() == resourcenames.MemberClusterIdentityConfigMapName {
					identity = r
				}
			}
			require.NotNil(t, identity, "rendered resources missing the identity ConfigMap")
			assert.Equal(t, memberNs, identity.GetNamespace(), "identity ConfigMap namespace")

			clusterName, found, err := unstructured.NestedString(identity.Object, "data", resourcenames.MemberClusterIdentityClusterNameKey)
			require.NoError(t, err, "reading data.%s", resourcenames.MemberClusterIdentityClusterNameKey)
			require.True(t, found, "identity ConfigMap missing data.%s", resourcenames.MemberClusterIdentityClusterNameKey)
			assert.Equal(t, logicalName, clusterName, "data.%s must carry the logical name", resourcenames.MemberClusterIdentityClusterNameKey)
		})
	}
}

// TestEmbeddedChartMatchesDisk is the drift guard: every file the plugin embeds must
// match the on-disk chart byte-for-byte, and every chart file we intend to embed
// (templates/, crds/, Chart.yaml, values.yaml) must actually be embedded. This is
// what catches a new chart file slipping past the //go:embed pattern.
func TestEmbeddedChartMatchesDisk(t *testing.T) {
	// 1. Embedded files must exist on disk with identical content.
	embedded := map[string]bool{}
	err := fs.WalkDir(helmchart.ChartFiles, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		embedded[p] = true
		want, err := os.ReadFile(filepath.Join(diskChartDir, p))
		if err != nil {
			assert.NoError(t, err, "embedded file %q missing on disk", p)
			return nil
		}
		got, err := helmchart.ChartFiles.ReadFile(p)
		if err != nil {
			return err
		}
		assert.Equal(t, string(want), string(got), "embedded file %q differs from on-disk chart", p)
		return nil
	})
	require.NoError(t, err, "walking embedded chart")

	// 2. Chart files we intend to embed must all be present in the embedded FS.
	roots := []string{"Chart.yaml", "values.yaml", "templates", "crds"}
	for _, root := range roots {
		diskRoot := filepath.Join(diskChartDir, root)
		_ = filepath.WalkDir(diskRoot, func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			rel, _ := filepath.Rel(diskChartDir, p)
			rel = filepath.ToSlash(rel)
			assert.Contains(t, embedded, rel, "chart file %q is on disk but not embedded — update the //go:embed pattern in helm_chart/embed.go", rel)
			return nil
		})
	}
}

// TestHelmTemplateParity cross-checks the embedded render against the `helm` CLI
// rendering the on-disk chart, as a belt-and-braces check that our SDK rendering
// matches real Helm. Each template Render embeds is rendered via the CLI with
// --show-only and compared against the corresponding documents of the embedded render.
func TestHelmTemplateParity(t *testing.T) {
	helmBin, err := exec.LookPath("helm")
	require.NoError(t, err, "helm must be installed to run the chart parity test")

	names := expectedNames("mongodb")

	helmTemplate := func(showOnly string) string {
		cmd := exec.Command(helmBin, "template", diskChartDir,
			"--set", "memberCluster.enabled=true",
			"--set", "memberCluster.name=test-cluster",
			"--set", "memberCluster.clusterScoped=false",
			"--set", "memberCluster.workloadNamespaces[0]=mongodb",
			"--set", "operator.namespace=mongodb",
			"--set", "memberCluster.clusterMongoDBRole=true",
			"--set", "operator.telemetry.installClusterRole=true",
			"--show-only", showOnly,
		)
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		require.NoError(t, cmd.Run(), "helm template failed\n%s", stderr.String())
		return stdout.String()
	}

	embeddedOut, err := Render("test-cluster", "mongodb", []string{"mongodb"}, false, true, true, "")
	require.NoError(t, err, "embedded render failed")
	embeddedResources := parseResources(t, embeddedOut)

	// Each CLI --show-only call renders a single template, so restrict the embedded
	// output to that template's resources (by name) before comparing.
	for _, tc := range []struct {
		template string
		names    map[string]bool
	}{
		{
			template: "templates/member-cluster-sa.yaml",
			names: map[string]bool{
				names.operatorSA:    true,
				names.operatorToken: true,
			},
		},
		{
			template: "templates/member-cluster-identity.yaml",
			names: map[string]bool{
				resourcenames.MemberClusterIdentityConfigMapName: true,
			},
		},
		{
			template: "templates/operator-roles-base.yaml",
			names: map[string]bool{
				names.operatorRole: true,
			},
		},
		{
			template: "templates/database-roles.yaml",
			names: map[string]bool{
				names.workloadAppdbSA:              true,
				names.workloadDatabaseSA:           true,
				names.workloadOpsManagerSA:         true,
				names.workloadMetricsForwarderSA:   true,
				names.workloadAppdbRole:            true,
				names.workloadMetricsForwarderRole: true,
			},
		},
		{
			template: "templates/operator-roles-telemetry.yaml",
			names: map[string]bool{
				names.telemetryClusterRole: true,
			},
		},
		{
			template: "templates/operator-roles-clustermongodbroles.yaml",
			names: map[string]bool{
				names.clusterMongoDBRoleClusterRole: true,
			},
		},
	} {
		t.Run(tc.template, func(t *testing.T) {
			helmResources := kindNames(parseResources(t, helmTemplate(tc.template)))
			var embeddedSubset []*unstructured.Unstructured
			for _, r := range embeddedResources {
				if tc.names[r.GetName()] {
					embeddedSubset = append(embeddedSubset, r)
				}
			}
			require.NotEmpty(t, helmResources, "helm CLI rendered no resources for %s", tc.template)
			require.NotEmpty(t, embeddedSubset, "no embedded resources matched the expected names for %s", tc.template)
			require.ElementsMatch(t, helmResources, kindNames(embeddedSubset), "embedded render and helm CLI disagree on %s resources", tc.template)
		})
	}
}
