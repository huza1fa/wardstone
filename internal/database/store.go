package database

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/wardstone-project/wardstone/internal/audit"
	"github.com/wardstone-project/wardstone/internal/domain"
	"github.com/wardstone-project/wardstone/internal/investigations"
	"github.com/wardstone-project/wardstone/internal/worker"
)

type Store struct {
	pool *pgxpool.Pool
}

func NewStore(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

func (s *Store) ReceiveTicket(ctx context.Context, ticket domain.Ticket, investigation domain.Investigation) (domain.InvestigationID, bool, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return "", false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	metadata, err := json.Marshal(ticket.Metadata)
	if err != nil {
		return "", false, fmt.Errorf("encode ticket metadata: %w", err)
	}
	command, err := tx.Exec(ctx, `INSERT INTO tickets
		(id, source, external_id, summary, description, reporter_email, metadata, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8) ON CONFLICT (source, external_id) DO NOTHING`,
		ticket.ID, ticket.Source, ticket.ExternalID, ticket.Summary, ticket.Description, ticket.ReporterEmail, metadata, ticket.CreatedAt)
	if err != nil {
		return "", false, fmt.Errorf("insert ticket: %w", err)
	}
	if command.RowsAffected() == 0 {
		var existing domain.InvestigationID
		err := tx.QueryRow(ctx, `SELECT i.id FROM investigations i JOIN tickets t ON t.id = i.ticket_id
			WHERE t.source = $1 AND t.external_id = $2 ORDER BY i.created_at LIMIT 1`, ticket.Source, ticket.ExternalID).Scan(&existing)
		if err != nil {
			return "", false, fmt.Errorf("find duplicate ticket investigation: %w", err)
		}
		return existing, false, tx.Commit(ctx)
	}
	_, err = tx.Exec(ctx, `INSERT INTO investigations
		(id, ticket_id, status, prompt_version, created_at) VALUES ($1, $2, $3, $4, $5)`,
		investigation.ID, investigation.TicketID, investigation.Status, investigation.PromptVersion, investigation.CreatedAt)
	if err != nil {
		return "", false, fmt.Errorf("insert investigation: %w", err)
	}
	if err := appendEvent(ctx, tx, investigation.ID, audit.TicketReceived, audit.ActorConnector, string(ticket.Source), ticket.CreatedAt, map[string]any{
		"ticket_id": ticket.ID, "source": ticket.Source, "external_id": ticket.ExternalID,
	}); err != nil {
		return "", false, err
	}
	_, err = tx.Exec(ctx, `INSERT INTO jobs
		(id, kind, investigation_id, dedupe_key, status, available_at, created_at)
		VALUES ($1, 'investigate', $2, $3, 'PENDING', $4, $4)`,
		domain.NewJobID(), investigation.ID, "investigate:"+string(investigation.ID), investigation.CreatedAt)
	if err != nil {
		return "", false, fmt.Errorf("enqueue investigation: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return "", false, err
	}
	return investigation.ID, true, nil
}

func (s *Store) GetInvestigation(ctx context.Context, id domain.InvestigationID) (domain.Investigation, error) {
	var item domain.Investigation
	err := s.pool.QueryRow(ctx, `SELECT id, ticket_id, status, model_provider, model, prompt_version, specialist,
		routing, diagnosis, work_package, failure, created_at, started_at, completed_at,case_id,COALESCE(parent_id,'') FROM investigations WHERE id = $1`, id).Scan(
		&item.ID, &item.TicketID, &item.Status, &item.ModelProvider, &item.Model, &item.PromptVersion,
		&item.Specialist, &item.Routing, &item.Diagnosis, &item.WorkPackage, &item.Failure, &item.CreatedAt, &item.StartedAt, &item.CompletedAt, &item.CaseID, &item.ParentID)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Investigation{}, investigations.ErrNotFound
	}
	return item, err
}

func (s *Store) Dispatch(ctx context.Context, id domain.InvestigationID, decision domain.RoutingDecision, at time.Time) error {
	if err := decision.Validate(); err != nil {
		return fmt.Errorf("%w: invalid routing decision: %v", investigations.ErrInvalidTransition, err)
	}
	encoded, err := json.Marshal(decision)
	if err != nil {
		return fmt.Errorf("encode routing decision: %w", err)
	}
	return s.transaction(ctx, func(tx pgx.Tx) error {
		var status domain.InvestigationStatus
		var specialist domain.SpecialistName
		var current *domain.RoutingDecision
		err := tx.QueryRow(ctx, `SELECT status, specialist, routing FROM investigations WHERE id = $1 FOR UPDATE`, id).Scan(&status, &specialist, &current)
		if errors.Is(err, pgx.ErrNoRows) {
			return investigations.ErrNotFound
		}
		if err != nil {
			return err
		}
		// Acquiring the case lock can outlive a worker lease. Fence the write
		// after that wait, even when this call is an otherwise idempotent retry.
		if err := requireLease(ctx, tx, id); err != nil {
			return err
		}
		if current != nil {
			if current.Equal(decision) {
				return nil
			}
			return investigations.ErrInvalidTransition
		}
		if status != domain.InvestigationPending || specialist != "" {
			return investigations.ErrInvalidTransition
		}
		if _, err := tx.Exec(ctx, `UPDATE investigations SET specialist = $2, routing = $3 WHERE id = $1`, id, decision.Specialist, encoded); err != nil {
			return err
		}
		return appendEvent(ctx, tx, id, audit.DispatcherRouted, audit.ActorSystem, "dispatcher", at, decision)
	})
}

func (s *Store) GetTicket(ctx context.Context, id domain.InvestigationID) (domain.Ticket, error) {
	var ticket domain.Ticket
	var metadata []byte
	err := s.pool.QueryRow(ctx, `SELECT t.id, t.source, t.external_id, t.summary, t.description,
		t.reporter_email, t.metadata, t.created_at FROM tickets t JOIN investigations i ON i.ticket_id = t.id WHERE i.id = $1`, id).Scan(
		&ticket.ID, &ticket.Source, &ticket.ExternalID, &ticket.Summary, &ticket.Description, &ticket.ReporterEmail, &metadata, &ticket.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Ticket{}, investigations.ErrNotFound
	}
	if err != nil {
		return domain.Ticket{}, err
	}
	if err := json.Unmarshal(metadata, &ticket.Metadata); err != nil {
		return domain.Ticket{}, fmt.Errorf("decode ticket metadata: %w", err)
	}
	return ticket, nil
}

func (s *Store) ListMessages(ctx context.Context, id domain.InvestigationID) ([]domain.CaseMessage, error) {
	rows, err := s.pool.Query(ctx, `SELECT id, investigation_id, source, external_id, direction, author, body, created_at
		FROM case_messages WHERE investigation_id = $1 ORDER BY created_at, id`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var messages []domain.CaseMessage
	for rows.Next() {
		var message domain.CaseMessage
		if err := rows.Scan(&message.ID, &message.InvestigationID, &message.Source, &message.ExternalID,
			&message.Direction, &message.Author, &message.Body, &message.CreatedAt); err != nil {
			return nil, err
		}
		messages = append(messages, message)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if messages == nil {
		if _, err := s.GetInvestigation(ctx, id); err != nil {
			return nil, err
		}
	}
	return messages, nil
}

// ListPriorMessages keeps what the requester could have seen or written during
// earlier attempts. A workflow step's unsent report is not part of that; the
// workflow context carries it separately, limited by evidence scope.
func (s *Store) ListPriorMessages(ctx context.Context, id domain.InvestigationID) ([]domain.CaseMessage, error) {
	rows, err := s.pool.Query(ctx, `SELECT * FROM (
		SELECT m.id,m.investigation_id,m.source,m.external_id,m.direction,m.author,COALESCE(d.reviewed_body,m.body),m.created_at
		FROM investigations own JOIN investigations i ON i.case_id=own.case_id AND i.id<>own.id
		JOIN case_messages m ON m.investigation_id=i.id LEFT JOIN message_deliveries d ON d.message_id=m.id
		WHERE own.id=$1 AND (m.direction='INBOUND' OR d.reviewed_at IS NOT NULL
			OR EXISTS (SELECT 1 FROM case_messages r WHERE r.investigation_id=i.id AND r.direction='INBOUND' AND r.created_at>=m.created_at
				AND (i.completed_at IS NULL OR r.created_at<i.completed_at))
			OR (i.status='COMPLETED' AND NOT EXISTS (SELECT 1 FROM workflow_steps w WHERE w.investigation_id=i.id)))
		ORDER BY m.created_at DESC,m.id DESC LIMIT 64) newest ORDER BY created_at,id`, id)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (domain.CaseMessage, error) {
		var m domain.CaseMessage
		err := row.Scan(&m.ID, &m.InvestigationID, &m.Source, &m.ExternalID, &m.Direction, &m.Author, &m.Body, &m.CreatedAt)
		return m, err
	})
}

func (s *Store) RecordModelRetry(ctx context.Context, id domain.InvestigationID, reason string, at time.Time) error {
	return s.transaction(ctx, func(tx pgx.Tx) error {
		if err := requireLease(ctx, tx, id); err != nil {
			return err
		}
		if err := requireRunning(ctx, tx, id); err != nil {
			return err
		}
		return appendEvent(ctx, tx, id, audit.ModelRetried, audit.ActorSystem, "orchestrator", at, map[string]any{"reason": reason})
	})
}

// ListEvidence filters provenance before applying the bound. Empty provenance is
// deliberately never authorized: legacy rows have no trustworthy capability.
func (s *Store) ListEvidence(ctx context.Context, id domain.InvestigationID, capabilities []domain.CapabilityName, limit int) ([]domain.Evidence, error) {
	if limit < 1 {
		limit = 1
	} else if limit > 128 {
		limit = 128
	}
	allowed := make([]string, 0, len(capabilities))
	for _, capability := range capabilities {
		if capability != "" {
			allowed = append(allowed, string(capability))
		}
	}
	rows, err := s.pool.Query(ctx, `SELECT id, investigation_id, source, capability, kind, summary, data, observed_at
		FROM evidence WHERE investigation_id = $1 AND capability <> '' AND capability = ANY($2::text[])
		ORDER BY observed_at DESC, id DESC LIMIT $3`, id, allowed, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]domain.Evidence, 0)
	for rows.Next() {
		var item domain.Evidence
		if err := rows.Scan(&item.ID, &item.InvestigationID, &item.Source, &item.Capability,
			&item.Kind, &item.Summary, &item.Data, &item.ObservedAt); err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(items) == 0 {
		var exists bool
		if err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM investigations WHERE id = $1)`, id).Scan(&exists); err != nil {
			return nil, err
		}
		if !exists {
			return nil, investigations.ErrNotFound
		}
	}
	return items, nil
}

func (s *Store) StartInvestigation(ctx context.Context, id domain.InvestigationID, at time.Time) error {
	return s.transaction(ctx, func(tx pgx.Tx) error {
		if err := requireLease(ctx, tx, id); err != nil {
			return err
		}
		var promptVersion string
		var specialist domain.SpecialistName
		err := tx.QueryRow(ctx, `UPDATE investigations SET status = 'RUNNING', reply_pending = false, started_at = COALESCE(started_at, $2)
			WHERE id = $1 AND status IN ('PENDING', 'RUNNING') RETURNING prompt_version, specialist`, id, at).Scan(&promptVersion, &specialist)
		if errors.Is(err, pgx.ErrNoRows) {
			return investigations.ErrInvalidTransition
		}
		if err != nil {
			return err
		}
		var starts int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM audit_events WHERE investigation_id = $1 AND event_type = $2`, id, audit.InvestigationStarted).Scan(&starts); err != nil {
			return err
		}
		if starts == 0 {
			if err := appendEvent(ctx, tx, id, audit.InvestigationStarted, audit.ActorSystem, "orchestrator", at, map[string]any{"prompt_version": promptVersion}); err != nil {
				return err
			}
		}
		if specialist != "" {
			return appendEvent(ctx, tx, id, audit.SpecialistStarted, audit.ActorSystem, string(specialist), at, map[string]any{"specialist": specialist})
		}
		return nil
	})
}

