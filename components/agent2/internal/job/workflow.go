package job

import (
	"fmt"
	"strings"

	"agent-cli/internal/workflow"
)

// The workflow definitions, their schema and structural checks live in
// internal/workflow; the job package implements the names a workflow
// resolves in Go (builtins.go, gates.go) and runs it (engine.go).

type (
	Workflow        = workflow.Workflow
	Step            = workflow.Step
	CoordinatorStep = workflow.CoordinatorStep
	Role            = workflow.Role
)

const stepEnd = workflow.End

// kindFor is the default workflow kind of a pipeline (AGENT_PIPELINE /
// JOB_KIND): tester for "tester", else coder.
func kindFor(pipeline string) string {
	if pipeline == "tester" {
		return "tester"
	}
	return "coder"
}

// loadWorkflow returns the job's workflow: the handshake's (parsed and
// validated), else the embedded system workflow of the pipeline.
func loadWorkflow(cfg Config, pipeline string) (*Workflow, error) {
	if strings.TrimSpace(cfg.Workflow) == "" {
		return workflow.Default(kindFor(pipeline)), nil
	}
	wf, err := workflow.Parse([]byte(cfg.Workflow))
	if err != nil {
		return nil, fmt.Errorf("handshake workflow: %w", err)
	}
	return wf, nil
}

// role returns a role of the job's workflow (defaults when undeclared).
func (j *Job) role(name string) Role { return j.wf.Role(name) }

// RolePhase returns the orchestrator phase (BLUEPRINT, EXECUTION, REVIEW,
// DOCUMENTATION) of a role of the job's workflow: its LLM endpoint and
// context window.
func (j *Job) RolePhase(role string) string {
	return strings.ToUpper(j.role(role).PhaseName())
}

// WorkflowKind is the kind of the job's workflow ("" when invalid).
func (j *Job) WorkflowKind() string {
	if j.wf == nil {
		return ""
	}
	return j.wf.Kind
}
