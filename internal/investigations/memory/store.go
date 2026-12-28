package memory

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/wardstone-project/wardstone/internal/approvals"
	"github.com/wardstone-project/wardstone/internal/audit"
	"github.com/wardstone-project/wardstone/internal/domain"
	"github.com/wardstone-project/wardstone/internal/investigations"
)

type Store struct {
	mu             sync.Mutex
	tickets        map[domain.TicketID]domain.Ticket
	dedupe         map[string]domain.InvestigationID
	investigations map[domain.InvestigationID]domain.Investigation
	evidence       map[domain.InvestigationID][]domain.Evidence
	messages       map[domain.InvestigationID][]domain.CaseMessage
	messageDedupe  map[string]domain.InvestigationID
	actions        map[domain.InvestigationID][]investigations.ActionEvaluation
	approvals      map[domain.ApprovalID]domain.Approval
	activeApproval map[domain.ActionID]domain.ApprovalID
	events         map[domain.InvestigationID][]audit.Event
	replyPending   map[domain.InvestigationID]bool
	child          map[domain.InvestigationID]domain.InvestigationID
}

func NewStore() *Store {
	return &Store{
		tickets: make(map[domain.TicketID]domain.Ticket), dedupe: make(map[string]domain.InvestigationID),
		investigations: make(map[domain.InvestigationID]domain.Investigation),
		evidence:       make(map[domain.InvestigationID][]domain.Evidence),
		messages:       make(map[domain.InvestigationID][]domain.CaseMessage),
		messageDedupe:  make(map[string]domain.InvestigationID),
		actions:        make(map[domain.InvestigationID][]investigations.ActionEvaluation),
		approvals:      make(map[domain.ApprovalID]domain.Approval),
		activeApproval: make(map[domain.ActionID]domain.ApprovalID),
		events:         make(map[domain.InvestigationID][]audit.Event),
		replyPending:   make(map[domain.InvestigationID]bool),
		child:          make(map[domain.InvestigationID]domain.InvestigationID),
	}
}

func (s *Store) ReceiveTicket(_ context.Context, ticket domain.Ticket, investigation domain.Investigation) (domain.InvestigationID, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := string(ticket.Source) + "\x00" + ticket.ExternalID
	if existing, ok := s.dedupe[key]; ok {
		return existing, false, nil
	}
	s.tickets[ticket.ID] = cloneTicket(ticket)
	investigation.CaseID = investigation.ID
	s.investigations[investigation.ID] = cloneInvestigation(investigation)
	s.dedupe[key] = investigation.ID
	s.appendEvent(investigation.ID, audit.TicketReceived, audit.ActorConnector, string(ticket.Source), ticket.CreatedAt, map[string]any{
		"ticket_id": ticket.ID, "source": ticket.Source, "external_id": ticket.ExternalID,
	})
	return investigation.ID, true, nil
}

func (s *Store) GetInvestigation(_ context.Context, id domain.InvestigationID) (domain.Investigation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	item, ok := s.investigations[id]
	if !ok {
		return domain.Investigation{}, investigations.ErrNotFound
	}
	return cloneInvestigation(item), nil
}

func (s *Store) GetTicket(_ context.Context, id domain.InvestigationID) (domain.Ticket, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	inv, ok := s.investigations[id]
	if !ok {
		return domain.Ticket{}, investigations.ErrNotFound
	}
	return cloneTicket(s.tickets[inv.TicketID]), nil
}

func (s *Store) ListMessages(_ context.Context, id domain.InvestigationID) ([]domain.CaseMessage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.investigations[id]; !ok {
		return nil, investigations.ErrNotFound
	}
	items := s.messages[id]
	result := make([]domain.CaseMessage, len(items))
	copy(result, items)
	return result, nil
}

