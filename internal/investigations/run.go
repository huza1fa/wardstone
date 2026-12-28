package investigations

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/wardstone-project/wardstone/internal/agent"
	"github.com/wardstone-project/wardstone/internal/audit"
	"github.com/wardstone-project/wardstone/internal/connectors"
	"github.com/wardstone-project/wardstone/internal/domain"
	"github.com/wardstone-project/wardstone/internal/specialists"
)

const (
	// A longer provider delay goes back to the durable queue instead of holding
	// a worker and its lease.
	maxInlineRetryDelay = 10 * time.Second
	maxRejectionReason  = 200
	// ReportProvider identifies reports written by Wardstone instead of a model.
	ReportProvider        = domain.ModelProviderName("wardstone")
	escalationModel       = "escalation"
	escalationForOperator = "Your request needs a person to review it. An operator will follow up."
)

// dispatch assigns the first specialist. Workflows win over routing rules, and
// rules win over the model's intent classification.
func (s *Service) dispatch(ctx context.Context, id domain.InvestigationID, ticket domain.Ticket) (domain.SpecialistName, error) {
	if definition, ok := s.config.Workflows.Match(ticket); ok {
		decision := workflowRouting(definition)
		if err := s.workflows.DispatchWorkflow(ctx, id, definition, definition.GroupKey(ticket), decision, s.clock.Now()); err != nil {
			return "", fmt.Errorf("start workflow: %w", err)
		}
		return decision.Specialist, nil
	}
	decision := s.dispatcher.Dispatch(ticket)
	if decision.Source == domain.RoutingSourceFallback {
		var err error
		if decision, err = s.classifyIntent(ctx, ticket, decision); err != nil {
			return "", fmt.Errorf("classify ticket intent: %w", err)
		}
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := s.store.Dispatch(ctx, id, decision, s.clock.Now()); err != nil {
		return "", fmt.Errorf("dispatch investigation: %w", err)
	}
	return decision.Specialist, nil
}

// conversation joins earlier attempts with this one. Reasoning uses the text an
// operator approved, while the immutable ledger keeps the model's drafts.
func (s *Service) conversation(ctx context.Context, id domain.InvestigationID) ([]domain.CaseMessage, error) {
	prior, err := s.store.ListPriorMessages(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("load earlier conversation: %w", err)
	}
	messages, err := s.store.ListMessages(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("load conversation: %w", err)
	}
	if reader, ok := s.store.(interface {
		ListDeliveries(context.Context, domain.InvestigationID) ([]domain.MessageDelivery, error)
	}); ok {
		deliveries, err := reader.ListDeliveries(ctx, id)
		if err != nil {
			return nil, fmt.Errorf("load reviewed conversation: %w", err)
		}
		for i := range messages {
			for _, d := range deliveries {
				if d.MessageID == messages[i].ID && d.ReviewedBody != "" {
					messages[i].Body = d.ReviewedBody
				}
			}
		}
	}
	return append(prior, messages...), nil
}

// answerContext is the authority frozen before the provider sees the request.
type answerContext struct {
	id         domain.InvestigationID
	profile    specialists.Profile
	constraint string
	handoffs   bool
	scoring    domain.VendorReviewContext
	supplied   []domain.Evidence
	current    []domain.Evidence
	fresh      map[domain.EvidenceID]bool
}

type answer struct {
	result   agent.Result
	question string
	handoff  *agent.Handoff
	actions  []domain.ProposedAction
}

// diagnose gives the model one more try after an unusable answer and a short
// outage. Every answer passes the same checks; a retry never relaxes them.
func (s *Service) diagnose(ctx context.Context, id domain.InvestigationID, request agent.Request, accepted answerContext) (answer, error) {
	rejection := ""
	// Each kind of failure has its own retry, so a provider blip does not use up
	// the chance to correct an unusable answer. A run makes at most three calls.
	retried := map[string]bool{}
	for {
		attempt, err := cloneRequest(request)
		if err != nil {
			return answer{}, err
		}
		if rejection != "" {
			attempt.Warnings = append(attempt.Warnings, "Your previous response was rejected: "+rejection)
		}
		result, err := s.callModel(ctx, attempt)
		if err == nil {
			var parsed answer
			if parsed, err = s.interpret(accepted, result); err == nil {
				return parsed, nil
			}
			err = agent.InvalidOutput(err)
		}
		if ctx.Err() != nil {
			return answer{}, ctx.Err()
		}
		delay, reason := s.config.ModelRetryDelay, "invalid_output"
		transient, isTransient := agent.AsTransient(err)
		var invalid *agent.InvalidOutputError
		switch {
		case isTransient:
			delay, reason = max(delay, transient.RetryAfter), "provider_unavailable"
		case errors.As(err, &invalid):
			rejection = boundedString(strings.ToValidUTF8(err.Error(), "?"), maxRejectionReason)
		default:
			return answer{}, err
		}
		if retried[reason] || delay > maxInlineRetryDelay {
			return answer{}, err
		}
		retried[reason] = true
		if err := s.store.RecordModelRetry(ctx, id, reason, s.clock.Now()); err != nil {
			return answer{}, fmt.Errorf("record model retry: %w", err)
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return answer{}, ctx.Err()
		case <-timer.C:
		}
	}
}

func (s *Service) callModel(ctx context.Context, request agent.Request) (agent.Result, error) {
	modelCtx, cancel := context.WithTimeout(ctx, s.config.ModelTimeout)
	defer cancel()
	result, err := s.model.Diagnose(modelCtx, request)
	if err == nil {
		return result, nil
	}
	err = fmt.Errorf("generate diagnosis: %w", err)
	if _, transient := agent.AsTransient(err); !transient && ctx.Err() == nil && errors.Is(modelCtx.Err(), context.DeadlineExceeded) {
		err = &agent.TransientError{Err: err}
	}
	return agent.Result{}, err
}

// cloneRequest isolates each call, because a provider may modify its request.
func cloneRequest(request agent.Request) (agent.Request, error) {
	encoded, err := json.Marshal(request)
	if err != nil {
		return agent.Request{}, fmt.Errorf("encode model request: %w", err)
	}
	var clone agent.Request
	if err := json.Unmarshal(encoded, &clone); err != nil {
		return agent.Request{}, fmt.Errorf("copy model request: %w", err)
	}
	return clone, nil
}

// interpret validates one model answer without side effects.
func (s *Service) interpret(accepted answerContext, result agent.Result) (answer, error) {
	if accepted.constraint == "final_report" && (result.FollowUpQuestion != "" || result.Handoff != nil) {
		return answer{}, errors.New("this run requires a final report, not a requester question or handoff")
	}
	if len(result.FollowUpQuestion) > maxFollowUpQuestionSize {
		return answer{}, fmt.Errorf("model follow-up question exceeds %d bytes", maxFollowUpQuestionSize)
	}
	if result.FollowUpQuestion != "" && !usableText(result.FollowUpQuestion) {
		return answer{}, errors.New("model follow-up question must be nonblank valid UTF-8 without NUL")
	}
	if result.Handoff != nil {
		if result.Diagnosis != "" || result.FollowUpQuestion != "" || len(result.Actions) != 0 || result.WorkPackage != nil || result.VendorAssessment != nil {
			return answer{}, errors.New("model handoff cannot include a diagnosis, question, actions, or work package")
		}
		if result.Handoff.Specialist == "" || len(result.Handoff.Reason) > maxActionReasonSize || !usableText(result.Handoff.Reason) {
			return answer{}, errors.New("model handoff requires a target specialist and concise reason")
		}
		if !accepted.handoffs {
			return answer{}, errors.New("a workflow step cannot hand off to another specialist")
		}
		if !s.specialists.AllowsHandoff(accepted.profile.Name, result.Handoff.Specialist) {
			return answer{}, fmt.Errorf("specialist %q cannot hand off to %q", accepted.profile.Name, result.Handoff.Specialist)
		}
		handoff := *result.Handoff
		return answer{handoff: &handoff}, nil
	}
	if result.FollowUpQuestion != "" {
		if result.Diagnosis != "" || len(result.Actions) != 0 || result.WorkPackage != nil || result.VendorAssessment != nil {
			return answer{}, errors.New("model follow-up question cannot include a diagnosis, actions, or work package")
		}
		return answer{question: result.FollowUpQuestion}, nil
	}
	result, err := FinalizeReport(accepted.profile.Name, accepted.scoring, result, accepted.supplied, accepted.current)
	if err != nil {
		return answer{}, err
	}
	actions, err := s.validateProposals(accepted, result.Actions)
	if err != nil {
		return answer{}, err
	}
	return answer{result: result, actions: actions}, nil
}

func (s *Service) validateProposals(accepted answerContext, proposed []agent.ProposedAction) ([]domain.ProposedAction, error) {
	if len(proposed) > maxProposedActions {
		return nil, fmt.Errorf("model proposed %d actions; limit is %d", len(proposed), maxProposedActions)
	}
	// Snapshot all proposals before calling any component that may retain or
	// mutate its input, so validators cannot rewrite later provider proposals.
	proposals := make([]agent.ProposedAction, len(proposed))
	for i, proposal := range proposed {
		proposals[i] = proposal
		proposals[i].Arguments = append(json.RawMessage(nil), proposal.Arguments...)
		proposals[i].EvidenceIDs = append([]domain.EvidenceID(nil), proposal.EvidenceIDs...)
	}
	evidenceSet := make(map[domain.EvidenceID]domain.Evidence, len(accepted.supplied))
	for _, item := range accepted.supplied {
		evidenceSet[item.ID] = item
	}
	validated := make([]domain.ProposedAction, 0, len(proposals))
	for _, proposal := range proposals {
		if len(proposal.Reason) > maxActionReasonSize || !usableText(proposal.Reason) || len(proposal.EvidenceIDs) == 0 || len(proposal.EvidenceIDs) > maxPromptEvidence {
			return nil, errors.New("proposed actions require a reason and at least one evidence ID")
		}
		definition, err := s.registry.Get(proposal.Capability)
		if err != nil {
			return nil, fmt.Errorf("validate proposed capability: %w", err)
		}
		seenIDs := make(map[domain.EvidenceID]bool)
		referenced := make([]domain.Evidence, 0, len(proposal.EvidenceIDs))
		for _, evidenceID := range proposal.EvidenceIDs {
			if _, ok := evidenceSet[evidenceID]; !ok {
				return nil, fmt.Errorf("proposed action references unknown evidence %q", evidenceID)
			}
			if seenIDs[evidenceID] {
				return nil, errors.New("proposed action contains duplicate evidence IDs")
			}
			seenIDs[evidenceID] = true
			if definition.Effect == domain.EffectMutate && (!accepted.fresh[evidenceID] || !freshObservation(evidenceSet[evidenceID], s.clock.Now())) {
				return nil, errors.New("mutation proposal requires fresh current-run evidence; historical or stale reference rejected")
			}
			referenced = append(referenced, evidenceSet[evidenceID])
		}
		action := domain.ProposedAction{
			ID: domain.NewActionID(), InvestigationID: accepted.id, Capability: proposal.Capability,
			Arguments: proposal.Arguments, Reason: proposal.Reason,
			EvidenceIDs: append([]domain.EvidenceID(nil), proposal.EvidenceIDs...), CreatedAt: s.clock.Now(),
		}
		if err := action.Seal(); err != nil {
			return nil, fmt.Errorf("seal proposed action: %w", err)
		}
		if err := s.registry.ValidateAction(cloneAction(action)); err != nil {
			return nil, fmt.Errorf("validate proposed action: %w", err)
		}
		if !s.specialists.AllowsCapability(accepted.profile.Name, action.Capability) {
			return nil, fmt.Errorf("specialist %q is not permitted to propose capability %q", accepted.profile.Name, action.Capability)
		}
		for _, collector := range s.collectors {
			if validator, ok := collector.(connectors.ProposalValidator); ok {
				if err := validator.ValidateProposal(cloneAction(action), cloneEvidence(referenced)); err != nil {
					return nil, fmt.Errorf("proposal validation failed for connector %q", collector.Name())
				}
			}
		}
		validated = append(validated, action)
	}
	return validated, nil
}

// ReportActor attributes a report to the model, or to Wardstone when no model
// wrote it.
func ReportActor(provider domain.ModelProviderName) audit.ActorType {
	if provider == ReportProvider {
		return audit.ActorSystem
	}
	return audit.ActorModel
}

func usableText(value string) bool {
	return strings.TrimSpace(value) != "" && utf8.ValidString(value) && !strings.ContainsRune(value, 0)
}

func (s *Service) outbound(id domain.InvestigationID, ticket domain.Ticket, body string) domain.CaseMessage {
	messageID := domain.NewMessageID()
	return domain.CaseMessage{
		ID: messageID, InvestigationID: id, Source: ticket.Source,
		ExternalID: "wardstone:" + string(messageID), Direction: domain.MessageOutbound,
		Author: "wardstone", Body: body, CreatedAt: s.clock.Now(),
	}
}

// escalate ends the run with a report written by Wardstone, not the model, so
// the operator sees why it stopped and what was still open.
func (s *Service) escalate(ctx context.Context, id domain.InvestigationID, ticket domain.Ticket, reason, open string) error {
	report := &domain.WorkPackage{
		Version: domain.WorkPackageVersion, Summary: reason + " An operator must continue this case.",
		Unknowns: []string{boundedString(open, 2000)}, EscalationReason: reason,
		RequesterSummary: escalationForOperator,
	}
	message := s.outbound(id, ticket, escalationForOperator)
	if err := s.store.CompleteInvestigation(ctx, id, report.Summary, report, ReportProvider, escalationModel, nil, &message, s.config.DeliverRequesterMessages, s.clock.Now()); err != nil {
		return fmt.Errorf("escalate investigation: %w", err)
	}
	return nil
}

func (s *Service) limitReached(ctx context.Context, id domain.InvestigationID, eventType audit.EventType, limit int) (bool, error) {
	timeline, err := s.store.Timeline(ctx, id)
	if err != nil {
		return false, fmt.Errorf("load run limits: %w", err)
	}
	count := 0
	for _, event := range timeline {
		if event.Type == eventType {
			count++
		}
	}
	return count >= limit, nil
}
