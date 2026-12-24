package generateresources

import (
	"bytes"
	"io"
	"strings"
	"testing"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
)

func TestParseFlags(t *testing.T) {
	tests := []struct {
		name         string
		cluster      string
		operatorNs   string
		workloadNs   string
		wantCluster  string
		wantWorkload []string
		wantError    string
	}{
		{name: "missing member cluster rejected", operatorNs: "mongodb", wantError: "[member-cluster, operator-namespace]"},
		{name: "missing operator namespace rejected", cluster: "cluster-east", wantError: "[member-cluster, operator-namespace]"},
		{name: "whitespace-only member cluster rejected", cluster: "  ", operatorNs: "mongodb", wantError: "[member-cluster, operator-namespace]"},
		{name: "valid member cluster accepted", cluster: "cluster-east", operatorNs: "mongodb", wantCluster: "cluster-east", wantWorkload: []string{"mongodb"}},
		{name: "non RFC 1123 member cluster accepted unchanged", cluster: "gke_east_us", operatorNs: "mongodb", wantCluster: "gke_east_us", wantWorkload: []string{"mongodb"}},
		{name: "workload namespaces honoured", cluster: "cluster-east", operatorNs: "mongodb", workloadNs: "om,mdb", wantCluster: "cluster-east", wantWorkload: []string{"om", "mdb"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			saved := flags
			defer func() { flags = saved }()
			flags.memberCluster = tc.cluster
			flags.operatorNamespace = tc.operatorNs
			flags.workloadNamespaces = tc.workloadNs

			cluster, workload, err := parseFlags()
			if tc.wantError != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantError)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.wantCluster, cluster)
			assert.Equal(t, tc.wantWorkload, workload)
		})
	}
}

