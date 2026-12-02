package construct

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestBuildJvmEnvVar(t *testing.T) {
	tests := []struct {
		name         string
		customParams []string
		maxPodMem    int
		minPodMem    int
		want         string
	}{
		{
			name:         "custom params with ssl trust store and a container params",
			customParams: []string{"-Djavax.net.ssl.trustStore=/etc/ssl"},
			maxPodMem:    4291,
			minPodMem:    4291,
			want:         "-Djavax.net.ssl.trustStore=/etc/ssl -Xmx4291m -Xms4291m",
		},
		{
			name:         "no container memory keeps OM defaults",
			customParams: []string{"-DFoo"},
			want:         "-DFoo",
		},
		{
			name:         "user xmx takes precedence",
			customParams: []string{"-Xmx10g", "-Xms10g"},
			maxPodMem:    4291,
			minPodMem:    4291,
			want:         "-Xmx10g -Xms10g",
		},
		{
			name:         "user MaxHeapSize takes precedence",
			customParams: []string{"-XX:MaxHeapSize=10g"},
			maxPodMem:    4291,
			minPodMem:    4291,
			want:         "-XX:MaxHeapSize=10g",
		},
		{
			name:         "user MaxRAMPercentage takes precedence",
			customParams: []string{"-XX:MaxRAMPercentage=65"},
			maxPodMem:    4291,
			minPodMem:    4291,
			want:         "-XX:MaxRAMPercentage=65",
		},
		{
			name:         "user InitialRAMPercentage alone keeps operator xmx",
			customParams: []string{"-XX:InitialRAMPercentage=50"},
			maxPodMem:    4291,
			minPodMem:    4291,
			want:         "-XX:InitialRAMPercentage=50 -Xmx4291m",
		},
		{
			name:         "user MinRAMPercentage is not a heap setting",
			customParams: []string{"-XX:MinRAMPercentage=50"},
			maxPodMem:    4291,
			minPodMem:    4291,
			want:         "-XX:MinRAMPercentage=50 -Xmx4291m -Xms4291m",
		},
		{
			name:         "user MaxRAMPercentage with InitialRAMPercentage takes precedence",
			customParams: []string{"-XX:MaxRAMPercentage=65", "-XX:InitialRAMPercentage=65"},
			maxPodMem:    4291,
			minPodMem:    4291,
			want:         "-XX:MaxRAMPercentage=65 -XX:InitialRAMPercentage=65",
		},
		{
			name:         "user xms alone keeps operator xmx",
			customParams: []string{"-Xms2g"},
			maxPodMem:    4291,
			minPodMem:    4291,
			want:         "-Xms2g -Xmx4291m",
		},
		{
			name:         "user InitialHeapSize alone keeps operator xmx",
			customParams: []string{"-XX:InitialHeapSize=1073741824"},
			maxPodMem:    4291,
			minPodMem:    4291,
			want:         "-XX:InitialHeapSize=1073741824 -Xmx4291m",
		},
		{
			name:         "user xms above operator xmx is overridden so the JVM can start",
			customParams: []string{"-Xms6g"},
			maxPodMem:    4291,
			minPodMem:    4291,
			want:         "-Xms6g -Xmx4291m -Xms4291m",
		},
		{
			name:         "unparseable user xms is overridden",
			customParams: []string{"-Xmsfoo"},
			maxPodMem:    4291,
			minPodMem:    4291,
			want:         "-Xmsfoo -Xmx4291m -Xms4291m",
		},
		{
			name:         "Xmx inside a property value is not a heap flag",
			customParams: []string{"-Dfoo=Xmx"},
			maxPodMem:    4291,
			minPodMem:    4291,
			want:         "-Dfoo=Xmx -Xmx4291m -Xms4291m",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, buildJvmEnvVar(tt.customParams, tt.maxPodMem, tt.minPodMem))
		})
	}
}

func TestParseJvmSizeMB(t *testing.T) {
	tests := map[string]int64{
		"2g":      2048,
		"2G":      2048,
		"512m":    512,
		"1048576": 1,
		"4096k":   4,
		"1t":      1048576,
		"":        -1,
		"abc":     -1,
		"-1g":     -1,
	}
	for in, want := range tests {
		assert.Equal(t, want, parseJvmSizeMB(in), in)
	}
}