// ListPriorMessages mirrors the PostgreSQL rule: an unfinished attempt's
// unanswered question is not part of the conversation.
func (s *Store) ListPriorMessages(_ context.Context, id domain.InvestigationID) ([]domain.CaseMessage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	item, ok := s.investigations[id]
	if !ok {
		return nil, investigations.ErrNotFound
	}
	var result []domain.CaseMessage
	for parent := item.ParentID; parent != ""; parent = s.investigations[parent].ParentID {
		messages := append([]domain.CaseMessage(nil), s.messages[parent]...)
		for s.investigations[parent].Status != domain.InvestigationCompleted && len(messages) > 0 && messages[len(messages)-1].Direction == domain.MessageOutbound {
			messages = messages[:len(messages)-1]
		}
		result = append(messages, result...)
	}
	return result, nil
}

func (s *Store) RecordModelRetry(_ context.Context, id domain.InvestigationID, reason string, at time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.requireRunning(id); err != nil {
		return err
	}
	s.appendEvent(id, audit.ModelRetried, audit.ActorSystem, "orchestrator", at, map[string]any{"reason": reason})
	return nil
}

func (s *Store) ListEvidence(ctx context.Context, id domain.InvestigationID, capabilities []domain.CapabilityName, limit int) ([]domain.Evidence, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if limit < 1 {
		limit = 1
	} else if limit > 128 {
		limit = 128
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.investigations[id]; !ok {
		return nil, investigations.ErrNotFound
	}
	allowed := make(map[domain.CapabilityName]bool, len(capabilities))
	for _, capability := range capabilities {
		if capability != "" {
			allowed[capability] = true
		}
	}
	items := make([]domain.Evidence, 0)
	for _, item := range s.evidence[id] {
		if allowed[item.Capability] {
			items = append(items, item)
		}
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].ObservedAt.Equal(items[j].ObservedAt) {
			return items[i].ID > items[j].ID
		}
		return items[i].ObservedAt.After(items[j].ObservedAt)
	})
	if len(items) > limit {
		items = items[:limit]
	}
	for i := range items {
		items[i].Data = append(json.RawMessage(nil), items[i].Data...)
	}
	return items, nil
}

