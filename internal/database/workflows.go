package database

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/wardstone-project/wardstone/internal/agent"
	"github.com/wardstone-project/wardstone/internal/audit"
	"github.com/wardstone-project/wardstone/internal/cases"
	"github.com/wardstone-project/wardstone/internal/domain"
	"github.com/wardstone-project/wardstone/internal/investigations"
	"github.com/wardstone-project/wardstone/internal/workflows"
)

const maxCaseAttempts = 100

// Lock order: the newest investigation attempt, then its workflow run. A run
// never locks another ticket's investigation, so grouped tickets cannot
// deadlock with the run they join.

// attempt is the newest investigation of one case.
type attempt struct {
	id, root   domain.InvestigationID
	ticket     domain.TicketID
	status     domain.InvestigationStatus
	specialist domain.SpecialistName
	routing    *domain.RoutingDecision
	prompt     string
}

// lockNewestAttempt locks the end of a case's attempt chain. Another
// transaction may extend the chain while this one waits, so it checks again.
func lockNewestAttempt(ctx context.Context, tx pgx.Tx, ticket domain.TicketID) (attempt, error) {
	for range 10 {
		var item attempt
		err := tx.QueryRow(ctx, `SELECT id FROM investigations i WHERE ticket_id=$1
			AND NOT EXISTS (SELECT 1 FROM investigations c WHERE c.parent_id=i.id)`, ticket).Scan(&item.id)
		if errors.Is(err, pgx.ErrNoRows) {
			return item, investigations.ErrNotFound
		}
		if err != nil {
			return item, err
		}
		if err := tx.QueryRow(ctx, `SELECT case_id,ticket_id,status,specialist,routing,prompt_version FROM investigations WHERE id=$1 FOR UPDATE`, item.id).Scan(
			&item.root, &item.ticket, &item.status, &item.specialist, &item.routing, &item.prompt); err != nil {
			return item, err
		}
		var extended bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM investigations WHERE parent_id=$1)`, item.id).Scan(&extended); err != nil {
			return item, err
		}
		if !extended {
			return item, nil
		}
	}
	return attempt{}, errors.New("case attempts changed repeatedly; try again")
}

// createAttempt extends a locked case with an already routed attempt.
func createAttempt(ctx context.Context, tx pgx.Tx, parent attempt, specialist domain.SpecialistName, routing *domain.RoutingDecision, at time.Time) (domain.InvestigationID, error) {
	encoded, err := json.Marshal(routing)
	if err != nil {
		return "", err
	}
	if routing == nil {
		encoded = nil
	}
	id := domain.NewInvestigationID()
	if _, err := tx.Exec(ctx, `INSERT INTO investigations(id,ticket_id,case_id,parent_id,status,prompt_version,specialist,routing,created_at)
		VALUES($1,$2,$3,$4,'PENDING',$5,$6,$7,$8)`, id, parent.ticket, parent.root, parent.id, parent.prompt, specialist, encoded, at); err != nil {
		return "", fmt.Errorf("create case attempt: %w", err)
	}
	return id, enqueueCase(ctx, tx, id, "investigate:"+string(id), at)
}

func (s *Store) DispatchWorkflow(ctx context.Context, id domain.InvestigationID, definition workflows.Definition, groupKey string, decision domain.RoutingDecision, at time.Time) error {
	if len(definition.Steps) == 0 || definition.Steps[0].Type != workflows.StepInvestigate {
		return investigations.ErrInvalidTransition
	}
	if err := decision.Validate(); err != nil {
		return fmt.Errorf("%w: invalid routing decision: %v", investigations.ErrInvalidTransition, err)
	}
	routing, err := json.Marshal(decision)
	if err != nil {
		return err
	}
	snapshot, err := json.Marshal(definition)
	if err != nil {
		return err
	}
	return s.transaction(ctx, func(tx pgx.Tx) error {
		var item attempt
		err := tx.QueryRow(ctx, `SELECT id,case_id,ticket_id,status,specialist,routing FROM investigations WHERE id=$1 FOR UPDATE`, id).Scan(
			&item.id, &item.root, &item.ticket, &item.status, &item.specialist, &item.routing)
		if errors.Is(err, pgx.ErrNoRows) {
			return investigations.ErrNotFound
		}
		if err != nil {
			return err
		}
		if err := requireLease(ctx, tx, id); err != nil {
			return err
		}
		if item.status != domain.InvestigationPending || item.specialist != "" || item.routing != nil {
			return investigations.ErrInvalidTransition
		}
		if _, err := tx.Exec(ctx, `UPDATE investigations SET specialist=$2,routing=$3 WHERE id=$1`, id, decision.Specialist, routing); err != nil {
			return err
		}
		if err := appendEvent(ctx, tx, id, audit.DispatcherRouted, audit.ActorSystem, "dispatcher", at, decision); err != nil {
			return err
		}
		run := domain.NewWorkflowRunID()
		command, err := tx.Exec(ctx, `INSERT INTO workflow_runs(id,case_id,ticket_id,workflow,definition,group_key,status,created_at)
			VALUES($1,$2,$3,$4,$5,$6,'RUNNING',$7) ON CONFLICT DO NOTHING`, run, item.root, item.ticket, definition.Name, snapshot, groupKey, at)
		if err != nil {
			return fmt.Errorf("start workflow run: %w", err)
		}
		if command.RowsAffected() == 0 {
			return joinRun(ctx, tx, id, definition.Name, groupKey, at)
		}
		for position, step := range definition.Steps {
			if _, err := tx.Exec(ctx, `INSERT INTO workflow_steps(run_id,position,step_id,status) VALUES($1,$2,$3,'PENDING')`, run, position, step.ID); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE workflow_steps SET status='ACTIVE',investigation_id=$2,started_at=$3 WHERE run_id=$1 AND position=0`, run, id, at); err != nil {
			return err
		}
		if err := appendEvent(ctx, tx, id, audit.WorkflowStarted, audit.ActorSystem, "workflow", at, map[string]any{"run_id": run, "workflow": definition.Name}); err != nil {
			return err
		}
		return appendEvent(ctx, tx, id, audit.WorkflowStepStarted, audit.ActorSystem, "workflow", at, stepEvent(run, definition.Name, definition.Steps[0]))
	})
}