func (s *Store) RecordToolInvocations(ctx context.Context, id domain.InvestigationID, tools []investigations.ToolInvocation, at time.Time) error {
	return s.transaction(ctx, func(tx pgx.Tx) error {
		if err := requireLease(ctx, tx, id); err != nil {
			return err
		}
		if err := requireRunning(ctx, tx, id); err != nil {
			return err
		}
		for _, tool := range tools {
			if err := appendEvent(ctx, tx, id, audit.ToolInvoked, audit.ActorSystem, "orchestrator", at, map[string]any{"connector": tool.Connector, "capability": tool.Capability}); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *Store) RecordEvidence(ctx context.Context, id domain.InvestigationID, items []domain.Evidence, failures []investigations.CollectionFailure, at time.Time) error {
	return s.transaction(ctx, func(tx pgx.Tx) error {
		if err := requireLease(ctx, tx, id); err != nil {
			return err
		}
		if err := requireRunning(ctx, tx, id); err != nil {
			return err
		}
		for _, item := range items {
			_, err := tx.Exec(ctx, `INSERT INTO evidence
				(id, investigation_id, source, capability, kind, summary, data, observed_at) VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
				item.ID, id, item.Source, item.Capability, item.Kind, item.Summary, item.Data, item.ObservedAt)
			if err != nil {
				return fmt.Errorf("insert evidence: %w", err)
			}
			if err := appendEvent(ctx, tx, id, audit.EvidenceCollected, audit.ActorConnector, string(item.Source), at, audit.EvidenceData(item)); err != nil {
				return err
			}
		}
		for _, failure := range failures {
			if err := appendEvent(ctx, tx, id, audit.EvidenceCollectionFailed, audit.ActorConnector, string(failure.Source), at, map[string]any{
				"capability": failure.Capability, "error": failure.Error, "duration_ms": failure.Duration.Milliseconds(),
			}); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *Store) CompleteInvestigation(ctx context.Context, id domain.InvestigationID, diagnosis string, report *domain.WorkPackage, provider domain.ModelProviderName, model string, evaluations []investigations.ActionEvaluation, resultMessage *domain.CaseMessage, deliver bool, at time.Time) error {
	var encodedReport []byte
	if report != nil {
		if err := report.ValidateStructure(); err != nil {
			return fmt.Errorf("invalid work package: %w", err)
		}
		var err error
		encodedReport, err = json.Marshal(report)
		if err != nil {
			return fmt.Errorf("encode work package: %w", err)
		}
	}
	return s.transaction(ctx, func(tx pgx.Tx) error {
		if err := requireLease(ctx, tx, id); err != nil {
			return err
		}
		if err := rejectStaleResult(ctx, tx, id); err != nil {
			return err
		}
		command, err := tx.Exec(ctx, `UPDATE investigations SET diagnosis = $2, model_provider = $3,
			model = $4, status = 'COMPLETED', completed_at = $5, work_package = $6
			WHERE id = $1 AND status = 'RUNNING'`, id, diagnosis, provider, model, at, encodedReport)
		if err != nil {
			return err
		}
		if command.RowsAffected() != 1 {
			return investigations.ErrInvalidTransition
		}
		if data := audit.VendorRiskData(report); data != nil {
			if err := appendEvent(ctx, tx, id, audit.VendorRiskScored, audit.ActorSystem, "vendor-risk", at, data); err != nil {
				return err
			}
		}
		if err := appendEvent(ctx, tx, id, audit.DiagnosisGenerated, investigations.ReportActor(provider), string(provider), at, map[string]any{"model": model}); err != nil {
			return err
		}
		for _, evaluation := range evaluations {
			evidenceIDs, err := json.Marshal(evaluation.Action.EvidenceIDs)
			if err != nil {
				return err
			}
			_, err = tx.Exec(ctx, `INSERT INTO proposed_actions
				(id, investigation_id, capability, arguments, reason, evidence_ids, action_digest,
				 policy_decision, policy_reason, created_at) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`,
				evaluation.Action.ID, id, evaluation.Action.Capability, evaluation.Action.Arguments,
				evaluation.Action.Reason, evidenceIDs, evaluation.Action.Digest, evaluation.Policy.Decision,
				evaluation.Policy.Reason, evaluation.Action.CreatedAt)
			if err != nil {
				return fmt.Errorf("insert proposed action: %w", err)
			}
			if err := appendEvent(ctx, tx, id, audit.ActionProposed, audit.ActorModel, string(provider), at, map[string]any{
				"action_id": evaluation.Action.ID, "capability": evaluation.Action.Capability,
				"arguments": evaluation.Action.Arguments, "reason": evaluation.Action.Reason,
				"digest": evaluation.Action.Digest, "evidence_ids": evaluation.Action.EvidenceIDs,
			}); err != nil {
				return err
			}
			if err := appendEvent(ctx, tx, id, audit.PolicyEvaluated, audit.ActorSystem, "policy", at, map[string]any{
				"action_id": evaluation.Action.ID, "decision": evaluation.Policy.Decision, "reason": evaluation.Policy.Reason,
			}); err != nil {
				return err
			}
		}
		if resultMessage != nil {
			if err := insertOutboundMessage(ctx, tx, id, *resultMessage, deliver, at); err != nil {
				return err
			}
		}
		var specialist domain.SpecialistName
		if err := tx.QueryRow(ctx, `SELECT specialist FROM investigations WHERE id = $1`, id).Scan(&specialist); err != nil {
			return err
		}
		if specialist != "" {
			if err := appendEvent(ctx, tx, id, audit.SpecialistCompleted, audit.ActorSystem, string(specialist), at, map[string]any{"specialist": specialist}); err != nil {
				return err
			}
		}
		if err := appendEvent(ctx, tx, id, audit.InvestigationCompleted, audit.ActorSystem, "orchestrator", at, map[string]any{"actions_proposed": len(evaluations)}); err != nil {
			return err
		}
		return completeWorkflowStep(ctx, tx, id, report, at)
	})
}

func (s *Store) Handoff(ctx context.Context, id domain.InvestigationID, from, to domain.SpecialistName, reason string, at time.Time) error {
	if from == "" || to == "" || from == to || reason == "" {
		return investigations.ErrInvalidTransition
	}
	return s.transaction(ctx, func(tx pgx.Tx) error {
		if err := requireLease(ctx, tx, id); err != nil {
			return err
		}
		command, err := tx.Exec(ctx, `UPDATE investigations SET status = 'PENDING', specialist = $3
			WHERE id = $1 AND status = 'RUNNING' AND specialist = $2`, id, from, to)
		if err != nil {
			return err
		}
		if command.RowsAffected() != 1 {
			return investigations.ErrInvalidTransition
		}
		if err := appendEvent(ctx, tx, id, audit.SpecialistHandedOff, audit.ActorModel, string(from), at, map[string]any{
			"from": from, "to": to, "reason": reason,
		}); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO jobs
			(id, kind, investigation_id, dedupe_key, status, available_at, created_at)
			VALUES ($1, 'investigate', $2, $3, 'PENDING', $4, $4)`,
			domain.NewJobID(), id, "handoff:"+string(domain.NewJobID()), at)
		if err != nil {
			return fmt.Errorf("enqueue specialist handoff: %w", err)
		}
		return nil
	})
}

func (s *Store) WaitForRequester(ctx context.Context, id domain.InvestigationID, message domain.CaseMessage, deliver bool, at time.Time) error {
	return s.transaction(ctx, func(tx pgx.Tx) error {
		if err := requireLease(ctx, tx, id); err != nil {
			return err
		}
		if err := requireRunning(ctx, tx, id); err != nil {
			return err
		}
		if err := rejectStaleResult(ctx, tx, id); err != nil {
			return err
		}
		if err := insertOutboundMessage(ctx, tx, id, message, deliver, at); err != nil {
			return err
		}
		command, err := tx.Exec(ctx, `UPDATE investigations SET status = 'WAITING_ON_REQUESTER' WHERE id = $1 AND status = 'RUNNING'`, id)
		if err != nil {
			return err
		}
		if command.RowsAffected() != 1 {
			return investigations.ErrInvalidTransition
		}
		return appendEvent(ctx, tx, id, audit.RequesterQuestionAsked, audit.ActorModel, "wardstone", at, map[string]any{"message_id": message.ID})
	})
}

func insertOutboundMessage(ctx context.Context, tx pgx.Tx, investigationID domain.InvestigationID, message domain.CaseMessage, deliver bool, at time.Time) error {
	if message.ID == "" || message.ExternalID == "" || message.Direction != domain.MessageOutbound || message.Body == "" {
		return investigations.ErrInvalidTransition
	}
	message.InvestigationID = investigationID
	_, err := tx.Exec(ctx, `INSERT INTO case_messages
		(id, investigation_id, source, external_id, direction, author, body, created_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8)`,
		message.ID, message.InvestigationID, message.Source, message.ExternalID, message.Direction,
		message.Author, message.Body, message.CreatedAt)
	if err != nil {
		return fmt.Errorf("insert outbound requester message: %w", err)
	}
	if !deliver {
		return nil
	}
	_, err = tx.Exec(ctx, `INSERT INTO message_deliveries
		(id, message_id, status, available_at, created_at)
		VALUES ($1, $2, 'PENDING', $3, $3)`, domain.NewDeliveryID(), message.ID, at)
	if err != nil {
		return fmt.Errorf("enqueue requester message: %w", err)
	}
	return nil
}

// rejectStaleResult runs under the case lock that also serializes replies.
func rejectStaleResult(ctx context.Context, tx pgx.Tx, id domain.InvestigationID) error {
	var pending bool
	if err := tx.QueryRow(ctx, `SELECT reply_pending FROM investigations WHERE id=$1 FOR UPDATE`, id).Scan(&pending); err != nil {
		return err
	}
	if pending {
		return investigations.ErrReplyArrived
	}
	return nil
}

// ReceiveRequesterReply stores every reply from the requester, whatever the
// case is doing. A waiting case resumes, a running one repeats with the new
// message, a finished one gets a linked follow-up, and a failed or cancelled
// one keeps the reply for the operator's retry.
func (s *Store) ReceiveRequesterReply(ctx context.Context, source domain.ConnectorName, ticketExternalID string, message domain.CaseMessage, at time.Time) (id domain.InvestigationID, created bool, err error) {
	err = s.transaction(ctx, func(tx pgx.Tx) error {
		var ticket domain.TicketID
		var reporter string
		err := tx.QueryRow(ctx, `SELECT id,reporter_email FROM tickets WHERE source=$1 AND external_id=$2`, source, ticketExternalID).Scan(&ticket, &reporter)
		if errors.Is(err, pgx.ErrNoRows) {
			return investigations.ErrNotFound
		}
		if err != nil {
			return err
		}
		current, err := lockNewestAttempt(ctx, tx, ticket)
		if err != nil {
			return err
		}
		err = tx.QueryRow(ctx, `SELECT investigation_id FROM case_messages WHERE source=$1 AND external_id=$2`, source, message.ExternalID).Scan(&id)
		if err == nil || !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if !strings.EqualFold(message.Author, reporter) {
			return investigations.ErrUnauthorizedReply
		}
		// Collectors compare this address exactly, so keep the ticket's spelling.
		message.Author = reporter
		id, created = current.id, true
		followUp := false
		if current.status == domain.InvestigationCompleted {
			// An open workflow decides what runs next. The reply waits in the case
			// and reaches the next investigate step.
			run, err := lockOpenRun(ctx, tx, ticket)
			if err != nil {
				return err
			}
			followUp = run == nil
		}
		if followUp {
			var count int
			if err := tx.QueryRow(ctx, `SELECT count(*) FROM investigations WHERE case_id=$1`, current.root).Scan(&count); err != nil {
				return err
			}
			if count >= maxCaseAttempts {
				return investigations.ErrReplyLimit
			}
			if id, err = createAttempt(ctx, tx, current, current.specialist, current.routing, at); err != nil {
				return err
			}
			data := map[string]any{"parent_id": current.id, "investigation_id": id, "case_id": current.root}
			if err := appendEvent(ctx, tx, current.id, audit.CaseFollowUpCreated, audit.ActorConnector, string(source), at, data); err != nil {
				return err
			}
			if err := appendEvent(ctx, tx, id, audit.CaseAttemptCreated, audit.ActorConnector, string(source), at, data); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `INSERT INTO case_messages
			(id, investigation_id, source, external_id, direction, author, body, created_at)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8)`,
			message.ID, id, message.Source, message.ExternalID, message.Direction,
			message.Author, message.Body, message.CreatedAt); err != nil {
			return fmt.Errorf("insert requester reply: %w", err)
		}
		if err := appendEvent(ctx, tx, id, audit.RequesterReplyReceived, audit.ActorConnector, string(source), at, map[string]any{"message_id": message.ID}); err != nil {
			return err
		}
		switch current.status {
		case domain.InvestigationRunning:
			_, err := tx.Exec(ctx, `UPDATE investigations SET reply_pending=true WHERE id=$1`, id)
			return err
		case domain.InvestigationWaiting:
			if _, err := tx.Exec(ctx, `UPDATE investigations SET status='PENDING' WHERE id=$1`, id); err != nil {
				return err
			}
			if err := appendEvent(ctx, tx, id, audit.InvestigationResumed, audit.ActorSystem, "orchestrator", at, map[string]any{"message_id": message.ID}); err != nil {
				return err
			}
			return enqueueCase(ctx, tx, id, "resume:"+string(id)+":"+message.ExternalID, at)
		}
		return nil
	})
	if err != nil {
		return "", false, err
	}
	return id, created, nil
}

func (s *Store) FailInvestigation(ctx context.Context, id domain.InvestigationID, failure string, at time.Time) error {
	return s.transaction(ctx, func(tx pgx.Tx) error {
		if err := requireLease(ctx, tx, id); err != nil {
			return err
		}
		command, err := tx.Exec(ctx, `UPDATE investigations SET status = 'FAILED', failure = $2, completed_at = $3
			WHERE id = $1 AND status IN ('PENDING', 'RUNNING')`, id, failure, at)
		if err != nil || command.RowsAffected() == 0 {
			return err
		}
		return appendEvent(ctx, tx, id, audit.InvestigationFailed, audit.ActorSystem, "orchestrator", at, map[string]any{"error": failure})
	})
}

func (s *Store) Timeline(ctx context.Context, id domain.InvestigationID) ([]audit.Event, error) {
	rows, err := s.pool.Query(ctx, `SELECT id, investigation_id, sequence, event_type, actor_type,
		actor_id, occurred_at, data FROM audit_events WHERE investigation_id = $1 ORDER BY sequence`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var events []audit.Event
	for rows.Next() {
		var event audit.Event
		if err := rows.Scan(&event.ID, &event.InvestigationID, &event.Sequence, &event.Type, &event.ActorType,
			&event.ActorID, &event.OccurredAt, &event.Data); err != nil {
			return nil, err
		}
		events = append(events, event)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(events) == 0 {
		if _, err := s.GetInvestigation(ctx, id); err != nil {
			return nil, err
		}
	}
	return events, nil
}

func (s *Store) Claim(ctx context.Context, owner string, lease time.Duration) (worker.Job, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return worker.Job{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := recoverExhaustedCases(ctx, tx); err != nil {
		return worker.Job{}, err
	}
	var job worker.Job
	err = tx.QueryRow(ctx, `SELECT j.id,j.kind,j.investigation_id,j.attempt FROM jobs j
 JOIN investigations i ON i.id=j.investigation_id
 WHERE j.available_at<=clock_timestamp() AND j.attempt<3 AND (j.status='PENDING' OR (j.status='RUNNING' AND j.lease_expires_at<clock_timestamp()))
 ORDER BY j.available_at,j.created_at LIMIT 1 FOR UPDATE OF i SKIP LOCKED`).Scan(&job.ID, &job.Kind, &job.InvestigationID, &job.Attempt)
	if err == nil {
		// The join can have been read before a competing claimant committed. Reload
		// under the case lock, which also serializes lease takeover with all writes.
		err = tx.QueryRow(ctx, `SELECT id,kind,investigation_id,attempt FROM jobs WHERE id=$1
   AND attempt<3 AND (status='PENDING' OR(status='RUNNING' AND lease_expires_at<clock_timestamp())) FOR UPDATE`, job.ID).Scan(&job.ID, &job.Kind, &job.InvestigationID, &job.Attempt)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		if err := tx.Commit(ctx); err != nil {
			return worker.Job{}, err
		}
		return worker.Job{}, worker.ErrNoJob
	}
	if err != nil {
		return worker.Job{}, err
	}

	job.Attempt++
	job.LeaseOwner = owner
	_, err = tx.Exec(ctx, `UPDATE jobs SET status = 'RUNNING', attempt = $2, lease_owner = $3,
		lease_expires_at = clock_timestamp() + $4::interval WHERE id = $1`, job.ID, job.Attempt, owner, lease.String())
	if err != nil {
		return worker.Job{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return worker.Job{}, err
	}
	return job, nil
}

func (s *Store) Renew(ctx context.Context, job worker.Job, lease time.Duration) error {
	command, err := s.pool.Exec(ctx, `UPDATE jobs SET lease_expires_at = now() + $4::interval
		WHERE id = $1 AND status = 'RUNNING' AND lease_owner = $2 AND attempt = $3 AND lease_expires_at > now()`,
		job.ID, job.LeaseOwner, job.Attempt, lease.String())
	if err != nil {
		return err
	}
	if command.RowsAffected() != 1 {
		return worker.ErrLeaseLost
	}
	return nil
}

func (s *Store) Complete(ctx context.Context, job worker.Job) error {
	command, err := s.pool.Exec(ctx, `UPDATE jobs SET status = 'COMPLETED', completed_at = now(),
		lease_owner = NULL, lease_expires_at = NULL
		WHERE id = $1 AND status = 'RUNNING' AND lease_owner = $2 AND attempt = $3
		AND lease_expires_at > now()`, job.ID, job.LeaseOwner, job.Attempt)
	if err != nil {
		return err
	}
	if command.RowsAffected() != 1 {
		return worker.ErrLeaseLost
	}
	return nil
}

func (s *Store) Fail(ctx context.Context, job worker.Job, failure string) error {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	command, err := s.pool.Exec(cleanupCtx, `UPDATE jobs SET status = 'DEAD', last_error = $4,
		completed_at = now(), lease_owner = NULL, lease_expires_at = NULL
		WHERE id = $1 AND status = 'RUNNING' AND lease_owner = $2 AND attempt = $3
		AND lease_expires_at > now()`, job.ID, job.LeaseOwner, job.Attempt, failure)
	if err != nil {
		return err
	}
	if command.RowsAffected() != 1 {
		return worker.ErrLeaseLost
	}
	return nil
}

// Retry releases a job after a transient failure. The claim that failed still
// counts, so the shared attempt limit bounds retries and crashes together.
func (s *Store) Retry(ctx context.Context, job worker.Job, failure string, delay time.Duration) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	return s.transaction(ctx, func(tx pgx.Tx) error {
		if err := requireLease(worker.WithLease(ctx, job), tx, job.InvestigationID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE jobs SET status='PENDING',available_at=clock_timestamp()+$2::interval,last_error=$3,
			lease_owner=NULL,lease_expires_at=NULL WHERE id=$1`, job.ID, delay.String(), failure); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE investigations SET status='PENDING' WHERE id=$1 AND status='RUNNING'`, job.InvestigationID); err != nil {
			return err
		}
		return appendEvent(ctx, tx, job.InvestigationID, audit.InvestigationRetryScheduled, audit.ActorSystem, "worker", time.Now().UTC(),
			map[string]any{"attempt": job.Attempt, "delay_seconds": int(delay.Seconds()), "error": failure})
	})
}

func requireLease(ctx context.Context, tx pgx.Tx, investigationID domain.InvestigationID) error {
	job, ok := worker.LeaseFromContext(ctx)
	if !ok {
		return nil
	}
	// Take the case lock before validating the lease. Claim uses the same lock,
	// so a stale worker that waited for a transaction cannot write after takeover.
	if _, err := tx.Exec(ctx, `SELECT id FROM investigations WHERE id=$1 FOR UPDATE`, investigationID); err != nil {
		return err
	}
	var valid bool
	err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM jobs WHERE id = $1 AND investigation_id = $2
		AND status = 'RUNNING' AND lease_owner = $3 AND attempt = $4 AND lease_expires_at > clock_timestamp())`,
		job.ID, investigationID, job.LeaseOwner, job.Attempt).Scan(&valid)
	if err != nil {
		return err
	}
	if !valid {
		return worker.ErrLeaseLost
	}
	return nil
}

func requireRunning(ctx context.Context, tx pgx.Tx, id domain.InvestigationID) error {
	var status domain.InvestigationStatus
	if err := tx.QueryRow(ctx, `SELECT status FROM investigations WHERE id = $1 FOR UPDATE`, id).Scan(&status); err != nil {
		return err
	}
	if status != domain.InvestigationRunning {
		return investigations.ErrInvalidTransition
	}
	return nil
}

func (s *Store) transaction(ctx context.Context, fn func(pgx.Tx) error) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func appendEvent(ctx context.Context, tx pgx.Tx, id domain.InvestigationID, eventType audit.EventType, actorType audit.ActorType, actorID string, at time.Time, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	var sequence int64
	if err := tx.QueryRow(ctx, `UPDATE investigations SET audit_sequence = audit_sequence + 1
		WHERE id = $1 RETURNING audit_sequence`, id).Scan(&sequence); err != nil {
		return fmt.Errorf("allocate audit sequence: %w", err)
	}
	_, err = tx.Exec(ctx, `INSERT INTO audit_events
		(investigation_id, sequence, event_type, actor_type, actor_id, occurred_at, data)
		VALUES ($1, $2, $3, $4, $5, $6, $7)`, id, sequence, eventType, actorType, actorID, at, data)
	if err != nil {
		return fmt.Errorf("append audit event: %w", err)
	}
	return nil
}
