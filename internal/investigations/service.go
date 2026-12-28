package investigations

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/sync/errgroup"

	"github.com/wardstone-project/wardstone/internal/agent"
	"github.com/wardstone-project/wardstone/internal/audit"
	"github.com/wardstone-project/wardstone/internal/capabilities"
	"github.com/wardstone-project/wardstone/internal/connectors"
	"github.com/wardstone-project/wardstone/internal/domain"
	"github.com/wardstone-project/wardstone/internal/specialists"
	"github.com/wardstone-project/wardstone/internal/worker"
	"github.com/wardstone-project/wardstone/internal/workflows"
)

const (
	maxProposedActions      = 20
	maxFollowUpQuestionSize = 4000
	maxRequesterReplySize   = 16000
	maxDiagnosisSize        = 12000
	maxActionReasonSize     = 2000
	defaultMaxHandoffs      = 3
	defaultMaxFollowUps     = 3
	maxIntentInputBytes     = 64 << 10
	defaultModelRetryDelay  = time.Second
	maxReplyReruns          = 3
)

type PolicyEvaluator interface {
	Evaluate(context.Context, domain.ProposedAction) domain.PolicyResult
}

type Clock interface {
	Now() time.Time
}

type realClock struct{}

func (realClock) Now() time.Time { return time.Now().UTC() }

type Config struct {
	VendorRisk               domain.VendorRiskConfig
	MaxConcurrentCollectors  int
	CollectorTimeout         time.Duration
	ModelTimeout             time.Duration
	PromptVersion            string
	MaxHandoffs              int
	MaxFollowUpQuestions     int
	DeliverRequesterMessages bool
	Specialists              *specialists.Registry
	RoutingRules             []specialists.RouteRule
	IntentClassification     *specialists.IntentConfig
	// ModelRetryDelay separates the model calls one run may make. Zero
	// selects one second.
	ModelRetryDelay time.Duration
	// Workflows are matched before routing rules and require a WorkflowStore.
	Workflows *workflows.Set
}

type Service struct {
	store       Store
	collectors  []connectors.EvidenceCollector
	model       agent.ModelProvider
	registry    *capabilities.Registry
	policy      PolicyEvaluator
	config      Config
	clock       Clock
	specialists *specialists.Registry
	dispatcher  *specialists.Dispatcher
	intent      specialists.IntentConfig
	candidates  []agent.IntentCandidate
	workflows   WorkflowStore
}

