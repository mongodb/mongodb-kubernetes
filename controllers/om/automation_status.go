package om

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"time"

	"go.uber.org/zap"
	"golang.org/x/xerrors"

	"github.com/mongodb/mongodb-kubernetes/controllers/om/apierror"
	"github.com/mongodb/mongodb-kubernetes/pkg/util"
	"github.com/mongodb/mongodb-kubernetes/pkg/util/stringutil"
)

const automationAgentKubeUpgradeMove = "ChangeVersionKube"

const (
	ExecutionStepWaitCanUpdate       = "WaitCanUpdate"
	ExecutionStepWaitNodeReplacement = "WaitNodeReplacement"
)

const (
	ExecutionMoveExternalNodeRestart   = "ExternalNodeRestart"
	ExecutionMoveExternalChangeVersion = "ExternalChangeVersion"
)

// StaleProcessDuration is how old an agent report can be before it is considered stale.
// It sits between waitForAgentsToRegister's 1 minute and Ops Manager's own 5 minutes.
const StaleProcessDuration = 2 * time.Minute

// AutomationStatus represents the status of automation agents registered with Ops Manager
type AutomationStatus struct {
	GoalVersion int             `json:"goalVersion"`
	Processes   []ProcessStatus `json:"processes"`
}

// ProcessStatus status of the process and what's the last version achieved
type ProcessStatus struct {
	Hostname                string            `json:"hostname"`
	Name                    string            `json:"name"`
	LastGoalVersionAchieved int               `json:"lastGoalVersionAchieved"`
	Plan                    []string          `json:"plan"`
	ErrorCode               int               `json:"errorCode"`
	ErrorString             string            `json:"errorString"`
	Execution               *ProcessExecution `json:"execution,omitempty"`
}

// ProcessExecution is the last automation plan move reported by the process's agent.
type ProcessExecution struct {
	AutomationConfigVersion int       `json:"automationConfigVersion"`
	Move                    string    `json:"move"`
	Step                    string    `json:"step"`
	ReportedAt              time.Time `json:"reportedAt"`
}

// isCurrent returns true if the report is for the goal version and is not stale.
func (e *ProcessExecution) isCurrent(goalVersion int, now time.Time) bool {
	return e != nil && e.AutomationConfigVersion == goalVersion && now.Sub(e.ReportedAt) <= StaleProcessDuration
}

// IsParked returns true if the agent is waiting for the operator to replace its pod, as opposed to an in-place change.
func (e *ProcessExecution) IsParked(goalVersion int, now time.Time) bool {
	if !e.isCurrent(goalVersion, now) {
		return false
	}
	if e.Step == ExecutionStepWaitNodeReplacement {
		return true
	}
	return e.Step == ExecutionStepWaitCanUpdate && (e.Move == ExecutionMoveExternalNodeRestart || e.Move == ExecutionMoveExternalChangeVersion)
}

// IsWaitingForNodeReplacement returns true if the agent has prepared its process and waits for the pod to be replaced.
func (e *ProcessExecution) IsWaitingForNodeReplacement(goalVersion int, now time.Time) bool {
	return e.isCurrent(goalVersion, now) && e.Step == ExecutionStepWaitNodeReplacement
}

func buildAutomationStatusFromBytes(b []byte) (*AutomationStatus, error) {
	as := &AutomationStatus{}
	if err := json.Unmarshal(b, &as); err != nil {
		return nil, err
	}

	return as, nil
}

// WaitForReadyState waits until the agents for relevant processes reach their state
func WaitForReadyState(ctx context.Context, oc Connection, processNames []string, supressErrors bool, log *zap.SugaredLogger) error {
	if len(processNames) == 0 {
		log.Infow("Not waiting for MongoDB agents to reach READY state (no expected processes to wait for)")
		return nil
	}

	log.Infow("Waiting for MongoDB agents to reach READY state...", "processes", processNames)
	var agentErrors []AgentError
	reachStateFunc := func() (string, bool) {
		as, lastErr := oc.ReadAutomationStatus(ctx)
		if lastErr != nil {
			return fmt.Sprintf("Error reading Automation Agents status: %s", lastErr), false
		}
		agentErrors = GetAgentErrors(as, func(name string) bool { return stringutil.Contains(processNames, name) })

		if allReachedGoalState, msg := checkAutomationStatusIsGoal(as, processNames, log); allReachedGoalState {
			return msg, true
		} else {
			return fmt.Sprintf("MongoDB agents haven't reached READY state; %s", msg), false
		}
	}
	ok, msg := util.DoAndRetry(ctx, reachStateFunc, log, 30, 3)
	if !ok {
		for _, e := range agentErrors {
			log.Warnw("MongoDB agent reported an error", "process", e.Process, "errorCode", e.Code, "error", e.Message)
		}
		if supressErrors {
			log.Warnf("automation agents haven't reached READY state but the error is supressed")
			return nil
		}
		return apierror.New(xerrors.Errorf("automation agents haven't reached READY state during defined interval: %s", msg))
	}
	log.Info("MongoDB agents have reached READY state")
	return nil
}

// AgentError is the error reported by the agent of a process that has not reached the goal state.
type AgentError struct {
	Process string
	Code    int
	Message string
}

