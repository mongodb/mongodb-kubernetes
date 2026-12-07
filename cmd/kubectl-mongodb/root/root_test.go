package root

import (
	"bytes"
	"context"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/mongodb/mongodb-kubernetes/pkg/util"
)

func TestVersionFlagPrintsVersion(t *testing.T) {
	defer func(v string) { util.OperatorVersion = v }(util.OperatorVersion)
	util.OperatorVersion = "1.17.1-test"

	buf := &bytes.Buffer{}
	rootCmd.SetOut(buf)
	rootCmd.SetErr(buf)
	rootCmd.SetArgs([]string{"--version"})

	Execute(context.Background())

	assert.Contains(t, buf.String(), "1.17.1-test")
}