func NewService(store Store, collectors []connectors.EvidenceCollector, model agent.ModelProvider, registry *capabilities.Registry, policy PolicyEvaluator, config Config) (*Service, error) {
	if store == nil || model == nil || registry == nil || policy == nil || config.Specialists == nil {
		return nil, errors.New("store, model, capability registry, policy evaluator, and specialist registry are required")
	}
	if config.MaxConcurrentCollectors < 1 {
		return nil, errors.New("max concurrent collectors must be positive")
	}
	if config.CollectorTimeout <= 0 || config.ModelTimeout <= 0 {
		return nil, errors.New("collector and model timeouts must be positive")
	}
	if config.PromptVersion == "" {
		return nil, errors.New("prompt version is required")
	}
	confidence := 1.0
	if err := (domain.RoutingDecision{Specialist: specialists.HelpDesk, Classification: "help_desk",
		Source: domain.RoutingSourceModel, Reason: "validate model identity", Confidence: &confidence,
		ModelProvider: model.Name(), Model: model.Model()}).Validate(); err != nil {
		return nil, fmt.Errorf("model identity: %w", err)
	}
	if config.MaxHandoffs == 0 {
		config.MaxHandoffs = defaultMaxHandoffs
	}
	if config.MaxFollowUpQuestions == 0 {
		config.MaxFollowUpQuestions = defaultMaxFollowUps
	}
	if config.MaxHandoffs < 1 || config.MaxFollowUpQuestions < 1 {
		return nil, errors.New("handoff and follow-up question limits must be positive")
	}
	if config.ModelRetryDelay == 0 {
		config.ModelRetryDelay = defaultModelRetryDelay
	}
	if config.ModelRetryDelay < 0 {
		return nil, errors.New("model retry delay must not be negative")
	}
	workflowStore, _ := store.(WorkflowStore)
	if workflowStore == nil && len(config.Workflows.Definitions()) > 0 {
		return nil, errors.New("workflows require a store that supports them")
	}
	var err error
	config.VendorRisk, err = config.VendorRisk.Validated()
	if err != nil {
		return nil, fmt.Errorf("vendor risk configuration: %w", err)
	}
	dispatcher, err := specialists.NewDispatcherWithRules(config.Specialists, config.RoutingRules)
	if err != nil {
		return nil, fmt.Errorf("create dispatcher: %w", err)
	}
	intent := specialists.DefaultIntentConfig()
	if config.IntentClassification != nil {
		intent = *config.IntentClassification
	}
	if err := intent.Validate(); err != nil {
		return nil, fmt.Errorf("intent classification: %w", err)
	}
	candidates := make([]agent.IntentCandidate, 0, len(config.Specialists.Profiles()))
	for _, name := range dispatcher.Candidates() {
		profile, _ := config.Specialists.Get(name)
		candidates = append(candidates, agent.IntentCandidate{
			Specialist: name, Classification: string(name), Description: boundedString(profile.Instructions, 2000),
		})
	}
	for _, profile := range config.Specialists.Profiles() {
		for _, name := range profile.AllowedCollectors {
			definition, err := registry.Get(name)
			if err != nil {
				return nil, fmt.Errorf("specialist %q references unknown capability %q: %w", profile.Name, name, err)
			}
			if definition.Effect != domain.EffectRead {
				return nil, fmt.Errorf("specialist %q configures mutating collector capability %q", profile.Name, name)
			}
		}
		for _, name := range profile.AllowedCapabilities {
			if _, err := registry.Get(name); err != nil {
				return nil, fmt.Errorf("specialist %q references unknown capability %q: %w", profile.Name, name, err)
			}
		}
	}
	installed := make(map[domain.CapabilityName]bool, len(collectors))
	for _, collector := range collectors {
		if collector == nil {
			return nil, errors.New("installed evidence collector is required")
		}
		name, capability := collector.Name(), collector.Capability()
		definition, err := registry.Get(capability)
		if err != nil {
			return nil, fmt.Errorf("installed collector %q references unknown capability %q", name, capability)
		}
		if definition.Connector != name {
			return nil, fmt.Errorf("installed collector %q does not own capability %q", name, capability)
		}
		if definition.Effect != domain.EffectRead {
			return nil, fmt.Errorf("installed collector %q capability %q must be read-only", name, capability)
		}
		if installed[capability] {
			return nil, fmt.Errorf("duplicate installed collector capability %q", capability)
		}
		installed[capability] = true
	}
	return &Service{
		store: store, collectors: append([]connectors.EvidenceCollector(nil), collectors...),
		model: model, registry: registry, policy: policy, config: config, clock: realClock{},
		specialists: config.Specialists, dispatcher: dispatcher, intent: intent, candidates: candidates, workflows: workflowStore,
	}, nil
}

func (s *Service) SetClockForTest(clock Clock) {
	s.clock = clock
}

func (s *Service) Receive(ctx context.Context, ticket domain.Ticket) (domain.InvestigationID, bool, error) {
	if ticket.ID == "" {
		ticket.ID = domain.NewTicketID()
	}
	if ticket.CreatedAt.IsZero() {
		ticket.CreatedAt = s.clock.Now()
	}
	if err := ticket.Validate(); err != nil {
		return "", false, err
	}
	investigation := domain.Investigation{
		ID: domain.NewInvestigationID(), TicketID: ticket.ID,
		Status: domain.InvestigationPending, PromptVersion: s.config.PromptVersion,
		CreatedAt: s.clock.Now(),
	}
	return s.store.ReceiveTicket(ctx, ticket, investigation)
}

// ReceiveRequesterReply records one connector-delivered reply and schedules a
// new investigation run when it answers an outstanding question. The store
// makes the connector message ID idempotent, so webhook retries are safe.
func (s *Service) ReceiveRequesterReply(ctx context.Context, ticketSource domain.ConnectorName, ticketExternalID string, message domain.CaseMessage) (domain.InvestigationID, bool, error) {
	if ticketSource == "" || ticketExternalID == "" || message.ID == "" || message.ExternalID == "" || message.Author == "" ||
		message.Direction != domain.MessageInbound || len(message.Body) == 0 || len(message.Body) > maxRequesterReplySize {
		return "", false, errors.New("valid requester reply source, ticket ID, message ID, and body are required")
	}
	if message.Source != ticketSource {
		return "", false, errors.New("requester reply source must match ticket source")
	}
	if message.CreatedAt.IsZero() {
		message.CreatedAt = s.clock.Now()
	}
	return s.store.ReceiveRequesterReply(ctx, ticketSource, ticketExternalID, message, s.clock.Now())
}

