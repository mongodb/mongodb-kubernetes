package reporter

import (
	"time"

	"github.com/mongodb/mongodb-kubernetes/mongodb-community-operator/pkg/readiness/health"
)

// ExecutionState is the annotation value the reporter publishes: what the agent of this Pod is doing, for
// which automation config version, and when the agent last wrote its health status file.
type ExecutionState struct {
	AutomationConfigVersion int64     `json:"automationConfigVersion"`
	Move                    string    `json:"move"`
	Step                    string    `json:"step"`
	ReportedAt              time.Time `json:"reportedAt"`
}

// changed ignores ReportedAt, so a file rewritten with the same state waits for the heartbeat.
func (e ExecutionState) changed(other ExecutionState) bool {
	return e.AutomationConfigVersion != other.AutomationConfigVersion || e.Move != other.Move || e.Step != other.Step
}

// DeriveExecution reduces the Pod's process entry in the health status file to an ExecutionState. Headless
// deployments name each process after its Pod, so the Pod name is the lookup key. While a step of the newest
// plan runs, the state is that step and the plan's version. An agent that does not report the plan version
// yields 0, which never matches a goal version, so the coordinator never acts on it. Otherwise, including
// between two steps of a running plan, the version is the last goal version the agent achieved, so a plan
// in progress never looks converged.
func DeriveExecution(status *health.Status, podName string, reportedAt time.Time) (ExecutionState, bool) {
	director, ok := status.MmsStatus[podName]
	if !ok {
		return ExecutionState{}, false
	}

	state := ExecutionState{AutomationConfigVersion: director.LastGoalStateClusterConfigVersion, ReportedAt: reportedAt}
	if plan := newestPlan(director); plan != nil && plan.Completed == nil {
		if move, step := activeMoveAndStep(plan); step != "" {
			state.AutomationConfigVersion, state.Move, state.Step = plan.AutomationConfigVersion, move, step
		}
	}
	return state, true
}

// newestPlan returns the last plan of the process, the one the agent is working on or has worked on last.
func newestPlan(director health.MmsDirectorStatus) *health.PlanStatus {
	if len(director.Plans) == 0 {
		return nil
	}
	return director.Plans[len(director.Plans)-1]
}

// activeMoveAndStep returns the last started step if it has not completed. The agent runs steps in order, so
// the last started step is where it is. Earlier steps that ended in a wait or an error keep no completion
// time after the agent moves on, so they must not count. A completed last step means the agent is between
// steps.
func activeMoveAndStep(plan *health.PlanStatus) (string, string) {
	var lastMove *health.MoveStatus
	var lastStep *health.StepStatus
	for _, move := range plan.Moves {
		if move == nil {
			continue
		}
		for _, step := range move.Steps {
			if step != nil && step.Started != nil {
				lastMove, lastStep = move, step
			}
		}
	}
	if lastStep == nil || lastStep.Completed != nil {
		return "", ""
	}
	return lastMove.Move, lastStep.Step
}
