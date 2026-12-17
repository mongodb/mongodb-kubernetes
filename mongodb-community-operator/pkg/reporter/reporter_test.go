package reporter

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8stesting "k8s.io/client-go/testing"
)

// The tests run in a synctest bubble, so the ticker and time.Now are virtual and the real intervals apply.
// The agent's writes are simulated by setting the file's mtime to the bubble's time, 5s off the poll ticks
// so a write and a read never happen at the same instant.
type reporterTest struct {
	t          *testing.T
	healthFile string
	client     *fake.Clientset
}

func newReporterTest(t *testing.T, fixture string) *reporterTest {
	t.Helper()
	rt := &reporterTest{
		t:          t,
		healthFile: filepath.Join(t.TempDir(), "agent-health-status.json"),
		client: fake.NewSimpleClientset(&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "rs-0-pod-0", Namespace: "mongodb", UID: "pod-uid-1"},
		}),
	}
	rt.agentWrites(fixture)
	return rt
}

func (rt *reporterTest) reporter() *Reporter {
	config := testPodConfig
	config.HealthFilePath = rt.healthFile
	config.PollInterval = 10 * time.Second
	config.HeartbeatInterval = 30 * time.Second
	return New(rt.client, config, zap.NewNop().Sugar())
}

// start runs the reporter until the returned function is called, which waits for it to stop.
func (rt *reporterTest) start() func() {
	ctx, cancel := context.WithCancel(rt.t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		rt.reporter().Run(ctx)
	}()
	return func() { cancel(); <-done }
}

func (rt *reporterTest) agentWrites(fixture string) {
	data, err := os.ReadFile("testdata/" + fixture)
	require.NoError(rt.t, err)
	require.NoError(rt.t, os.WriteFile(rt.healthFile, data, 0o600))
	now := time.Now()
	require.NoError(rt.t, os.Chtimes(rt.healthFile, now, now))
}

func (rt *reporterTest) patches() int {
	count := 0
	for _, action := range rt.client.Actions() {
		if action.GetVerb() == "patch" && action.GetResource().Resource == "pods" {
			count++
		}
	}
	return count
}

func (rt *reporterTest) annotation() ExecutionState {
	pod, err := rt.client.CoreV1().Pods("mongodb").Get(context.Background(), "rs-0-pod-0", metav1.GetOptions{})
	require.NoError(rt.t, err)
	var state ExecutionState
	require.NoError(rt.t, json.Unmarshal([]byte(pod.Annotations[ExecutionAnnotation]), &state))
	return state
}

func TestRunPatchesBeforeTheFirstTick(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rt := newReporterTest(t, "health-status-idle.json")
		written := time.Now()
		stop := rt.start()
		synctest.Wait()

		require.Equal(t, 1, rt.patches())
		require.Equal(t, ExecutionState{AutomationConfigVersion: 5, ReportedAt: written.UTC()}, rt.annotation())
		stop()
	})
}

func TestRunWithCancelledContextDoesNotPatch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rt := newReporterTest(t, "health-status-idle.json")
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		rt.reporter().Run(ctx)

		require.Equal(t, 0, rt.patches())
	})
}

func TestRunStaysQuietWhenTheFileStopsMoving(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rt := newReporterTest(t, "health-status-idle.json")
		stop := rt.start()
		time.Sleep(5 * time.Minute)
		synctest.Wait()

		require.Equal(t, 1, rt.patches())
		stop()
	})
}

func TestRunHeartbeatsWhileTheAgentWrites(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rt := newReporterTest(t, "health-status-idle.json")
		stop := rt.start()

		// Writes at 5s, 15s, 25s, 35s. Reads at 10s to 30s see writes under 30s after the patched one, the
		// read at 40s sees the 35s write and sends the heartbeat.
		for range 4 {
			time.Sleep(5 * time.Second)
			rt.agentWrites("health-status-idle.json")
			time.Sleep(5 * time.Second)
		}
		time.Sleep(5 * time.Second)
		synctest.Wait()

		require.Equal(t, 2, rt.patches())
		stop()
	})
}

func TestRunPatchesAStateChangeOnTheNextTick(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rt := newReporterTest(t, "health-status-idle.json")
		stop := rt.start()

		time.Sleep(5 * time.Second)
		rt.agentWrites("health-status-waiting-for-node-replacement.json")
		time.Sleep(10 * time.Second)
		synctest.Wait()

		require.Equal(t, 2, rt.patches())
		require.Equal(t, "WaitNodeReplacement", rt.annotation().Step)
		stop()
	})
}

func TestReportOnceResendsAfterAFailedPatch(t *testing.T) {
	// A patch that times out may still have been applied, so after any failure the next tick must send the
	// state again instead of trusting the last state it knew.
	rt := newReporterTest(t, "health-status-waiting-for-node-replacement.json")
	failed := false
	rt.client.PrependReactor("patch", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
		if failed {
			return false, nil, nil
		}
		failed = true
		return true, nil, errors.New("request timed out")
	})
	report := rt.reporter()
	idle := ExecutionState{AutomationConfigVersion: 5, ReportedAt: time.Now().UTC()}

	require.Nil(t, report.reportOnce(t.Context(), &idle))
	require.NotNil(t, report.reportOnce(t.Context(), nil))
	require.Equal(t, 2, rt.patches())
	require.Equal(t, "WaitNodeReplacement", rt.annotation().Step)
}

func TestReportOnceWarnsOnlyWhenTheFileIsUnreadable(t *testing.T) {
	tests := map[string]struct {
		content       *string
		expectedWarns int
	}{
		"missing file": {content: nil, expectedWarns: 0},
		"corrupt file": {content: new("{not json"), expectedWarns: 1},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			healthFile := filepath.Join(t.TempDir(), "agent-health-status.json")
			if tt.content != nil {
				require.NoError(t, os.WriteFile(healthFile, []byte(*tt.content), 0o600))
			}
			core, logs := observer.New(zap.WarnLevel)
			config := testPodConfig
			config.HealthFilePath = healthFile
			r := New(fake.NewSimpleClientset(), config, zap.New(core).Sugar())

			require.Nil(t, r.reportOnce(t.Context(), nil))
			require.Equal(t, tt.expectedWarns, logs.Len())
		})
	}
}
