package reporter

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"time"

	"go.uber.org/zap"
	"k8s.io/client-go/kubernetes"

	"github.com/mongodb/mongodb-kubernetes/mongodb-community-operator/pkg/readiness/health"
)

// Config wires the reporter to its Pod and the agent's health status file. PodName, PodNamespace and PodUID
// come from the downward API, HealthFilePath from the same emptyDir mount the agent writes.
type Config struct {
	HealthFilePath    string
	PodName           string
	PodNamespace      string
	PodUID            string
	PollInterval      time.Duration
	HeartbeatInterval time.Duration
}

type Reporter struct {
	client kubernetes.Interface
	config Config
	log    *zap.SugaredLogger
}

func New(client kubernetes.Interface, config Config, log *zap.SugaredLogger) *Reporter {
	return &Reporter{client: client, config: config, log: log}
}

// Run reports once right away, then on every poll tick until ctx is cancelled.
func (r *Reporter) Run(ctx context.Context) {
	ticker := time.NewTicker(r.config.PollInterval)
	defer ticker.Stop()

	var last *ExecutionState
	for {
		if ctx.Err() != nil {
			return
		}
		last = r.reportOnce(ctx, last)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// reportOnce returns the state the annotation now holds. After a failed patch, which may still have landed, it
// returns nil so the next tick sends the state again.
func (r *Reporter) reportOnce(ctx context.Context, last *ExecutionState) *ExecutionState {
	state, ok, err := r.read()
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			// The agent creates the file after it starts, so early reads miss it.
			r.log.Debugf("reading the health status file: %v", err)
		} else {
			r.log.Warnf("reading the health status file: %v", err)
		}
		return last
	}
	if !ok {
		r.log.Debugf("the health status file has no process for pod %s yet", r.config.PodName)
		return last
	}
	if !shouldPatch(state, last, r.config.HeartbeatInterval) {
		return last
	}
	if err := patchExecutionAnnotation(ctx, r.client, r.config, state); err != nil {
		r.log.Errorf("patching the execution annotation on pod %s: %v", r.config.PodName, err)
		return nil
	}
	r.log.Debugf("patched the execution annotation: step %q, move %q, version %d", state.Step, state.Move, state.AutomationConfigVersion)
	return &state
}

// read takes the content and the modification time from one open file, so a file the agent replaces in
// between cannot pair new content with the old time.
func (r *Reporter) read() (ExecutionState, bool, error) {
	file, err := os.Open(r.config.HealthFilePath)
	if err != nil {
		return ExecutionState{}, false, err
	}
	defer func() { _ = file.Close() }()

	info, err := file.Stat()
	if err != nil {
		return ExecutionState{}, false, err
	}
	data, err := io.ReadAll(file)
	if err != nil {
		return ExecutionState{}, false, err
	}
	status := &health.Status{}
	if err := json.Unmarshal(data, status); err != nil {
		return ExecutionState{}, false, err
	}
	state, ok := DeriveExecution(status, r.config.PodName, info.ModTime().UTC())
	return state, ok, nil
}

// shouldPatch patches the first state, any change, and a heartbeat once the agent has written the file at
// least heartbeat after the last patched write. A file the agent stopped writing is never refreshed, so the
// coordinator sees its reportedAt go stale.
func shouldPatch(state ExecutionState, last *ExecutionState, heartbeat time.Duration) bool {
	if last == nil || state.changed(*last) {
		return true
	}
	return state.ReportedAt.Sub(last.ReportedAt) >= heartbeat
}