func (s *Store) Dispatch(ctx context.Context, id domain.InvestigationID, decision domain.RoutingDecision, at time.Time) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := decision.Validate(); err != nil {
		return fmt.Errorf("%w: invalid routing decision: %v", investigations.ErrInvalidTransition, err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	item, ok := s.investigations[id]
	if !ok {
		return investigations.ErrNotFound
	}
	if item.Routing != nil {
		if item.Routing.Equal(decision) {
			return nil
		}
		return fmt.Errorf("%w: routing decision already selected", investigations.ErrInvalidTransition)
	}
	if item.Status != domain.InvestigationPending || item.Specialist != "" {
		return investigations.ErrInvalidTransition
	}
	item.Specialist, item.Routing = decision.Specialist, &decision
	s.investigations[id] = cloneInvestigation(item)
	s.appendEvent(id, audit.DispatcherRouted, audit.ActorSystem, "dispatcher", at, decision)
	return nil
}

func (s *Store) StartInvestigation(_ context.Context, id domain.InvestigationID, at time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	item, ok := s.investigations[id]
	if !ok {
		return investigations.ErrNotFound
	}
	if item.Status == domain.InvestigationRunning || item.Status == domain.InvestigationPending {
		delete(s.replyPending, id)
	}
	if item.Status == domain.InvestigationRunning {
		return nil
	}
	if item.Status != domain.InvestigationPending {
		return fmt.Errorf("%w: %s to RUNNING", investigations.ErrInvalidTransition, item.Status)
	}
	item.Status, item.StartedAt = domain.InvestigationRunning, &at
	s.investigations[id] = item
	s.appendEvent(id, audit.InvestigationStarted, audit.ActorSystem, "orchestrator", at, map[string]any{"prompt_version": item.PromptVersion})
	if item.Specialist != "" {
		s.appendEvent(id, audit.SpecialistStarted, audit.ActorSystem, string(item.Specialist), at, map[string]any{"specialist": item.Specialist})
	}
	return nil
}

func (s *Store) RecordToolInvocations(_ context.Context, id domain.InvestigationID, tools []investigations.ToolInvocation, at time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.requireRunning(id); err != nil {
		return err
	}
	for _, tool := range tools {
		s.appendEvent(id, audit.ToolInvoked, audit.ActorSystem, "orchestrator", at, map[string]any{"connector": tool.Connector, "capability": tool.Capability})
	}
	return nil
}

func (s *Store) RecordEvidence(_ context.Context, id domain.InvestigationID, items []domain.Evidence, failures []investigations.CollectionFailure, at time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.requireRunning(id); err != nil {
		return err
	}
	for _, item := range items {
		copy := item
		copy.InvestigationID = id
		copy.Data = append(json.RawMessage(nil), item.Data...)
		s.evidence[id] = append(s.evidence[id], copy)
		s.appendEvent(id, audit.EvidenceCollected, audit.ActorConnector, string(item.Source), at, audit.EvidenceData(item))
	}
	for _, failure := range failures {
		s.appendEvent(id, audit.EvidenceCollectionFailed, audit.ActorConnector, string(failure.Source), at, map[string]any{
			"capability": failure.Capability, "error": failure.Error, "duration_ms": failure.Duration.Milliseconds(),
		})
	}
	return nil
}

func (s *Store) CompleteInvestigation(_ context.Context, id domain.InvestigationID, diagnosis string, report *domain.WorkPackage, provider domain.ModelProviderName, model string, evaluations []investigations.ActionEvaluation, resultMessage *domain.CaseMessage, _ bool, at time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.requireRunning(id); err != nil {
		return err
	}
	if s.replyPending[id] {
		return investigations.ErrReplyArrived
	}
	if resultMessage != nil && (resultMessage.ID == "" || resultMessage.ExternalID == "" || resultMessage.Direction != domain.MessageOutbound || resultMessage.Body == "") {
		return investigations.ErrInvalidTransition
	}
	if report != nil {
		if err := report.ValidateStructure(); err != nil {
			return fmt.Errorf("invalid work package: %w", err)
		}
	}
	item := s.investigations[id]
	item.Diagnosis, item.ModelProvider, item.Model = diagnosis, provider, model
	item.WorkPackage = report.Clone()
	if data := audit.VendorRiskData(report); data != nil {
		s.appendEvent(id, audit.VendorRiskScored, audit.ActorSystem, "vendor-risk", at, data)
	}
	s.appendEvent(id, audit.DiagnosisGenerated, investigations.ReportActor(provider), string(provider), at, map[string]any{"model": model})
	for _, evaluation := range evaluations {
		s.actions[id] = append(s.actions[id], cloneEvaluation(evaluation))
		s.appendEvent(id, audit.ActionProposed, audit.ActorModel, string(provider), at, map[string]any{
			"action_id": evaluation.Action.ID, "capability": evaluation.Action.Capability,
			"arguments": evaluation.Action.Arguments, "reason": evaluation.Action.Reason,
			"digest": evaluation.Action.Digest, "evidence_ids": evaluation.Action.EvidenceIDs,
		})
		s.appendEvent(id, audit.PolicyEvaluated, audit.ActorSystem, "policy", at, map[string]any{
			"action_id": evaluation.Action.ID, "decision": evaluation.Policy.Decision, "reason": evaluation.Policy.Reason,
		})
	}
	if resultMessage != nil {
		message := *resultMessage
		message.InvestigationID = id
		s.messages[id] = append(s.messages[id], message)
		s.messageDedupe[string(message.Source)+"\x00"+message.ExternalID] = id
	}
	item.Status, item.CompletedAt = domain.InvestigationCompleted, &at
	s.investigations[id] = item
	if item.Specialist != "" {
		s.appendEvent(id, audit.SpecialistCompleted, audit.ActorSystem, string(item.Specialist), at, map[string]any{"specialist": item.Specialist})
	}
	s.appendEvent(id, audit.InvestigationCompleted, audit.ActorSystem, "orchestrator", at, map[string]any{"actions_proposed": len(evaluations)})
	return nil
}

func (s *Store) Handoff(_ context.Context, id domain.InvestigationID, from, to domain.SpecialistName, reason string, at time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if reason == "" || from == "" || to == "" || from == to {
		return investigations.ErrInvalidTransition
	}
	item, ok := s.investigations[id]
	if !ok {
		return investigations.ErrNotFound
	}
	if item.Status != domain.InvestigationRunning || item.Specialist != from {
		return investigations.ErrInvalidTransition
	}
	item.Status, item.Specialist = domain.InvestigationPending, to
	s.investigations[id] = item
	s.appendEvent(id, audit.SpecialistHandedOff, audit.ActorModel, string(from), at, map[string]any{
		"from": from, "to": to, "reason": reason,
	})
	return nil
}

func (s *Store) WaitForRequester(_ context.Context, id domain.InvestigationID, message domain.CaseMessage, _ bool, at time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.requireRunning(id); err != nil {
		return err
	}
	if s.replyPending[id] {
		return investigations.ErrReplyArrived
	}
	if message.ID == "" || message.ExternalID == "" || message.Direction != domain.MessageOutbound || message.Body == "" {
		return investigations.ErrInvalidTransition
	}
	message.InvestigationID = id
	s.messages[id] = append(s.messages[id], message)
	s.messageDedupe[string(message.Source)+"\x00"+message.ExternalID] = id
	item := s.investigations[id]
	item.Status = domain.InvestigationWaiting
	s.investigations[id] = item
	s.appendEvent(id, audit.RequesterQuestionAsked, audit.ActorModel, "wardstone", at, map[string]any{"message_id": message.ID})
	return nil
}

func (s *Store) ReceiveRequesterReply(_ context.Context, source domain.ConnectorName, ticketExternalID string, message domain.CaseMessage, at time.Time) (domain.InvestigationID, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	messageKey := string(source) + "\x00" + message.ExternalID
	if existing, ok := s.messageDedupe[messageKey]; ok {
		return existing, false, nil
	}
	id, ok := s.dedupe[string(source)+"\x00"+ticketExternalID]
	if !ok {
		return "", false, investigations.ErrNotFound
	}
	for s.child[id] != "" {
		id = s.child[id]
	}
	item := s.investigations[id]
	ticket := s.tickets[item.TicketID]
	if !strings.EqualFold(message.Author, ticket.ReporterEmail) {
		return "", false, investigations.ErrUnauthorizedReply
	}
	message.Author = ticket.ReporterEmail
	if item.Status == domain.InvestigationCompleted {
		parent := item
		item = domain.Investigation{ID: domain.NewInvestigationID(), CaseID: parent.CaseID, ParentID: parent.ID, TicketID: parent.TicketID,
			Status: domain.InvestigationPending, PromptVersion: parent.PromptVersion, Specialist: parent.Specialist, Routing: parent.Routing, CreatedAt: at}
		s.child[parent.ID] = item.ID
		id = item.ID
		s.appendEvent(parent.ID, audit.CaseFollowUpCreated, audit.ActorConnector, string(source), at, map[string]any{"investigation_id": id})
		s.appendEvent(id, audit.CaseAttemptCreated, audit.ActorConnector, string(source), at, map[string]any{"parent_id": parent.ID})
	}
	resumed := item.Status == domain.InvestigationWaiting
	if resumed {
		item.Status = domain.InvestigationPending
	}
	s.replyPending[id] = item.Status == domain.InvestigationRunning
	message.InvestigationID = id
	s.messages[id] = append(s.messages[id], message)
	s.messageDedupe[messageKey] = id
	s.investigations[id] = cloneInvestigation(item)
	s.appendEvent(id, audit.RequesterReplyReceived, audit.ActorConnector, string(source), at, map[string]any{"message_id": message.ID})
	if resumed {
		s.appendEvent(id, audit.InvestigationResumed, audit.ActorSystem, "orchestrator", at, map[string]any{"message_id": message.ID})
	}
	return id, true, nil
}

func (s *Store) FailInvestigation(_ context.Context, id domain.InvestigationID, failure string, at time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	item, ok := s.investigations[id]
	if !ok {
		return investigations.ErrNotFound
	}
	if item.Status == domain.InvestigationCompleted || item.Status == domain.InvestigationFailed {
		return nil
	}
	item.Status, item.Failure, item.CompletedAt = domain.InvestigationFailed, failure, &at
	s.investigations[id] = item
	s.appendEvent(id, audit.InvestigationFailed, audit.ActorSystem, "orchestrator", at, map[string]any{"error": failure})
	return nil
}

func (s *Store) Timeline(_ context.Context, id domain.InvestigationID) ([]audit.Event, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.investigations[id]; !ok {
		return nil, investigations.ErrNotFound
	}
	items := s.events[id]
	result := make([]audit.Event, len(items))
	for i, item := range items {
		result[i] = item
		result[i].Data = append(json.RawMessage(nil), item.Data...)
	}
	return result, nil
}

func (s *Store) Actions(id domain.InvestigationID) []investigations.ActionEvaluation {
	s.mu.Lock()
	defer s.mu.Unlock()
	items := s.actions[id]
	result := make([]investigations.ActionEvaluation, len(items))
	for i, item := range items {
		result[i] = cloneEvaluation(item)
	}
	return result
}

func (s *Store) CreateApproval(ctx context.Context, action domain.ProposedAction, approval domain.Approval, at time.Time) (domain.Approval, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return domain.Approval{}, false, err
	}

	var persisted *investigations.ActionEvaluation
	for i := range s.actions[action.InvestigationID] {
		if s.actions[action.InvestigationID][i].Action.ID == action.ID {
			persisted = &s.actions[action.InvestigationID][i]
			break
		}
	}
	if persisted == nil || persisted.Action.InvestigationID != action.InvestigationID {
		return domain.Approval{}, false, approvals.ErrActionNotEligible
	}
	if persisted.Action.Digest != action.Digest || !persisted.Action.DigestValid() || !action.DigestValid() {
		return domain.Approval{}, false, approvals.ErrActionChanged
	}
	if persisted.Policy.Decision != domain.PolicyRequireApproval {
		return domain.Approval{}, false, approvals.ErrActionNotEligible
	}
	if approval.ID == "" || approval.ActionID != action.ID || approval.ActionDigest != action.Digest ||
		approval.Status != domain.ApprovalPending || !approval.ExpiresAt.After(at) {
		return domain.Approval{}, false, approvals.ErrActionChanged
	}

	if existingID, ok := s.activeApproval[action.ID]; ok {
		existing := s.approvals[existingID]
		if at.Before(existing.ExpiresAt) {
			return existing, false, nil
		}
		s.expireApproval(existing, action.InvestigationID, at)
	}

	s.approvals[approval.ID] = approval
	s.activeApproval[action.ID] = approval.ID
	s.appendEvent(action.InvestigationID, audit.ApprovalRequested, audit.ActorSystem, "approvals", at, map[string]any{
		"approval_id": approval.ID, "action_id": action.ID, "action_digest": action.Digest,
		"expires_at": approval.ExpiresAt,
	})
	return approval, true, nil
}

