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

// DeriveExecution reduces the Pod's process entry, named after the Pod in headless deployments, to an
// ExecutionState. Version 0, from an agent that does not report the plan version, never matches a goal version.
func DeriveExecution(status *health.Status, podName string, reportedAt time.Time) (ExecutionState, bool) {
	director, ok := status.MmsStatus[podName]
	if !ok {
		return ExecutionState{}, false
	}

	// Outside a running step the version stays the last one achieved, so a plan in progress never looks converged.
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

// activeMoveAndStep returns the last started step if it is still open. Earlier steps that ended in a wait or an
// error never get a completion time, so only the last started step counts.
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