// GetAgentErrors returns the errors of the agents accepted by matches that have not reached the goal state.
func GetAgentErrors(as *AutomationStatus, matches func(processName string) bool) []AgentError {
	var agentErrors []AgentError
	for _, p := range as.Processes {
		if p.LastGoalVersionAchieved == as.GoalVersion || !matches(p.Name) {
			continue
		}
		// one line per process; the cause is usually at the end of the agent's text
		if msg := strings.Join(strings.Fields(p.ErrorString), " "); msg != "" {
			agentErrors = append(agentErrors, AgentError{Process: p.Name, Code: p.ErrorCode, Message: trimAgentError(msg)})
		}
	}
	return agentErrors
}

const agentErrorMaxLength = 500

// trimAgentError keeps the last characters of a long error, as the cause is usually at the end, so the log line stays bounded.
func trimAgentError(msg string) string {
	runes := []rune(msg)
	if len(runes) <= agentErrorMaxLength {
		return msg
	}
	return "…" + string(runes[len(runes)-agentErrorMaxLength:])
}

// CheckAutomationStatusIsGoal returns true if all the relevant processes are in Goal
// state.
// Note, that the function is quite tolerant to any situations except for non-matching goal state, for example
// if one of the requested processes doesn't exist in the list of OM status processes - this is considered as ok
// (maybe we are doing the scale down for the RS and some members were removed from OM manually - this is ok as the Operator
// will fix this later)
func checkAutomationStatusIsGoal(as *AutomationStatus, relevantProcesses []string, log *zap.SugaredLogger) (bool, string) {
	if areAnyAgentsInKubeUpgradeMode(as, relevantProcesses, log) {
		return true, ""
	}

	now := time.Now()
	goalsNotAchievedMap := map[string]int{}
	goalsAchievedMap := map[string]int{}
	var parkedProcesses []string
	authTransitionsInProgress := map[string]string{}

	for _, p := range as.Processes {
		if !stringutil.Contains(relevantProcesses, p.Name) {
			continue
		}
		if p.LastGoalVersionAchieved == as.GoalVersion {
			goalsAchievedMap[p.Name] = p.LastGoalVersionAchieved

			// Check if authentication transitions are in the current plan.
			// If a process has reached goal version but still has auth-related moves in plan,
			// it means authentication transition is likely in progress.
			// The plan contains non-completed move names from the API.
			for _, move := range p.Plan {
				if isAuthenticationTransitionMove(move) {
					authTransitionsInProgress[p.Name] = move
					break
				}
			}
		} else if p.Execution.IsParked(as.GoalVersion, now) {
			// the agent waits for the operator to replace its pod, so it will not reach the goal version on its own
			parkedProcesses = append(parkedProcesses, p.Name)
		} else {
			goalsNotAchievedMap[p.Name] = p.LastGoalVersionAchieved
		}
	}
	sort.Strings(parkedProcesses)
	parkedMsg := ""
	if len(parkedProcesses) > 0 {
		parkedMsg = fmt.Sprintf(", parked processes: %s", parkedProcesses)
	}

	var goalsNotAchievedMsgList []string
	for processName, goalAchieved := range goalsNotAchievedMap {
		goalsNotAchievedMsgList = append(goalsNotAchievedMsgList, fmt.Sprintf("%s@%d", processName, goalAchieved))
	}
	goalsAchievedMsgList := slices.Collect(maps.Keys(goalsAchievedMap))
	sort.Strings(goalsAchievedMsgList)

	// Check if any authentication transitions are in progress
	if len(authTransitionsInProgress) > 0 {
		var authTransitionMsgList []string
		for processName, step := range authTransitionsInProgress {
			authTransitionMsgList = append(authTransitionMsgList, fmt.Sprintf("%s:%s", processName, step))
		}
		log.Infow("Authentication transitions still in progress, waiting for completion",
			"processes", authTransitionMsgList)
		return false, fmt.Sprintf("authentication transitions in progress for %d processes: %s",
			len(authTransitionsInProgress), authTransitionMsgList)
	}

	if len(goalsNotAchievedMap) > 0 {
		return false, fmt.Sprintf("%d processes waiting to reach automation config goal state (version=%d): %s, %d processes reached goal state: %s%s",
			len(goalsNotAchievedMap), as.GoalVersion, goalsNotAchievedMsgList, len(goalsAchievedMsgList), goalsAchievedMsgList, parkedMsg)
	} else if len(goalsAchievedMap) == 0 && len(parkedProcesses) == 0 {
		return true, "there were no processes in automation config matched with the processes to wait for"
	} else {
		return true, fmt.Sprintf("processes that reached goal state: %s%s", goalsAchievedMsgList, parkedMsg)
	}
}

// isAuthenticationTransitionMove returns true if the given move is related to authentication transitions
func isAuthenticationTransitionMove(move string) bool {
	authMoves := map[string]struct{}{
		"UpdateAuth":     {},
		"WaitAuthUpdate": {},
	}

	_, ok := authMoves[move]

	return ok
}

func areAnyAgentsInKubeUpgradeMode(as *AutomationStatus, relevantProcesses []string, log *zap.SugaredLogger) bool {
	for _, p := range as.Processes {
		if !stringutil.Contains(relevantProcesses, p.Name) {
			continue
		}
		// This means the following:
		// - the cluster is in static architecture
		// - the agents are in a dedicated upgrade process, waiting for their binaries to be replaced by kubernetes
		// - this can only happen if the statefulset is ready, therefore we are returning ready here
		if slices.Contains(p.Plan, automationAgentKubeUpgradeMove) {
			log.Debug("cluster is in changeVersionKube mode, returning the agent is ready.")
			return true
		}
	}
	return false
}
