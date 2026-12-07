package utils

import (
	"fmt"
	"runtime/debug"

	"github.com/mongodb/mongodb-kubernetes/pkg/util"
)

// GetVersionString returns the operator version stamped at build time via
// ldflags (-X github.com/mongodb/mongodb-kubernetes/pkg/util.OperatorVersion=<version>),
// or "latest" for builds without the stamp. This is the same variable and
// fallback the migrate-to-mck generators use for the MigrateToolVersionAnnotation.
func GetVersionString() string {
	if util.OperatorVersion == "" {
		return "latest"
	}
	return util.OperatorVersion
}

func GetBuildInfoString(buildInfo *debug.BuildInfo) string {
	var vcsHash string
	var vcsTime string
	for _, setting := range buildInfo.Settings {
		if setting.Key == "vcs.revision" {
			vcsHash = setting.Value
		}
		if setting.Key == "vcs.time" {
			vcsTime = setting.Value
		}
	}

	buildInfoStr := fmt.Sprintf("\nVersion: %s\nBuild: %s, %s", GetVersionString(), vcsHash, vcsTime)
	return buildInfoStr
}