func (s *Service) ListMessages(ctx context.Context, id domain.InvestigationID) ([]domain.CaseMessage, error) {
	return s.store.ListMessages(ctx, id)
}

// Run performs one investigation attempt. A transient failure leaves the case
// open when the worker holding the job lease can still retry it.
func (s *Service) Run(ctx context.Context, id domain.InvestigationID) (runErr error) {
	existing, err := s.store.GetInvestigation(ctx, id)
	if err != nil {
		return fmt.Errorf("load investigation: %w", err)
	}
	if !runnable(existing) {
		return nil
	}
	defer func() {
		if runErr == nil || ctx.Err() != nil {
			return
		}
		if _, transient := agent.AsTransient(runErr); transient {
			if job, leased := worker.LeaseFromContext(ctx); leased && job.CanRetry() {
				return
			}
		}
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = s.store.FailInvestigation(cleanupCtx, id, runErr.Error(), s.clock.Now())
	}()
	for rerun := 0; rerun < maxReplyReruns; rerun++ {
		if rerun > 0 {
			if existing, err = s.store.GetInvestigation(ctx, id); err != nil {
				return fmt.Errorf("reload investigation: %w", err)
			}
			if !runnable(existing) {
				return nil
			}
		}
		if err = s.runOnce(ctx, id, existing); !errors.Is(err, ErrReplyArrived) {
			return err
		}
	}
	return &agent.TransientError{Err: err}
}

func runnable(item domain.Investigation) bool {
	return item.Status == domain.InvestigationPending || item.Status == domain.InvestigationRunning
}

