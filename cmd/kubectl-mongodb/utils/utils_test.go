package utils

import (
	"runtime/debug"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/mongodb/mongodb-kubernetes/pkg/util"
)

func TestGetBuildInfoStringIncludesVersion(t *testing.T) {
	defer func(v string) { util.OperatorVersion = v }(util.OperatorVersion)
	util.OperatorVersion = "1.17.1"

	buildInfo := &debug.BuildInfo{
		Settings: []debug.BuildSetting{
			{Key: "vcs.revision", Value: "abc123"},
			{Key: "vcs.time", Value: "2026-12-07T00:00:00Z"},
		},
	}

	out := GetBuildInfoString(buildInfo)

	assert.Contains(t, out, "Version: 1.17.1")
	assert.Contains(t, out, "Build: abc123, 2026-12-07T00:00:00Z")
}

func TestGetBuildInfoStringVersionFallsBackToLatest(t *testing.T) {
	defer func(v string) { util.OperatorVersion = v }(util.OperatorVersion)
	util.OperatorVersion = ""

	buildInfo := &debug.BuildInfo{}

	out := GetBuildInfoString(buildInfo)

	assert.Contains(t, out, "Version: latest")
}
