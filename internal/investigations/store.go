package investigations

import (
	"context"
	"errors"
	"time"

	"github.com/wardstone-project/wardstone/internal/audit"
	"github.com/wardstone-project/wardstone/internal/domain"
	"github.com/wardstone-project/wardstone/internal/workflows"
)

var (
	ErrNotFound          = errors.New("investigation not found")
	ErrInvalidTransition = errors.New("invalid investigation transition")
	ErrReplyLimit        = errors.New("case reached its attempt limit")
	ErrUnauthorizedReply = errors.New("reply author is not the ticket requester")
	// ErrReplyArrived rejects a result computed before the newest requester
	// reply was stored. The run must repeat with the complete conversation.
	ErrReplyArrived = errors.New("a requester reply arrived during the run")
)

type CollectionFailure struct {
	Source     domain.ConnectorName
	Capability domain.CapabilityName
	Error      string
	Duration   time.Duration
}

type ActionEvaluation struct {
	Action domain.ProposedAction
	Policy domain.PolicyResult
}

type ToolInvocation struct {
	Connector  domain.ConnectorName
	Capability domain.CapabilityName
}

type Store interface {
	ReceiveTicket(context.Context, domain.Ticket, domain.Investigation) (domain.InvestigationID, bool, error)
	GetInvestigation(context.Context, domain.InvestigationID) (domain.Investigation, error)
	GetTicket(context.Context, domain.InvestigationID) (domain.Ticket, error)
	ListMessages(context.Context, domain.InvestigationID) ([]domain.CaseMessage, error)
	// ListPriorMessages returns the conversation from earlier attempts of the
	// same case, oldest first, with the text an operator approved. Questions
	// that an unfinished attempt left unanswered are omitted.
	ListPriorMessages(context.Context, domain.InvestigationID) ([]domain.CaseMessage, error)
	Dispatch(context.Context, domain.InvestigationID, domain.RoutingDecision, time.Time) error
	StartInvestigation(context.Context, domain.InvestigationID, time.Time) error
	RecordToolInvocations(context.Context, domain.InvestigationID, []ToolInvocation, time.Time) error
	RecordEvidence(context.Context, domain.InvestigationID, []domain.Evidence, []CollectionFailure, time.Time) error
	// ListEvidence returns newest observations with explicit allowed capability
	// provenance, bounded by limit, ordered by observed_at DESC then ID DESC.
	// Empty allowlists return no evidence; legacy unstamped evidence stays hidden.
	ListEvidence(context.Context, domain.InvestigationID, []domain.CapabilityName, int) ([]domain.Evidence, error)
	CompleteInvestigation(context.Context, domain.InvestigationID, string, *domain.WorkPackage, domain.ModelProviderName, string, []ActionEvaluation, *domain.CaseMessage, bool, time.Time) error
	// RecordModelRetry audits a second model call within the same run.
	RecordModelRetry(context.Context, domain.InvestigationID, string, time.Time) error
	WaitForRequester(context.Context, domain.InvestigationID, domain.CaseMessage, bool, time.Time) error
	Handoff(context.Context, domain.InvestigationID, domain.SpecialistName, domain.SpecialistName, string, time.Time) error
	ReceiveRequesterReply(context.Context, domain.ConnectorName, string, domain.CaseMessage, time.Time) (domain.InvestigationID, bool, error)
	FailInvestigation(context.Context, domain.InvestigationID, string, time.Time) error
	Timeline(context.Context, domain.InvestigationID) ([]audit.Event, error)
}

// WorkflowStore is the durable side of administrator-defined workflows. Run
// transitions commit together with the investigation change that causes them.
type WorkflowStore interface {
	// DispatchWorkflow assigns the first step and starts a run, or joins the open
	// run that has the same nonempty group key.
	DispatchWorkflow(context.Context, domain.InvestigationID, workflows.Definition, string, domain.RoutingDecision, time.Time) error
	// WorkflowContext returns nil when the attempt is not part of a workflow.
	WorkflowContext(context.Context, domain.InvestigationID) (*workflows.Context, error)
}