func (s *Service) runOnce(ctx context.Context, id domain.InvestigationID, existing domain.Investigation) error {
	ticket, err := s.store.GetTicket(ctx, id)
	if err != nil {
		return fmt.Errorf("load ticket: %w", err)
	}
	if existing.Specialist == "" {
		if existing.Specialist, err = s.dispatch(ctx, id, ticket); err != nil {
			return err
		}
	}
	workflow, err := s.workflowContext(ctx, id)
	if err != nil {
		return err
	}
	if workflow != nil && workflow.GroupedWith != nil {
		return s.completeGrouped(ctx, id, ticket, *workflow)
	}
	profile, ok := s.specialists.Get(existing.Specialist)
	if !ok {
		return fmt.Errorf("investigation has unknown specialist %q", existing.Specialist)
	}
	// Start before reading the conversation: a reply stored after this point
	// marks the run stale, so its result is rejected instead of ignoring it.
	if err := s.store.StartInvestigation(ctx, id, s.clock.Now()); err != nil {
		return fmt.Errorf("start investigation: %w", err)
	}
	messages, err := s.conversation(ctx, id)
	if err != nil {
		return err
	}

	activeCollectors := make([]connectors.EvidenceCollector, 0, len(s.collectors))
	available := make(map[domain.CapabilityName]bool)
	for _, collector := range s.collectors {
		if s.specialists.AllowsCollector(profile.Name, collector.Capability()) {
			activeCollectors = append(activeCollectors, collector)
			available[collector.Capability()] = true
		}
	}
	handoffs, warnings, err := s.caseHistory(ctx, id, profile)
	if err != nil {
		return err
	}
	for _, capability := range profile.AllowedCollectors {
		if !available[capability] {
			warnings = append(warnings, fmt.Sprintf("Collector %s is unavailable; its observations could not be refreshed.", capability))
		}
	}
	tools := make([]ToolInvocation, len(activeCollectors))
	for i, collector := range activeCollectors {
		tools[i] = ToolInvocation{Connector: collector.Name(), Capability: collector.Capability()}
	}
	if err := s.store.RecordToolInvocations(ctx, id, tools, s.clock.Now()); err != nil {
		return fmt.Errorf("record tool invocations: %w", err)
	}

	type collectorResult struct {
		evidence []domain.Evidence
		err      error
		duration time.Duration
	}
	results := make([]collectorResult, len(activeCollectors))
	group, groupCtx := errgroup.WithContext(ctx)
	semaphore := make(chan struct{}, s.config.MaxConcurrentCollectors)
	var schedulingErr error
	for i, collector := range activeCollectors {
		select {
		case semaphore <- struct{}{}:
		case <-groupCtx.Done():
			schedulingErr = groupCtx.Err()
		}
		if schedulingErr != nil {
			break
		}
		i, collector := i, collector
		group.Go(func() error {
			defer func() { <-semaphore }()
			started := s.clock.Now()
			callCtx, cancel := context.WithTimeout(groupCtx, s.config.CollectorTimeout)
			defer cancel()
			collectorTicket := ticket
			collectorTicket.Metadata = collectorMetadata(ticket.Metadata, workflow, collector.Capability())
			var evidence []domain.Evidence
			var collectErr error
			if contextual, ok := collector.(contextualCollector); ok {
				evidence, collectErr = contextual.CollectCase(callCtx, collectorTicket, append([]domain.CaseMessage(nil), messages...))
			} else {
				evidence, collectErr = collector.Collect(callCtx, collectorTicket)
			}
			results[i] = collectorResult{evidence: evidence, err: collectErr, duration: s.clock.Now().Sub(started)}
			return nil // Collector errors are evidence gaps, not group cancellation.
		})
	}
	if err := group.Wait(); err != nil {
		return fmt.Errorf("collect evidence: %w", err)
	}
	if schedulingErr != nil {
		return schedulingErr
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	var evidence []domain.Evidence
	var failures []CollectionFailure
	for i, result := range results {
		if result.err != nil {
			failures = append(failures, CollectionFailure{Source: tools[i].Connector, Capability: tools[i].Capability, Error: result.err.Error(), Duration: result.duration})
			warnings = append(warnings, fmt.Sprintf("Collection failed for %s; observations could not be refreshed.", tools[i].Capability))
			continue
		}
		if len(result.evidence) == 0 {
			warnings = append(warnings, fmt.Sprintf("Collector %s returned no observations.", tools[i].Capability))
		}
		for _, item := range result.evidence {
			item.ID = domain.NewEvidenceID()
			item.InvestigationID = id
			item.Source = tools[i].Connector
			item.Capability = tools[i].Capability
			item.Data = append(json.RawMessage(nil), item.Data...)
			if item.ObservedAt.IsZero() {
				item.ObservedAt = s.clock.Now()
			}
			evidence = append(evidence, item)
		}
	}
	if err := s.store.RecordEvidence(ctx, id, evidence, failures, s.clock.Now()); err != nil {
		return fmt.Errorf("record evidence: %w", err)
	}
	prior, err := s.store.ListEvidence(ctx, id, append([]domain.CapabilityName(nil), profile.AllowedCollectors...), maxPromptEvidence)
	if err != nil {
		return fmt.Errorf("reload case evidence: %w", err)
	}
	handoffOptions := make([]agent.IntentCandidate, 0, len(profile.HandoffTargets))
	for _, name := range profile.HandoffTargets {
		target, _ := s.specialists.Get(name)
		handoffOptions = append(handoffOptions, agent.IntentCandidate{Specialist: name, Classification: string(name), Description: boundedString(target.Instructions, 2000)})
	}
	actionContracts := make([]agent.ActionContract, 0, len(profile.AllowedCapabilities))
	for _, name := range profile.AllowedCapabilities {
		definition, _ := s.registry.Get(name)
		if len(definition.ArgumentsSchema) > 0 {
			actionContracts = append(actionContracts, agent.ActionContract{Capability: name, ArgumentsVersion: definition.ArgumentsVersion, ArgumentsSchema: definition.ArgumentsSchema})
		}
	}
	var vendorContext *domain.VendorReviewContext
	if profile.Name == specialists.VendorReview {
		c := s.vendorReviewContext(evidence)
		vendorContext = &c
	}
	constraint := agent.ConstraintForEvidence(evidence)
	handoffTargets := append([]domain.SpecialistName{}, profile.HandoffTargets...)
	if workflow != nil {
		// The workflow, not a specialist, decides who works next.
		handoffTargets, handoffOptions = []domain.SpecialistName{}, nil
		if workflow.Step.NoQuestions {
			constraint = "final_report"
		}
	}
	request, freshEvidence, err := s.boundedCaseRequest(agent.Request{
		InvestigationID: id, Ticket: ticket, Conversation: messages, Warnings: warnings, Handoffs: handoffs,
		Specialist: profile.Name, Instructions: profile.Instructions,
		PermittedActions: append([]domain.CapabilityName{}, profile.AllowedCapabilities...), HandoffTargets: handoffTargets,
		ResponseConstraint: constraint,
		Workflow:           s.workflowPrompt(workflow, profile),
		HandoffOptions:     handoffOptions,
		ActionContracts:    actionContracts,
		VendorReview:       vendorContext,
	}, evidence, prior, profile, s.clock.Now())
	if err != nil {
		return err
	}
	// Freeze policy and citation authority before invoking a provider that can mutate its request.
	var scoringContext domain.VendorReviewContext
	if vendorContext != nil {
		scoringContext = vendorContext.Clone()
	}
	answer, err := s.diagnose(ctx, id, request, answerContext{
		id: id, profile: profile, constraint: constraint, handoffs: workflow == nil,
		scoring: scoringContext, supplied: cloneEvidence(request.Evidence), current: evidence, fresh: freshEvidence,
	})
	if err != nil {
		return err
	}
	if answer.handoff != nil {
		reached, err := s.limitReached(ctx, id, audit.SpecialistHandedOff, s.config.MaxHandoffs)
		if err != nil {
			return err
		}
		if reached {
			return s.escalate(ctx, id, ticket, fmt.Sprintf("The handoff limit of %d was reached.", s.config.MaxHandoffs),
				fmt.Sprintf("%s wanted to hand off to %s: %s", profile.Name, answer.handoff.Specialist, answer.handoff.Reason))
		}
		if err := s.store.Handoff(ctx, id, profile.Name, answer.handoff.Specialist, answer.handoff.Reason, s.clock.Now()); err != nil {
			return fmt.Errorf("handoff investigation: %w", err)
		}
		return nil
	}
	if answer.question != "" {
		reached, err := s.limitReached(ctx, id, audit.RequesterQuestionAsked, s.config.MaxFollowUpQuestions)
		if err != nil {
			return err
		}
		if reached {
			return s.escalate(ctx, id, ticket, fmt.Sprintf("The follow-up question limit of %d was reached.", s.config.MaxFollowUpQuestions),
				"Unanswered question: "+answer.question)
		}
		if err := s.store.WaitForRequester(ctx, id, s.outbound(id, ticket, answer.question), s.config.DeliverRequesterMessages, s.clock.Now()); err != nil {
			return fmt.Errorf("wait for requester: %w", err)
		}
		return nil
	}
	result := answer.result
	evaluations := make([]ActionEvaluation, 0, len(answer.actions))
	for _, action := range answer.actions {
		evaluations = append(evaluations, ActionEvaluation{Action: action, Policy: s.policy.Evaluate(ctx, cloneAction(action))})
	}
	requesterSummary := result.Diagnosis
	if result.WorkPackage != nil {
		requesterSummary = result.WorkPackage.RequesterSummary
		if requesterSummary == "" {
			requesterSummary = "The investigation is complete. Please review the proposed next steps and any outstanding questions with an operator."
		}
	}
	resultMessage := s.outbound(id, ticket, formatResultMessage(requesterSummary, evaluations))
	if err := s.store.CompleteInvestigation(ctx, id, result.Diagnosis, result.WorkPackage, s.model.Name(), s.model.Model(), evaluations, &resultMessage, s.config.DeliverRequesterMessages, s.clock.Now()); err != nil {
		return fmt.Errorf("complete investigation: %w", err)
	}
	return nil
}

// classifyIntent is intentionally an availability-preserving refinement of
// the deterministic dispatcher. A missing, failed, malformed, low-confidence,
// or out-of-policy model answer keeps the ticket with Help Desk. It never
// grants capabilities; the selected profile's allowlists remain in force.
func (s *Service) classifyIntent(ctx context.Context, ticket domain.Ticket, fallback domain.RoutingDecision) (domain.RoutingDecision, error) {
	if err := ctx.Err(); err != nil {
		return domain.RoutingDecision{}, err
	}
	if !s.intent.Enabled {
		return intentFallback(fallback, "intent_disabled", "Intent classification is disabled; Help Desk will clarify the request."), nil
	}
	classifier, ok := s.model.(agent.IntentClassifier)
	if !ok {
		return intentFallback(fallback, "classifier_unavailable", "The model has no intent classifier; Help Desk will clarify the request."), nil
	}
	// Intent routing needs the request's content, not the reporter's identity or
	// internal case identifiers. Copy mutable metadata and candidates before
	// handing them to a provider, which may retain or modify its request.
	request := agent.IntentRequest{
		Ticket: domain.Ticket{Source: ticket.Source, Summary: boundedString(ticket.Summary, 8<<10),
			Description: boundedString(ticket.Description, 16<<10), Metadata: ticket.Metadata.Clone()},
		Candidates: append([]agent.IntentCandidate(nil), s.candidates...),
	}
	input, err := json.Marshal(request)
	if err != nil || len(input) > maxIntentInputBytes {
		return intentFallback(fallback, "intent_input_too_large", "The routing input exceeds the model budget; Help Desk will clarify the request."), nil
	}
	fallback.ModelProvider, fallback.Model = s.model.Name(), s.model.Model()
	modelCtx, cancel := context.WithTimeout(ctx, s.intent.Timeout)
	result, err := classifier.ClassifyIntent(modelCtx, request)
	callErr := modelCtx.Err()
	cancel()
	if err := ctx.Err(); err != nil {
		return domain.RoutingDecision{}, err
	}
	if errors.Is(callErr, context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
		return intentFallback(fallback, "classifier_timeout", "Intent classification timed out; Help Desk will clarify the request."), nil
	}
	if err != nil {
		return intentFallback(fallback, "classifier_failed", "Intent classification failed; Help Desk will clarify the request."), nil
	}
	if math.IsNaN(result.Confidence) || math.IsInf(result.Confidence, 0) || result.Confidence < 0 || result.Confidence > 1 ||
		strings.TrimSpace(result.Reason) == "" || len(result.Reason) > maxActionReasonSize || !utf8.ValidString(result.Reason) {
		return intentFallback(fallback, "invalid_intent", "The model returned an invalid intent decision; Help Desk will clarify the request."), nil
	}
	if _, ok := s.specialists.Get(result.Specialist); !ok || result.Classification != string(result.Specialist) {
		return intentFallback(fallback, "invalid_intent", "The model selected an unknown role or classification; Help Desk will clarify the request."), nil
	}
	decision := domain.RoutingDecision{
		Specialist: result.Specialist, Classification: result.Classification, Source: domain.RoutingSourceModel,
		Reason: result.Reason, Confidence: &result.Confidence, ModelProvider: s.model.Name(), Model: s.model.Model(),
	}
	if err := decision.Validate(); err != nil {
		return intentFallback(fallback, "invalid_intent", "The model returned an invalid intent decision; Help Desk will clarify the request."), nil
	}
	if result.Confidence < s.intent.MinConfidence {
		fallback.Confidence = &result.Confidence
		return intentFallback(fallback, "low_confidence", "The model could not classify the request confidently; Help Desk will clarify the request."), nil
	}
	return decision, nil
}

func intentFallback(decision domain.RoutingDecision, code, reason string) domain.RoutingDecision {
	decision.FallbackCode, decision.Reason = code, reason
	return decision
}

// PreviewRouting evaluates administrator routing rules without invoking a
// model or creating a case. Operators can check Jira mappings before intake.
func (s *Service) PreviewRouting(ctx context.Context, ticket domain.Ticket) (domain.RoutingDecision, error) {
	if err := ctx.Err(); err != nil {
		return domain.RoutingDecision{}, err
	}
	if err := ticket.Validate(); err != nil {
		return domain.RoutingDecision{}, err
	}
	if definition, ok := s.config.Workflows.Match(ticket); ok {
		return workflowRouting(definition), nil
	}
	decision := s.dispatcher.Dispatch(ticket)
	if decision.Source == domain.RoutingSourceFallback {
		if !s.intent.Enabled {
			return intentFallback(decision, "intent_disabled", "No rule matched. Intent classification is disabled; intake will assign Help Desk."), nil
		}
		if _, ok := s.model.(agent.IntentClassifier); !ok {
			return intentFallback(decision, "classifier_unavailable", "No rule matched and the model has no intent classifier; intake will assign Help Desk."), nil
		}
		decision.Reason = "No rule matched. Intake will attempt intent classification before falling back to Help Desk; this preview does not call the model."
	}
	return decision, nil
}

func boundedString(value string, limit int) string {
	if len(value) > limit {
		for limit > 0 && !utf8.RuneStart(value[limit]) {
			limit--
		}
		return value[:limit]
	}
	return value
}

func formatResultMessage(diagnosis string, evaluations []ActionEvaluation) string {
	var body strings.Builder
	body.WriteString("Wardstone investigation complete.\n\nDiagnosis:\n")
	body.WriteString(diagnosis)
	if len(evaluations) == 0 {
		body.WriteString("\n\nNo action is proposed.")
		return body.String()
	}
	body.WriteString("\n\nProposed actions:\n")
	for _, evaluation := range evaluations {
		fmt.Fprintf(&body, "- %s (%s): %s\n", evaluation.Action.Capability, evaluation.Policy.Decision, evaluation.Action.Reason)
	}
	return body.String()
}
