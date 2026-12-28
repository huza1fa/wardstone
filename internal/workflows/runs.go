package workflows

import (
	"errors"
	"time"

	"github.com/wardstone-project/wardstone/internal/cases"
	"github.com/wardstone-project/wardstone/internal/domain"
)

type RunStatus string

const (
	RunRunning   RunStatus = "RUNNING"
	RunCompleted RunStatus = "COMPLETED"
	RunStopped   RunStatus = "STOPPED"
	RunCancelled RunStatus = "CANCELLED"
)

type StepStatus string

const (
	StepPending StepStatus = "PENDING"
	StepActive  StepStatus = "ACTIVE"
	// StepNeedsDecision holds the run because a report escalated or outside
	// work was reported as failed. Only an operator can continue or stop it.
	StepNeedsDecision StepStatus = "NEEDS_DECISION"
	StepCompleted     StepStatus = "COMPLETED"
	StepStopped       StepStatus = "STOPPED"
	StepSkipped       StepStatus = "SKIPPED"
)

// Proof records who says a step is finished. Only ProofWardstone means that
// Wardstone did or observed the work itself.
type Proof string

const (
	ProofWardstone Proof = "wardstone"
	ProofPerson    Proof = "person"
	ProofTool      Proof = "tool"
)

const (
	OutcomeDone      = "done"
	OutcomeFailed    = "failed"
	OutcomeApproved  = "approved"
	OutcomeContinued = "continued"
	OutcomeRejected  = "rejected"
	OutcomeCancelled = "cancelled"
)

type TicketRef struct {
	Source     domain.ConnectorName `json:"source"`
	ExternalID string               `json:"external_id"`
	Summary    string               `json:"summary"`
}

type StepState struct {
	Step
	Status              StepStatus                 `json:"status"`
	InvestigationID     domain.InvestigationID     `json:"investigation_id,omitempty"`
	InvestigationStatus domain.InvestigationStatus `json:"investigation_status,omitempty"`
	StartedAt           *time.Time                 `json:"started_at,omitempty"`
	DueAt               *time.Time                 `json:"due_at,omitempty"`
	Overdue             bool                       `json:"overdue"`
	CompletedAt         *time.Time                 `json:"completed_at,omitempty"`
	Actor               string                     `json:"actor,omitempty"`
	Proof               Proof                      `json:"proof,omitempty"`
	Outcome             string                     `json:"outcome,omitempty"`
	Note                string                     `json:"note,omitempty"`
}

type Run struct {
	ID          domain.WorkflowRunID   `json:"id"`
	Workflow    string                 `json:"workflow"`
	Description string                 `json:"description,omitempty"`
	CaseID      domain.InvestigationID `json:"case_id"`
	// LatestInvestigationID is the newest attempt, where the audit trail continues.
	LatestInvestigationID domain.InvestigationID `json:"latest_investigation_id"`
	Status                RunStatus              `json:"status"`
	Ticket                TicketRef              `json:"ticket"`
	Related               []TicketRef            `json:"related_tickets"`
	Steps                 []StepState            `json:"steps"`
	CreatedAt             time.Time              `json:"created_at"`
	CompletedAt           *time.Time             `json:"completed_at,omitempty"`
}

// PreviousStep is what a later investigate step may know about an earlier one.
type PreviousStep struct {
	Step    Step
	Outcome string
	Proof   Proof
	Note    string
	Report  *domain.WorkPackage
}

// Context describes the workflow position of one investigation attempt.
type Context struct {
	RunID    domain.WorkflowRunID
	Workflow string
	// GroupedWith is set when this ticket joined another ticket's open run.
	GroupedWith *TicketRef
	Step        Step
	Previous    []PreviousStep
	Related     []TicketRef
}

var (
	ErrNotFound = errors.New("workflow run not found")
	ErrConflict = errors.New("workflow step is not waiting for this action")
	ErrInvalid  = errors.New("invalid workflow command")
)

// Decision continues or stops a run that is waiting for an operator.
type Decision struct {
	cases.Command
	Decision string `json:"decision"`
}

func (d Decision) Validate() error {
	if d.Command.Validate() != nil || (d.Decision != "continue" && d.Decision != "stop") {
		return ErrInvalid
	}
	return nil
}

// TaskReport records that outside work finished or failed. Reason is the note.
type TaskReport struct {
	cases.Command
	Outcome string `json:"outcome"`
}

func (r TaskReport) Validate() error {
	if r.Command.Validate() != nil || (r.Outcome != OutcomeDone && r.Outcome != OutcomeFailed) {
		return ErrInvalid
	}
	return nil
}

// ToolReport is the machine form of TaskReport. The Actor names the tool, and
// the open run is found from the Jira issue key the tool already knows.
type ToolReport struct {
	TaskReport
	Ticket string `json:"ticket"`
	Step   string `json:"step"`
}

func (r ToolReport) Validate() error {
	if r.TaskReport.Validate() != nil || r.Ticket == "" || len(r.Ticket) > 256 || !identifier.MatchString(r.Step) {
		return ErrInvalid
	}
	return nil
}