func TestNormalizeWorkloadNamespaces(t *testing.T) {
	tests := []struct {
		name      string
		raw       string
		memberNs  string
		want      []string
		wantError string
	}{
		{name: "blank defaults to member namespace", raw: "", memberNs: "mongodb", want: []string{"mongodb"}},
		{name: "whitespace defaults to member namespace", raw: "  ", memberNs: "mongodb", want: []string{"mongodb"}},
		{name: "single entry", raw: "ns1", memberNs: "mongodb", want: []string{"ns1"}},
		{name: "multiple entries", raw: "ns1,ns2", memberNs: "mongodb", want: []string{"ns1", "ns2"}},
		{name: "entries are trimmed", raw: " ns1 , ns2 ", memberNs: "mongodb", want: []string{"ns1", "ns2"}},
		{name: "duplicates are deduped", raw: "ns1,ns2,ns1", memberNs: "mongodb", want: []string{"ns1", "ns2"}},
		{name: "wildcard rejected", raw: "*", memberNs: "mongodb", wantError: "--operator-cluster-scoped"},
		{name: "wildcard in a list rejected", raw: "ns1,*", memberNs: "mongodb", wantError: "--operator-cluster-scoped"},
		{name: "empty entry rejected", raw: "ns1,,ns2", memberNs: "mongodb", wantError: "non-empty"},
		{name: "trailing comma rejected", raw: "ns1,", memberNs: "mongodb", wantError: "non-empty"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := normalizeWorkloadNamespaces(tc.raw, tc.memberNs)
			if tc.wantError != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantError)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

// runGenerateResources executes the command with the given argv and returns what it wrote to
// stdout and the error cobra reports. Flag values are process-global, so they are restored to their
// defaults before and after every run.
func runGenerateResources(t *testing.T, args ...string) (string, error) {
	t.Helper()
	resetFlags := func() {
		GenerateResourcesCmd.Flags().VisitAll(func(f *pflag.Flag) {
			require.NoError(t, f.Value.Set(f.DefValue))
			f.Changed = false
		})
	}
	resetFlags()
	t.Cleanup(resetFlags)

	// cobra prints usage to the out writer, which would pollute the captured stdout
	GenerateResourcesCmd.SilenceUsage = true
	t.Cleanup(func() { GenerateResourcesCmd.SilenceUsage = false })

	var stdout bytes.Buffer
	GenerateResourcesCmd.SetOut(&stdout)
	GenerateResourcesCmd.SetErr(io.Discard)
	GenerateResourcesCmd.SetArgs(append([]string{"--member-cluster=cluster-east", "--operator-namespace=mongodb"}, args...))
	err := GenerateResourcesCmd.Execute()
	return stdout.String(), err
}

type renderedRBAC struct {
	telemetry        bool
	clusterMongoRole bool
	operatorRoleKind string
}

func parseRenderedRBAC(t *testing.T, manifest string) renderedRBAC {
	t.Helper()
	var rbac renderedRBAC
	decoder := utilyaml.NewYAMLOrJSONDecoder(strings.NewReader(manifest), 4096)
	for {
		obj := &unstructured.Unstructured{}
		if err := decoder.Decode(&obj.Object); err == io.EOF {
			break
		} else {
			require.NoError(t, err)
		}
		if obj.Object == nil {
			continue
		}
		switch {
		case strings.HasSuffix(obj.GetName(), ":telemetry:mongodb"):
			rbac.telemetry = true
		case strings.HasSuffix(obj.GetName(), ":clustermongodbrole:mongodb"):
			rbac.clusterMongoRole = true
		case strings.HasSuffix(obj.GetName(), ":operator:mongodb") && (obj.GetKind() == "Role" || obj.GetKind() == "ClusterRole"):
			rbac.operatorRoleKind = obj.GetKind()
		}
	}
	return rbac
}

func TestBooleanFlagsReachRenderedRBAC(t *testing.T) {
	defaults := renderedRBAC{telemetry: true, operatorRoleKind: "Role"}
	with := func(mutate func(*renderedRBAC)) renderedRBAC {
		r := defaults
		mutate(&r)
		return r
	}
	clusterScoped := func(r *renderedRBAC) { r.operatorRoleKind = "ClusterRole" }
	noTelemetry := func(r *renderedRBAC) { r.telemetry = false }
	clusterMongoRole := func(r *renderedRBAC) { r.clusterMongoRole = true }

	tests := []struct {
		name string
		args []string
		want renderedRBAC
	}{
		{
			name: "defaults",
			want: defaults,
		},
		{
			name: "cluster-scoped bare",
			args: []string{"--operator-cluster-scoped"},
			want: with(clusterScoped),
		},
		{
			name: "cluster-scoped=true",
			args: []string{"--operator-cluster-scoped=true"},
			want: with(clusterScoped),
		},
		{
			name: "cluster-scoped=false",
			args: []string{"--operator-cluster-scoped=false"},
			want: defaults,
		},
		{
			name: "cluster-scoped bare before another flag",
			args: []string{"--operator-cluster-scoped", "--workload-namespaces=om,mdb"},
			want: with(clusterScoped),
		},
		{
			name: "telemetry bare",
			args: []string{"--operator-telemetry"},
			want: defaults,
		},
		{
			name: "telemetry=true",
			args: []string{"--operator-telemetry=true"},
			want: defaults,
		},
		{
			name: "telemetry=false",
			args: []string{"--operator-telemetry=false"},
			want: with(noTelemetry),
		},
		{
			name: "telemetry bare before another flag",
			args: []string{"--operator-telemetry", "--operator-cluster-scoped"},
			want: with(clusterScoped),
		},
		{
			name: "clustermongodbrole bare",
			args: []string{"--operator-clustermongodbrole"},
			want: with(clusterMongoRole),
		},
		{
			name: "clustermongodbrole=true",
			args: []string{"--operator-clustermongodbrole=true"},
			want: with(clusterMongoRole),
		},
		{
			name: "clustermongodbrole=false",
			args: []string{"--operator-clustermongodbrole=false"},
			want: defaults,
		},
		{
			name: "clustermongodbrole bare before another flag",
			args: []string{"--operator-clustermongodbrole", "--operator-telemetry=false"},
			want: with(func(r *renderedRBAC) {
				noTelemetry(r)
				clusterMongoRole(r)
			}),
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			out, err := runGenerateResources(t, tc.args...)
			require.NoError(t, err)
			assert.Equal(t, tc.want, parseRenderedRBAC(t, out))
		})
	}
}

func TestBooleanFlagsRejectSpacedValues(t *testing.T) {
	for _, flag := range []string{"--operator-cluster-scoped", "--operator-telemetry", "--operator-clustermongodbrole"} {
		for _, value := range []string{"true", "false"} {
			t.Run(flag+" "+value, func(t *testing.T) {
				out, err := runGenerateResources(t, flag, value)
				require.Error(t, err)
				assert.Empty(t, out, "no YAML must be rendered")
				assert.Contains(t, err.Error(), `unexpected arguments ["`+value+`"]`)
				assert.Contains(t, err.Error(), "--operator-telemetry=false")
			})
		}
	}
}

func TestBooleanFlagsRejectInvalidAttachedValue(t *testing.T) {
	for _, flag := range []string{"--operator-cluster-scoped", "--operator-telemetry", "--operator-clustermongodbrole"} {
		t.Run(flag, func(t *testing.T) {
			out, err := runGenerateResources(t, flag+"=maybe")
			require.Error(t, err)
			assert.Empty(t, out, "no YAML must be rendered")
			assert.Contains(t, err.Error(), "invalid argument")
		})
	}
}

func TestStrayPositionalArgsRejected(t *testing.T) {
	out, err := runGenerateResources(t, "extra", "--operator-telemetry=false", "other")
	require.Error(t, err)
	assert.Empty(t, out, "no YAML must be rendered")
	assert.Contains(t, err.Error(), `unexpected arguments ["extra" "other"]`)
	assert.Contains(t, err.Error(), "--operator-telemetry=false")
}