func (s *Store) GetApproval(ctx context.Context, id domain.ApprovalID) (domain.Approval, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return domain.Approval{}, err
	}
	item, ok := s.approvals[id]
	if !ok {
		return domain.Approval{}, approvals.ErrNotFound
	}
	return item, nil
}

func (s *Store) DecideApproval(ctx context.Context, id domain.ApprovalID, decision domain.ApprovalStatus, actor string, at time.Time) (domain.Approval, error) {
	if err := approvals.ValidateDecisionInput(decision, actor); err != nil {
		return domain.Approval{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return domain.Approval{}, err
	}
	item, ok := s.approvals[id]
	if !ok {
		return domain.Approval{}, approvals.ErrNotFound
	}
	if item.Status == domain.ApprovalExpired {
		return item, approvals.ErrExpired
	}
	if item.Status != domain.ApprovalPending {
		return item, approvals.ErrAlreadyDecided
	}
	investigationID, ok := s.actionInvestigationID(item.ActionID)
	if !ok {
		return domain.Approval{}, approvals.ErrActionNotEligible
	}
	if !at.Before(item.ExpiresAt) {
		s.expireApproval(item, investigationID, at)
		return s.approvals[id], approvals.ErrExpired
	}

	item.Status = decision
	item.Actor = actor
	item.DecidedAt = timePointer(at)
	s.approvals[id] = item
	if decision == domain.ApprovalDenied {
		delete(s.activeApproval, item.ActionID)
	}
	eventType := audit.ApprovalGranted
	if decision == domain.ApprovalDenied {
		eventType = audit.ApprovalDenied
	}
	s.appendEvent(investigationID, eventType, audit.ActorOperator, actor, at, map[string]any{
		"approval_id": item.ID, "action_id": item.ActionID, "action_digest": item.ActionDigest,
	})
	return item, nil
}

func (s *Store) actionInvestigationID(actionID domain.ActionID) (domain.InvestigationID, bool) {
	for investigationID, items := range s.actions {
		for _, item := range items {
			if item.Action.ID == actionID {
				return investigationID, true
			}
		}
	}
	return "", false
}

func (s *Store) expireApproval(item domain.Approval, investigationID domain.InvestigationID, at time.Time) {
	item.Status = domain.ApprovalExpired
	s.approvals[item.ID] = item
	delete(s.activeApproval, item.ActionID)
	s.appendEvent(investigationID, audit.ApprovalExpired, audit.ActorSystem, "approvals", at, map[string]any{
		"approval_id": item.ID, "action_id": item.ActionID, "action_digest": item.ActionDigest,
	})
}

func timePointer(value time.Time) *time.Time { return &value }

func (s *Store) requireRunning(id domain.InvestigationID) error {
	item, ok := s.investigations[id]
	if !ok {
		return investigations.ErrNotFound
	}
	if item.Status != domain.InvestigationRunning {
		return fmt.Errorf("%w: expected RUNNING, got %s", investigations.ErrInvalidTransition, item.Status)
	}
	return nil
}

func (s *Store) appendEvent(id domain.InvestigationID, eventType audit.EventType, actorType audit.ActorType, actorID string, at time.Time, data any) {
	sequence := int64(len(s.events[id]) + 1)
	s.events[id] = append(s.events[id], audit.Event{
		ID: sequence, InvestigationID: id, Sequence: sequence, Type: eventType,
		ActorType: actorType, ActorID: actorID, OccurredAt: at, Data: audit.Data(data),
	})
}

func cloneTicket(ticket domain.Ticket) domain.Ticket {
	ticket.Metadata = ticket.Metadata.Clone()
	return ticket
}

func cloneInvestigation(item domain.Investigation) domain.Investigation {
	item.WorkPackage = item.WorkPackage.Clone()
	if item.Routing != nil {
		decision := *item.Routing
		if decision.Confidence != nil {
			confidence := *decision.Confidence
			decision.Confidence = &confidence
		}
		item.Routing = &decision
	}
	if item.StartedAt != nil {
		started := *item.StartedAt
		item.StartedAt = &started
	}
	if item.CompletedAt != nil {
		completed := *item.CompletedAt
		item.CompletedAt = &completed
	}
	return item
}

func cloneEvaluation(item investigations.ActionEvaluation) investigations.ActionEvaluation {
	item.Action.Arguments = append(json.RawMessage(nil), item.Action.Arguments...)
	item.Action.EvidenceIDs = append([]domain.EvidenceID(nil), item.Action.EvidenceIDs...)
	return item
}
