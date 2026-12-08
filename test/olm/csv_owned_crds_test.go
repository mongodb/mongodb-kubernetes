package olm

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"
)

const (
	crdBasesDir = "../../config/crd/bases"
	baseCSVPath = "../../config/manifests/bases/mongodb-kubernetes.clusterserviceversion.yaml"
)

// TestBaseCSVOwnsAllShippedCRDs makes sure every CRD we ship is listed with its
// metadata (display name, description) in the base CSV used to generate the OLM bundle.
func TestBaseCSVOwnsAllShippedCRDs(t *testing.T) {
	var csv struct {
		Spec struct {
			CustomResourceDefinitions struct {
				Owned []struct {
					Name string `json:"name"`
				} `json:"owned"`
			} `json:"customresourcedefinitions"`
		} `json:"spec"`
	}
	readYAML(t, baseCSVPath, &csv)

	owned := map[string]bool{}
	for _, crd := range csv.Spec.CustomResourceDefinitions.Owned {
		owned[crd.Name] = true
	}

	crdFiles, err := filepath.Glob(filepath.Join(crdBasesDir, "*.yaml"))
	require.NoError(t, err)
	require.NotEmpty(t, crdFiles)

	for _, file := range crdFiles {
		var crd struct {
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
		}
		readYAML(t, file, &crd)
		assert.True(t, owned[crd.Metadata.Name], "CRD %s (%s) is not listed in spec.customresourcedefinitions.owned of %s", crd.Metadata.Name, filepath.Base(file), baseCSVPath)
	}
}

func readYAML(t *testing.T, path string, out any) {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NoError(t, yaml.Unmarshal(data, out))
}