func joinRun(ctx context.Context, tx pgx.Tx, id domain.InvestigationID, workflow, groupKey string, at time.Time) error {
	var run domain.WorkflowRunID
	err := tx.QueryRow(ctx, `SELECT id FROM workflow_runs WHERE status='RUNNING' AND workflow=$1 AND group_key=$2 AND group_key<>'' FOR SHARE`, workflow, groupKey).Scan(&run)
	if errors.Is(err, pgx.ErrNoRows) {
		// The conflicting run finished in between. A later try starts a new one.
		return &agent.TransientError{Err: errors.New("workflow run changed while this ticket was joining it")}
	}
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO workflow_members(investigation_id,run_id,joined_at) VALUES($1,$2,$3)`, id, run, at); err != nil {
		return err
	}
	return appendEvent(ctx, tx, id, audit.WorkflowJoined, audit.ActorSystem, "workflow", at, map[string]any{"run_id": run, "workflow": workflow})
}

func stepEvent(run domain.WorkflowRunID, workflow string, step workflows.Step) map[string]any {
	return map[string]any{"run_id": run, "workflow": workflow, "step": step.ID, "type": step.Type}
}

// openRun is a locked run together with its current step.
type openRun struct {
	id            domain.WorkflowRunID
	definition    workflows.Definition
	position      int
	status        workflows.StepStatus
	investigation domain.InvestigationID
	note          string
}

func (r openRun) step() workflows.Step { return r.definition.Steps[r.position] }

// lockOpenRun requires the case's newest attempt to be locked already. It
// returns nil when the ticket has no open run.
func lockOpenRun(ctx context.Context, tx pgx.Tx, ticket domain.TicketID) (*openRun, error) {
	var run openRun
	err := tx.QueryRow(ctx, `SELECT id,definition FROM workflow_runs WHERE ticket_id=$1 AND status='RUNNING' FOR UPDATE`, ticket).Scan(&run.id, &run.definition)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err := tx.QueryRow(ctx, `SELECT position,status,COALESCE(investigation_id,''),note FROM workflow_steps
		WHERE run_id=$1 AND status IN('ACTIVE','NEEDS_DECISION')`, run.id).Scan(&run.position, &run.status, &run.investigation, &run.note); err != nil {
		return nil, fmt.Errorf("load current workflow step: %w", err)
	}
	if run.position >= len(run.definition.Steps) {
		return nil, errors.New("workflow step is outside its definition")
	}
	return &run, nil
}

// stepResult says how the current step ended and who vouches for it.
type stepResult struct {
	actorType audit.ActorType
	actor     string
	outcome   string
	proof     workflows.Proof
	note      string
}

func (r stepResult) event(run *openRun) map[string]any {
	data := stepEvent(run.id, run.definition.Name, run.step())
	data["outcome"], data["proof"], data["note"] = r.outcome, r.proof, r.note
	return data
}

// completeWorkflowStep runs inside the transaction that completed an attempt.
func completeWorkflowStep(ctx context.Context, tx pgx.Tx, id domain.InvestigationID, report *domain.WorkPackage, at time.Time) error {
	var item attempt
	if err := tx.QueryRow(ctx, `SELECT id,case_id,ticket_id,prompt_version FROM investigations WHERE id=$1`, id).Scan(&item.id, &item.root, &item.ticket, &item.prompt); err != nil {
		return err
	}
	run, err := lockOpenRun(ctx, tx, item.ticket)
	if err != nil || run == nil || run.investigation != id || run.status != workflows.StepActive {
		return err
	}
	result := stepResult{actorType: audit.ActorSystem, actor: "workflow", outcome: workflows.OutcomeDone, proof: workflows.ProofWardstone}
	// An approval step already puts an escalated report in front of a person.
	next := run.position + 1
	approvalNext := next < len(run.definition.Steps) && run.definition.Steps[next].Type == workflows.StepApproval
	if report != nil && report.EscalationReason != "" && !approvalNext {
		result.outcome, result.note = "escalated", report.EscalationReason
		return holdStep(ctx, tx, item, run, result, at)
	}
	return finishStep(ctx, tx, item, run, result, at)
}

// holdStep keeps the run on its current step until an operator decides.
func holdStep(ctx context.Context, tx pgx.Tx, item attempt, run *openRun, result stepResult, at time.Time) error {
	if _, err := tx.Exec(ctx, `UPDATE workflow_steps SET status='NEEDS_DECISION',actor=$3,proof=$4,outcome=$5,note=$6 WHERE run_id=$1 AND position=$2`,
		run.id, run.position, result.actor, result.proof, result.outcome, result.note); err != nil {
		return err
	}
	return appendEvent(ctx, tx, item.id, audit.WorkflowDecisionNeeded, result.actorType, result.actor, at, result.event(run))
}

// finishStep completes the current step and starts whatever comes next.
func finishStep(ctx context.Context, tx pgx.Tx, item attempt, run *openRun, result stepResult, at time.Time) error {
	for {
		if _, err := tx.Exec(ctx, `UPDATE workflow_steps SET status='COMPLETED',completed_at=$3,actor=$4,proof=$5,outcome=$6,note=$7 WHERE run_id=$1 AND position=$2`,
			run.id, run.position, at, result.actor, result.proof, result.outcome, result.note); err != nil {
			return err
		}
		if err := appendEvent(ctx, tx, item.id, audit.WorkflowStepFinished, result.actorType, result.actor, at, result.event(run)); err != nil {
			return err
		}
		run.position++
		if run.position == len(run.definition.Steps) {
			return closeRun(ctx, tx, item, run, workflows.RunCompleted, stepResult{actorType: audit.ActorSystem, actor: "workflow"}, at)
		}
		step := run.step()
		var attemptID *domain.InvestigationID
		var due *time.Time
		if step.Due > 0 {
			value := at.Add(step.Due)
			due = &value
		}
		owner := item.id
		if step.Type == workflows.StepInvestigate {
			routing := workflows.Routing(run.definition, step)
			id, err := createAttempt(ctx, tx, item, step.Specialist, &routing, at)
			if err != nil {
				return err
			}
			if err := appendEvent(ctx, tx, id, audit.CaseAttemptCreated, audit.ActorSystem, "workflow", at, map[string]any{"parent_id": item.id, "case_id": item.root, "run_id": run.id}); err != nil {
				return err
			}
			if err := appendEvent(ctx, tx, id, audit.DispatcherRouted, audit.ActorSystem, "workflow", at, routing); err != nil {
				return err
			}
			attemptID, owner = &id, id
		}
		if _, err := tx.Exec(ctx, `UPDATE workflow_steps SET status='ACTIVE',started_at=$3,due_at=$4,investigation_id=$5 WHERE run_id=$1 AND position=$2`,
			run.id, run.position, at, due, attemptID); err != nil {
			return err
		}
		if err := appendEvent(ctx, tx, owner, audit.WorkflowStepStarted, audit.ActorSystem, "workflow", at, stepEvent(run.id, run.definition.Name, step)); err != nil {
			return err
		}
		if step.Type != workflows.StepNotify {
			return nil
		}
		if err := draftNotice(ctx, tx, item, step.Message, at); err != nil {
			return err
		}
		result = stepResult{actorType: audit.ActorSystem, actor: "workflow", outcome: "drafted", proof: workflows.ProofWardstone}
	}
}

// draftNotice adds an administrator-written message. It is only a draft: the
// ordinary operator review decides whether it is ever sent.
func draftNotice(ctx context.Context, tx pgx.Tx, item attempt, body string, at time.Time) error {
	var source domain.ConnectorName
	if err := tx.QueryRow(ctx, `SELECT source FROM tickets WHERE id=$1`, item.ticket).Scan(&source); err != nil {
		return err
	}
	// Only the newest message can be reviewed. Order this one after everything
	// already stored, including the report written in the same transaction.
	var created time.Time
	if err := tx.QueryRow(ctx, `SELECT GREATEST($2::timestamptz, max(created_at) + interval '1 millisecond') FROM case_messages WHERE investigation_id=$1`, item.id, at).Scan(&created); err != nil {
		return err
	}
	id := domain.NewMessageID()
	return insertOutboundMessage(ctx, tx, item.id, domain.CaseMessage{ID: id, Source: source, ExternalID: "wardstone:" + string(id),
		Direction: domain.MessageOutbound, Author: "wardstone", Body: body, CreatedAt: created}, false, at)
}

func closeRun(ctx context.Context, tx pgx.Tx, item attempt, run *openRun, status workflows.RunStatus, result stepResult, at time.Time) error {
	if status != workflows.RunCompleted {
		if _, err := tx.Exec(ctx, `UPDATE workflow_steps SET status='STOPPED',completed_at=$2,actor=$3,outcome=$4,note=$5 WHERE run_id=$1 AND status IN('ACTIVE','NEEDS_DECISION')`,
			run.id, at, result.actor, result.outcome, result.note); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE workflow_steps SET status='SKIPPED' WHERE run_id=$1 AND status='PENDING'`, run.id); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE workflow_runs SET status=$2,completed_at=$3 WHERE id=$1`, run.id, status, at); err != nil {
		return err
	}
	return appendEvent(ctx, tx, item.id, audit.WorkflowFinished, result.actorType, result.actor, at, map[string]any{
		"run_id": run.id, "workflow": run.definition.Name, "status": status, "outcome": result.outcome, "note": result.note})
}

// cancelOpenRun follows an operator cancelling the case itself.
func cancelOpenRun(ctx context.Context, tx pgx.Tx, item attempt, command cases.Command, at time.Time) error {
	run, err := lockOpenRun(ctx, tx, item.ticket)
	if err != nil || run == nil {
		return err
	}
	return closeRun(ctx, tx, item, run, workflows.RunCancelled, stepResult{actorType: audit.ActorOperator, actor: command.Actor, outcome: workflows.OutcomeCancelled, note: command.Reason}, at)
}

// workflowCommand serializes one idempotent command on a run. apply sees the
// locked newest attempt and the locked open run.
func (s *Store) workflowCommand(ctx context.Context, operation string, command cases.Command, digest string, ticket func(pgx.Tx) (domain.TicketID, error), at time.Time, apply func(pgx.Tx, attempt, *openRun) error) error {
	return s.transaction(ctx, func(tx pgx.Tx) error {
		previous, err := caseCommand(ctx, tx, operation, command.RequestID, digest)
		if err != nil || previous != "" {
			return err
		}
		ticketID, err := ticket(tx)
		if errors.Is(err, pgx.ErrNoRows) {
			return workflows.ErrNotFound
		}
		if err != nil {
			return err
		}
		item, err := lockNewestAttempt(ctx, tx, ticketID)
		if err != nil {
			return err
		}
		run, err := lockOpenRun(ctx, tx, ticketID)
		if err != nil {
			return err
		}
		if run == nil {
			return workflows.ErrConflict
		}
		if err := apply(tx, item, run); err != nil {
			return err
		}
		return recordCaseCommand(ctx, tx, operation, command, digest, item.id, at)
	})
}

func runTicket(ctx context.Context, id domain.WorkflowRunID) func(pgx.Tx) (domain.TicketID, error) {
	return func(tx pgx.Tx) (ticket domain.TicketID, err error) {
		err = tx.QueryRow(ctx, `SELECT ticket_id FROM workflow_runs WHERE id=$1`, id).Scan(&ticket)
		return ticket, err
	}
}

// DecideStep continues or stops a run that waits for an operator. It records a
// process decision only; it never approves a proposed infrastructure action.
func (s *Store) DecideStep(ctx context.Context, id domain.WorkflowRunID, stepID string, decision workflows.Decision, at time.Time) error {
	if err := decision.Validate(); err != nil {
		return err
	}
	digest := cases.Digest([]any{id, stepID, decision})
	return s.workflowCommand(ctx, "workflow-decision", decision.Command, digest, runTicket(ctx, id), at, func(tx pgx.Tx, item attempt, run *openRun) error {
		step := run.step()
		approval := step.Type == workflows.StepApproval
		if run.id != id || step.ID != stepID || (!approval && run.status != workflows.StepNeedsDecision) {
			return workflows.ErrConflict
		}
		result := stepResult{actorType: audit.ActorOperator, actor: decision.Actor, outcome: workflows.OutcomeApproved, proof: workflows.ProofPerson, note: decision.Reason}
		if !approval {
			result.outcome = workflows.OutcomeContinued
			result.note = strings.TrimSpace(run.note + "\nOperator decision: " + decision.Reason)
		}
		if decision.Decision == "stop" {
			result.outcome = workflows.OutcomeRejected
			return closeRun(ctx, tx, item, run, workflows.RunStopped, result, at)
		}
		return finishStep(ctx, tx, item, run, result, at)
	})
}

// CompleteTask records a person's statement that outside work ended.
func (s *Store) CompleteTask(ctx context.Context, id domain.WorkflowRunID, stepID string, report workflows.TaskReport, at time.Time) error {
	if err := report.Validate(); err != nil {
		return err
	}
	digest := cases.Digest([]any{id, stepID, report})
	return s.workflowCommand(ctx, "workflow-task", report.Command, digest, runTicket(ctx, id), at, func(tx pgx.Tx, item attempt, run *openRun) error {
		if run.id != id {
			return workflows.ErrConflict
		}
		return applyTaskReport(ctx, tx, item, run, stepID, report, audit.ActorOperator, workflows.ProofPerson, at)
	})
}

// CompleteTaskByTool accepts the same statement from an outside system that
// knows only the Jira issue key.
func (s *Store) CompleteTaskByTool(ctx context.Context, report workflows.ToolReport, at time.Time) error {
	if err := report.Validate(); err != nil {
		return err
	}
	ticket := func(tx pgx.Tx) (id domain.TicketID, err error) {
		err = tx.QueryRow(ctx, `SELECT t.id FROM tickets t WHERE t.source='jira' AND t.external_id=$1
			AND EXISTS (SELECT 1 FROM workflow_runs r WHERE r.ticket_id=t.id)`, report.Ticket).Scan(&id)
		return id, err
	}
	return s.workflowCommand(ctx, "workflow-tool", report.Command, cases.Digest(report), ticket, at, func(tx pgx.Tx, item attempt, run *openRun) error {
		return applyTaskReport(ctx, tx, item, run, report.Step, report.TaskReport, audit.ActorConnector, workflows.ProofTool, at)
	})
}

func applyTaskReport(ctx context.Context, tx pgx.Tx, item attempt, run *openRun, stepID string, report workflows.TaskReport, actorType audit.ActorType, proof workflows.Proof, at time.Time) error {
	step := run.step()
	if step.ID != stepID || step.Type != workflows.StepTask || run.status != workflows.StepActive {
		return workflows.ErrConflict
	}
	result := stepResult{actorType: actorType, actor: report.Actor, outcome: report.Outcome, proof: proof, note: report.Reason}
	if report.Outcome == workflows.OutcomeFailed {
		return holdStep(ctx, tx, item, run, result, at)
	}
	return finishStep(ctx, tx, item, run, result, at)
}

// CancelRun ends the run and any investigation it is currently waiting for.
func (s *Store) CancelRun(ctx context.Context, id domain.WorkflowRunID, command cases.Command, at time.Time) error {
	if command.Validate() != nil {
		return workflows.ErrInvalid
	}
	digest := cases.Digest([]any{id, command})
	return s.workflowCommand(ctx, "workflow-cancel", command, digest, runTicket(ctx, id), at, func(tx pgx.Tx, item attempt, run *openRun) error {
		if run.id != id {
			return workflows.ErrConflict
		}
		if activeStatus(item.status) {
			if err := cancelAttempt(ctx, tx, item.id, command, at); err != nil {
				return err
			}
		}
		return closeRun(ctx, tx, item, run, workflows.RunCancelled, stepResult{actorType: audit.ActorOperator, actor: command.Actor, outcome: workflows.OutcomeCancelled, note: command.Reason}, at)
	})
}

func (s *Store) WorkflowContext(ctx context.Context, id domain.InvestigationID) (*workflows.Context, error) {
	var result workflows.Context
	leader := &workflows.TicketRef{}
	err := s.pool.QueryRow(ctx, `SELECT r.id,r.workflow,t.source,t.external_id,t.summary FROM workflow_members m
		JOIN workflow_runs r ON r.id=m.run_id JOIN tickets t ON t.id=r.ticket_id WHERE m.investigation_id=$1`, id).Scan(
		&result.RunID, &result.Workflow, &leader.Source, &leader.ExternalID, &leader.Summary)
	if err == nil {
		result.GroupedWith = leader
		return &result, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	var definition workflows.Definition
	var position int
	err = s.pool.QueryRow(ctx, `SELECT r.id,r.workflow,r.definition,s.position FROM workflow_steps s JOIN workflow_runs r ON r.id=s.run_id WHERE s.investigation_id=$1`, id).Scan(
		&result.RunID, &result.Workflow, &definition, &position)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if position >= len(definition.Steps) {
		return nil, errors.New("workflow step is outside its definition")
	}
	result.Step = definition.Steps[position]
	rows, err := s.pool.Query(ctx, `SELECT s.position,s.outcome,s.proof,s.note,i.work_package FROM workflow_steps s
		LEFT JOIN investigations i ON i.id=s.investigation_id WHERE s.run_id=$1 AND s.position<$2 ORDER BY s.position`, result.RunID, position)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var previous workflows.PreviousStep
		var index int
		if err := rows.Scan(&index, &previous.Outcome, &previous.Proof, &previous.Note, &previous.Report); err != nil {
			return nil, err
		}
		previous.Step = definition.Steps[index]
		result.Previous = append(result.Previous, previous)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	related, err := s.relatedTickets(ctx, []string{string(result.RunID)})
	if err != nil {
		return nil, err
	}
	result.Related = related[result.RunID]
	return &result, nil
}

func (s *Store) relatedTickets(ctx context.Context, runs []string) (map[domain.WorkflowRunID][]workflows.TicketRef, error) {
	rows, err := s.pool.Query(ctx, `SELECT m.run_id,t.source,t.external_id,t.summary FROM workflow_members m
		JOIN investigations i ON i.id=m.investigation_id JOIN tickets t ON t.id=i.ticket_id
		WHERE m.run_id=ANY($1::text[]) ORDER BY m.joined_at,m.investigation_id`, runs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make(map[domain.WorkflowRunID][]workflows.TicketRef)
	for rows.Next() {
		var run domain.WorkflowRunID
		var ticket workflows.TicketRef
		if err := rows.Scan(&run, &ticket.Source, &ticket.ExternalID, &ticket.Summary); err != nil {
			return nil, err
		}
		result[run] = append(result[run], ticket)
	}
	return result, rows.Err()
}

// ListRuns returns open runs first, then the newest finished ones.
func (s *Store) ListRuns(ctx context.Context, limit int, now time.Time) ([]workflows.Run, error) {
	rows, err := s.pool.Query(ctx, `SELECT r.id,r.definition,r.case_id,r.status,r.created_at,r.completed_at,t.source,t.external_id,t.summary,
		(SELECT i.id FROM investigations i WHERE i.ticket_id=r.ticket_id AND NOT EXISTS (SELECT 1 FROM investigations c WHERE c.parent_id=i.id) LIMIT 1)
		FROM workflow_runs r JOIN tickets t ON t.id=r.ticket_id
		ORDER BY (r.status='RUNNING') DESC,r.created_at DESC,r.id DESC LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	runs := []workflows.Run{}
	index := make(map[domain.WorkflowRunID]int)
	ids := []string{}
	for rows.Next() {
		var run workflows.Run
		var definition workflows.Definition
		if err := rows.Scan(&run.ID, &definition, &run.CaseID, &run.Status, &run.CreatedAt, &run.CompletedAt,
			&run.Ticket.Source, &run.Ticket.ExternalID, &run.Ticket.Summary, &run.LatestInvestigationID); err != nil {
			return nil, err
		}
		run.Workflow, run.Description, run.Related = definition.Name, definition.Description, []workflows.TicketRef{}
		for _, step := range definition.Steps {
			run.Steps = append(run.Steps, workflows.StepState{Step: step})
		}
		index[run.ID] = len(runs)
		ids = append(ids, string(run.ID))
		runs = append(runs, run)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	steps, err := s.pool.Query(ctx, `SELECT s.run_id,s.position,s.status,COALESCE(s.investigation_id,''),COALESCE(i.status,''),s.started_at,s.due_at,s.completed_at,s.actor,s.proof,s.outcome,s.note
		FROM workflow_steps s LEFT JOIN investigations i ON i.id=s.investigation_id WHERE s.run_id=ANY($1::text[])`, ids)
	if err != nil {
		return nil, err
	}
	defer steps.Close()
	for steps.Next() {
		var runID domain.WorkflowRunID
		var position int
		var state workflows.StepState
		if err := steps.Scan(&runID, &position, &state.Status, &state.InvestigationID, &state.InvestigationStatus, &state.StartedAt, &state.DueAt,
			&state.CompletedAt, &state.Actor, &state.Proof, &state.Outcome, &state.Note); err != nil {
			return nil, err
		}
		run := &runs[index[runID]]
		if position >= len(run.Steps) {
			return nil, errors.New("workflow step is outside its definition")
		}
		state.Step = run.Steps[position].Step
		state.Overdue = state.Status == workflows.StepActive && state.DueAt != nil && now.After(*state.DueAt)
		run.Steps[position] = state
	}
	if err := steps.Err(); err != nil {
		return nil, err
	}
	related, err := s.relatedTickets(ctx, ids)
	if err != nil {
		return nil, err
	}
	for id, tickets := range related {
		runs[index[id]].Related = tickets
	}
	return runs, nil
}
