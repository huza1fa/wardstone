package investigations

import (
	"context"
	"fmt"
	"strings"

	"github.com/wardstone-project/wardstone/internal/agent"
	"github.com/wardstone-project/wardstone/internal/connectors/ticketfacts"
	"github.com/wardstone-project/wardstone/internal/domain"
	"github.com/wardstone-project/wardstone/internal/specialists"
	"github.com/wardstone-project/wardstone/internal/workflows"
)

const (
	maxDetailedSteps    = 6
	maxStepSummaryBytes = 3000
	maxStepItems        = 8
	maxStepItemBytes    = 400
	maxRelatedTickets   = 20
)

func workflowRouting(definition workflows.Definition) domain.RoutingDecision {
	return workflows.Routing(definition, definition.Steps[0])
}

func (s *Service) workflowContext(ctx context.Context, id domain.InvestigationID) (*workflows.Context, error) {
	if s.workflows == nil {
		return nil, nil
	}
	workflow, err := s.workflows.WorkflowContext(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("load workflow: %w", err)
	}
	return workflow, nil
}

// collectorMetadata applies the step's administrator-selected inputs. Ticket
// facts must stay exactly as reported, so that collector never sees them.
func collectorMetadata(metadata domain.TicketMetadata, workflow *workflows.Context, capability domain.CapabilityName) domain.TicketMetadata {
	metadata = metadata.Clone()
	if workflow == nil || len(workflow.Step.Inputs) == 0 || capability == ticketfacts.Collect {
		return metadata
	}
	if metadata.Fields == nil {
		metadata.Fields = make(map[string][]string, len(workflow.Step.Inputs))
	}
	for name, value := range workflow.Step.Inputs {
		for existing := range metadata.Fields {
			if strings.TrimSpace(existing) == name {
				delete(metadata.Fields, existing)
			}
		}
		metadata.Fields[name] = []string{value}
	}
	return metadata
}

// workflowPrompt gives a specialist bounded results of earlier steps. A report
// is withheld when its author could read evidence this specialist cannot.
func (s *Service) workflowPrompt(workflow *workflows.Context, profile specialists.Profile) *agent.WorkflowContext {
	if workflow == nil {
		return nil
	}
	result := &agent.WorkflowContext{Name: workflow.Workflow, Step: workflow.Step.Label(), Instructions: workflow.Step.Instructions,
		PreviousSteps: []agent.WorkflowStep{}, RelatedTickets: []agent.WorkflowTicket{}}
	for i, previous := range workflow.Previous {
		step := agent.WorkflowStep{Step: previous.Step.Label(), Outcome: previous.Outcome, Proof: string(previous.Proof), Note: boundedString(previous.Note, maxStepItemBytes)}
		if previous.Report != nil && i >= len(workflow.Previous)-maxDetailedSteps {
			if s.sharesEvidenceScope(previous.Step.Specialist, profile.Name) {
				step.Summary = boundedString(previous.Report.Summary, maxStepSummaryBytes)
				for _, finding := range previous.Report.Findings[:min(len(previous.Report.Findings), maxStepItems)] {
					step.Findings = append(step.Findings, finding.Kind+": "+boundedString(finding.Statement, maxStepItemBytes))
				}
				for _, unknown := range previous.Report.Unknowns[:min(len(previous.Report.Unknowns), maxStepItems)] {
					step.Unknowns = append(step.Unknowns, boundedString(unknown, maxStepItemBytes))
				}
			} else {
				step.Summary = "Withheld: the earlier specialist could read evidence outside this specialist's scope."
			}
		}
		result.PreviousSteps = append(result.PreviousSteps, step)
	}
	for _, ticket := range workflow.Related[:min(len(workflow.Related), maxRelatedTickets)] {
		result.RelatedTickets = append(result.RelatedTickets, agent.WorkflowTicket{ExternalID: ticket.ExternalID, Summary: boundedString(ticket.Summary, maxStepItemBytes)})
	}
	return result
}

func (s *Service) sharesEvidenceScope(from, to domain.SpecialistName) bool {
	profile, ok := s.specialists.Get(from)
	if !ok {
		return false
	}
	for _, capability := range profile.AllowedCollectors {
		if !s.specialists.AllowsCollector(to, capability) {
			return false
		}
	}
	return true
}

// completeGrouped closes a duplicate ticket without a model call. The open run
// lists it as a related ticket, so later steps still account for it.
func (s *Service) completeGrouped(ctx context.Context, id domain.InvestigationID, ticket domain.Ticket, workflow workflows.Context) error {
	if err := s.store.StartInvestigation(ctx, id, s.clock.Now()); err != nil {
		return fmt.Errorf("start grouped investigation: %w", err)
	}
	summary := fmt.Sprintf("This ticket reports the same issue as %s and is handled together with it in the %s workflow.", workflow.GroupedWith.ExternalID, workflow.Workflow)
	report := &domain.WorkPackage{Version: domain.WorkPackageVersion, Summary: summary, RequesterSummary: summary}
	message := s.outbound(id, ticket, summary)
	if err := s.store.CompleteInvestigation(ctx, id, summary, report, ReportProvider, "workflow", nil, &message, s.config.DeliverRequesterMessages, s.clock.Now()); err != nil {
		return fmt.Errorf("complete grouped investigation: %w", err)
	}
	return nil
}
