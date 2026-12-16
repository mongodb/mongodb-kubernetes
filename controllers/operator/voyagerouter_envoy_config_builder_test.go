package operator

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	vaiv1 "github.com/mongodb/mongodb-kubernetes/api/voyageai/v1/vai"
)

func TestBuildVoyageRouterLuaReadsModelHeaderBeforeBody(t *testing.T) {
	lua, err := buildVoyageRouterLua([]voyageRouterModel{{
		Model:    vaiv1.VoyageAIModel("voyage-4"),
		Selected: true,
		Backends: []voyageRouterBackend{{ServiceFQDN: "embed.default.svc.cluster.local", Port: 8080}},
	}})
	require.NoError(t, err)

	require.Contains(t, lua, `local model = headers:get("x-voyage-model")`,
		"the model header must be templated in from the Go constant")
	headerRead := strings.Index(lua, "headers:get")
	guardRead := strings.Index(lua, `if model == nil or model == "" then`)
	bodyRead := strings.Index(lua, "dynamicMetadata")
	require.GreaterOrEqual(t, headerRead, 0)
	require.GreaterOrEqual(t, guardRead, 0)
	require.GreaterOrEqual(t, bodyRead, 0)
	assert.Less(t, headerRead, guardRead,
		"the model header must be read before the fallback guard")
	assert.Less(t, guardRead, bodyRead,
		"the body-parsed metadata fallback must only run inside the empty-header guard")
	assert.Contains(t, lua, "request body requires a string model")
}
