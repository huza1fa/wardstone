package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/wardstone-project/wardstone/internal/agent"
	"github.com/wardstone-project/wardstone/internal/api"
	"github.com/wardstone-project/wardstone/internal/capabilities"
	"github.com/wardstone-project/wardstone/internal/config"
	"github.com/wardstone-project/wardstone/internal/connectors"
	"github.com/wardstone-project/wardstone/internal/connectors/jira"
	"github.com/wardstone-project/wardstone/internal/connectors/research"
	"github.com/wardstone-project/wardstone/internal/connectors/ticketfacts"
	"github.com/wardstone-project/wardstone/internal/database"
	"github.com/wardstone-project/wardstone/internal/domain"
	"github.com/wardstone-project/wardstone/internal/investigations"
	"github.com/wardstone-project/wardstone/internal/policy"
	"github.com/wardstone-project/wardstone/internal/specialists"
	"github.com/wardstone-project/wardstone/internal/worker"
	"github.com/wardstone-project/wardstone/internal/workflows"
)

type workflowFixture struct {
	*testing.T
	store   *database.Store
	service *investigations.Service
	server  *api.Server
	model   *pilotModel
}

type workflowList struct {
	Definitions []workflows.Definition `json:"definitions"`
	Runs        []workflows.Run        `json:"runs"`
}

// newWorkflowFixture uses the shipped example policy unless the test supplies
// its own definitions, so the example stays a working configuration.
func newWorkflowFixture(t *testing.T, definitions []workflows.Definition, respond func(agent.Request) agent.Result) *workflowFixture {
	t.Helper()
	return newWorkflowFixtureOn(t, routingTestDatabase(t), definitions, respond)
}

func newWorkflowFixtureOn(t *testing.T, pool *pgxpool.Pool, definitions []workflows.Definition, respond func(agent.Request) agent.Result) *workflowFixture {
	t.Helper()
	for _, name := range []string{"WARDSTONE_MODE", "WARDSTONE_OPENAI_API_KEY", "WARDSTONE_OPENAI_MODEL", "WARDSTONE_AI_KEY", "WARDSTONE_GOOGLE_ACCESS_TOKEN"} {
		t.Setenv(name, "")
	}
	t.Setenv("WARDSTONE_CONFIG_FILE", filepath.Join("..", "..", "examples", "workflows.yaml"))
	t.Setenv("WARDSTONE_DATABASE_URL", "postgres://unused.example/wardstone")
	t.Setenv("WARDSTONE_OPERATOR_TOKEN", "pilot-operator")
	settings, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if definitions == nil {
		definitions = settings.Workflows
	}
	roles, err := specialists.NewRegistry(settings.Specialists...)
	if err != nil {
		t.Fatal(err)
	}
	set, err := workflows.NewSet(roles, definitions)
	if err != nil {
		t.Fatal(err)
	}
	registry := capabilities.NewRegistry()
	if err := registry.Register(append(research.Capabilities(), ticketfacts.Capabilities()...)...); err != nil {
		t.Fatal(err)
	}
	knowledge, err := research.NewCollector(research.KnowledgeCollect, settings.KnowledgeSources, research.PublicClient())
	if err != nil {
		t.Fatal(err)
	}
	f := &workflowFixture{T: t, store: database.NewStore(pool), model: &pilotModel{respond: respond}}
	f.service, err = investigations.NewService(f.store, []connectors.EvidenceCollector{ticketfacts.Collector{}, knowledge}, f.model, registry,
		policy.New(domain.OperatingModeReview, registry, nil), investigations.Config{MaxConcurrentCollectors: 2, CollectorTimeout: time.Second, ModelTimeout: time.Second,
			PromptVersion: "workflow-test", ModelRetryDelay: time.Millisecond, Specialists: roles, Workflows: set})
	if err != nil {
		t.Fatal(err)
	}
	f.server, err = api.NewServer(f.service, f.store, "pilot-webhook", "pilot-operator", api.WithCases(f.store, "workflow-test", true),
		api.WithConversations(f.service), api.WithMessageReviews(f.store, true), api.WithWorkflows(f.store, set, "tool-token"))
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *workflowFixture) intake(key string, fields map[string][]string) domain.InvestigationID {
	f.Helper()
	var result struct {
		ID domain.InvestigationID `json:"investigation_id"`
	}
	pilotHTTP(f.T, f.server, "POST", "/v1/tickets/jira", "pilot-webhook", jira.TicketPayload{ExternalID: key, Summary: "Vulnerable package on " + key,
		ReporterEmail: "scanner@example.com", Labels: []string{"vulnerability"}, Fields: fields}, 202, &result)
	return result.ID
}

// next runs whichever job is due and returns its investigation.
func (f *workflowFixture) next() domain.InvestigationID {
	f.Helper()
	job, err := f.store.Claim(context.Background(), "workflow-worker", time.Minute)
	if err != nil {
		f.Fatal(err)
	}
	if err := f.service.Run(worker.WithLease(context.Background(), job), job.InvestigationID); err != nil {
		f.Fatal(err)
	}
	if err := f.store.Complete(context.Background(), job); err != nil {
		f.Fatal(err)
	}
	return job.InvestigationID
}

func (f *workflowFixture) idle() {
	f.Helper()
	if job, err := f.store.Claim(context.Background(), "workflow-worker", time.Minute); !errors.Is(err, worker.ErrNoJob) {
		f.Fatalf("unexpected job %+v err=%v", job, err)
	}
}

func (f *workflowFixture) list() workflowList {
	f.Helper()
	var result workflowList
	pilotHTTP(f.T, f.server, "GET", "/v1/admin/workflows", "pilot-operator", nil, 200, &result)
	return result
}

func (f *workflowFixture) run() workflows.Run {
	f.Helper()
	runs := f.list().Runs
	if len(runs) != 1 {
		f.Fatalf("runs = %+v", runs)
	}
	return runs[0]
}

func (f *workflowFixture) steps(want ...workflows.StepStatus) workflows.Run {
	f.Helper()
	run := f.run()
	for i, status := range want {
		if run.Steps[i].Status != status {
			f.Fatalf("step %s is %s, want %s: %+v", run.Steps[i].ID, run.Steps[i].Status, status, run)
		}
	}
	return run
}

func (f *workflowFixture) decide(run workflows.Run, step, decision, request string, status int) {
	f.Helper()
	pilotHTTP(f.T, f.server, "POST", "/v1/admin/workflows/runs/"+string(run.ID)+"/steps/"+step+"/decision", "pilot-operator",
		workflows.Decision{Command: caseCommand(request), Decision: decision}, status, nil)
}

func (f *workflowFixture) tool(token, ticket, step, outcome, request string, status int) {
	f.Helper()
	pilotHTTP(f.T, f.server, "POST", "/v1/workflows/tasks", token, map[string]string{"request_id": request, "tool": "patch-tool", "ticket": ticket, "step": step, "outcome": outcome, "note": "Reported by the deployment job"}, status, nil)
}

func report(escalation string) agent.Result {
	return agent.Result{WorkPackage: &domain.WorkPackage{Version: 1, Summary: "Priority P2, patch within 7 days", EscalationReason: escalation, RequesterSummary: "Triage finished"}}
}

func TestCVEWorkflowFromShippedExample(t *testing.T) {
	f := newWorkflowFixture(t, nil, func(agent.Request) agent.Result { return report("") })
	first := f.intake("SEC-1", map[string][]string{"CVE": {"CVE-2026-0001"}, "Severity": {"Critical"}, "Knowledge topic": {"Something else"}})
	second := f.intake("SEC-2", map[string][]string{"CVE": {"cve-2026-0001"}, "Severity": {"Critical"}})
	other := f.intake("SEC-3", map[string][]string{"CVE": {"CVE-2026-0002"}})
	if f.next() != first {
		t.Fatal("wrong case ran first")
	}
	request := f.model.requests[0]
	if request.Specialist != "security_triage" || request.Workflow == nil || request.Workflow.Name != "cve-triage" || !strings.Contains(request.Workflow.Instructions, "patching policy") ||
		request.ResponseConstraint != "final_report" || len(request.HandoffTargets) != 0 {
		t.Fatalf("request = %+v", request)
	}
	// The step input selects the policy; ticket facts still show what the tool sent.
	kinds := map[string]string{}
	for _, item := range request.Evidence {
		kinds[item.Kind] = string(item.Data)
	}
	if !strings.Contains(kinds["research.knowledge_document"], "Patch within") || !strings.Contains(kinds[ticketfacts.Kind], "Something else") || !strings.Contains(kinds[ticketfacts.Kind], "reported_not_verified") {
		t.Fatalf("evidence = %v", kinds)
	}

	// A duplicate joins without a model call and closes with an explanation.
	if f.next() != second || len(f.model.requests) != 1 {
		t.Fatalf("duplicate used the model: %d calls", len(f.model.requests))
	}
	joined, err := f.store.GetInvestigation(context.Background(), second)
	if err != nil || joined.Status != domain.InvestigationCompleted || !strings.Contains(joined.WorkPackage.Summary, "SEC-1") || joined.ModelProvider != investigations.ReportProvider {
		t.Fatalf("joined = %+v err=%v", joined, err)
	}
	if f.next() != other || len(f.list().Runs) != 2 {
		t.Fatal("a different CVE did not get its own run")
	}
	var run workflows.Run
	find := func() workflows.Run {
		for _, item := range f.list().Runs {
			if item.Ticket.ExternalID == "SEC-1" {
				return item
			}
		}
		t.Fatal("run missing")
		return run
	}
	run = find()
	if run.Steps[0].Status != workflows.StepCompleted || run.Steps[0].Proof != workflows.ProofWardstone || run.Steps[1].Status != workflows.StepActive ||
		len(run.Related) != 1 || run.Related[0].ExternalID != "SEC-2" {
		t.Fatalf("run = %+v", run)
	}
	f.idle()
	f.tool("tool-token", "SEC-1", "patch", "done", "tool-too-early", 409)
	f.decide(run, "patch", "continue", "decide-wrong-step", 409)
	pilotHTTP(t, f.server, "POST", "/v1/admin/workflows/runs/"+string(run.ID)+"/steps/approve/decision", "tool-token", workflows.Decision{Command: caseCommand("tool-approves"), Decision: "continue"}, 401, nil)
	f.decide(run, "approve", "continue", "approve-plan-1", 200)
	f.decide(run, "approve", "continue", "approve-plan-1", 200)
	f.decide(run, "approve", "stop", "approve-plan-1", 409)

	// The tool may report only its own open step, and failure stops for a person.
	if run = find(); run.Steps[2].Status != workflows.StepActive || run.Steps[2].DueAt == nil || run.Steps[2].Overdue {
		t.Fatalf("patch step = %+v", run.Steps[2])
	}
	f.tool("pilot-webhook", "SEC-1", "patch", "done", "tool-bad-token", 401)
	f.tool("tool-token", "SEC-2", "patch", "done", "tool-grouped-1", 404)
	f.tool("tool-token", "SEC-1", "patch", "maybe", "tool-outcome-1", 400)
	f.tool("tool-token", "SEC-1", "patch", "failed", "tool-failed-1", 200)
	if run = find(); run.Steps[2].Status != workflows.StepNeedsDecision || run.Steps[2].Proof != workflows.ProofTool || run.Steps[2].Actor != "patch-tool" {
		t.Fatalf("failed step = %+v", run.Steps[2])
	}
	f.idle()
	f.decide(run, "patch", "continue", "continue-anyway", 200)
	closing := f.next()
	request = f.model.requests[len(f.model.requests)-1]
	if closing == first || request.InvestigationID != closing || len(request.Workflow.PreviousSteps) != 3 || request.Workflow.PreviousSteps[0].Summary == "" ||
		request.Workflow.PreviousSteps[2].Proof != "person" || !strings.Contains(request.Workflow.PreviousSteps[2].Note, "Reported by the deployment job") || len(request.Workflow.RelatedTickets) != 1 {
		t.Fatalf("closing request = %+v", request.Workflow)
	}
	if run = find(); run.Status != workflows.RunCompleted || run.CompletedAt == nil || run.LatestInvestigationID != closing {
		t.Fatalf("finished run = %+v", run)
	}
	// Once the run is over, the same CVE starts a new one.
	f.intake("SEC-4", map[string][]string{"CVE": {"CVE-2026-0001"}})
	f.next()
	if len(f.list().Runs) != 3 {
		t.Fatal("a finished run absorbed a new ticket")
	}
}

// The documented runtime role must be able to do all of the service's work and
// none of the things the audit trail depends on it not doing.
func TestRestrictedRoleRunsWorkflowsButCannotRewriteHistory(t *testing.T) {
	owner := routingTestDatabase(t)
	ctx := context.Background()
	script, err := os.ReadFile(filepath.Join("..", "..", "scripts", "runtime-role.sql"))
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := owner.Exec(ctx, string(script)); err != nil {
			t.Fatal(err)
		}
	}
	settings := owner.Config()
	settings.AfterConnect = func(ctx context.Context, connection *pgx.Conn) error {
		_, err := connection.Exec(ctx, `SET ROLE wardstone_runtime`)
		return err
	}
	pool, err := pgxpool.NewWithConfig(ctx, settings)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	f := newWorkflowFixtureOn(t, pool, nil, func(agent.Request) agent.Result { return report("") })
	f.intake("SEC-90", map[string][]string{"CVE": {"CVE-2026-9000"}})
	f.next()
	f.decide(f.run(), "approve", "continue", "restricted-role", 200)
	f.tool("tool-token", "SEC-90", "patch", "done", "restricted-tool", 200)
	f.next()
	if run := f.run(); run.Status != workflows.RunCompleted {
		t.Fatalf("run = %+v", run)
	}
	for _, statement := range []string{
		`UPDATE audit_events SET actor_id='forged'`, `DELETE FROM audit_events`, `TRUNCATE audit_events`, `UPDATE evidence SET summary='forged'`,
		`DELETE FROM case_messages`, `UPDATE proposed_actions SET policy_decision='ALLOW'`, `UPDATE tickets SET reporter_email='forged@example.com'`,
		`INSERT INTO schema_migrations(version) VALUES (99)`, `ALTER TABLE audit_events DISABLE TRIGGER ALL`, `CREATE TABLE extra(id int)`,
	} {
		if _, err := pool.Exec(ctx, statement); err == nil || !(strings.Contains(err.Error(), "permission denied") || strings.Contains(err.Error(), "must be owner")) {
			t.Errorf("%s: err = %v", statement, err)
		}
	}
}

func customWorkflow(steps ...workflows.Step) []workflows.Definition {
	return []workflows.Definition{{Name: "custom", Match: specialists.RouteMatch{Projects: []string{"SEC"}}, Steps: steps}}
}

func TestWorkflowPausesOnEscalationAndCanStop(t *testing.T) {
	f := newWorkflowFixture(t, customWorkflow(
		workflows.Step{ID: "look", Type: workflows.StepInvestigate, Specialist: "security_triage"},
		workflows.Step{ID: "fix", Type: workflows.StepTask, Assignee: "Ops", Instructions: "Fix it"},
	), func(agent.Request) agent.Result { return report("This is not a vulnerability ticket") })
	id := f.intake("SEC-10", nil)
	f.next()
	run := f.steps(workflows.StepNeedsDecision, workflows.StepPending)
	if run.Steps[0].Note != "This is not a vulnerability ticket" {
		t.Fatalf("step = %+v", run.Steps[0])
	}
	f.decide(run, "look", "stop", "stop-off-path", 200)
	run = f.steps(workflows.StepStopped, workflows.StepSkipped)
	if run.Status != workflows.RunStopped {
		t.Fatalf("run = %+v", run)
	}
	f.decide(run, "look", "continue", "after-the-end", 409)
	if item, err := f.store.GetInvestigation(context.Background(), id); err != nil || item.Status != domain.InvestigationCompleted {
		t.Fatalf("stopping rewrote the report: %+v err=%v", item, err)
	}
}

func TestWorkflowRetryKeepsItsStepAndCancelEndsTheRun(t *testing.T) {
	valid := false
	f := newWorkflowFixture(t, customWorkflow(
		workflows.Step{ID: "look", Type: workflows.StepInvestigate, Specialist: "security_triage"},
		workflows.Step{ID: "again", Type: workflows.StepInvestigate, Specialist: "help_desk"},
	), func(agent.Request) agent.Result {
		if !valid {
			return agent.Result{}
		}
		return report("")
	})
	id := f.intake("SEC-20", nil)
	job, err := f.store.Claim(context.Background(), "w", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.service.Run(worker.WithLease(context.Background(), job), id); err == nil {
		t.Fatal("invalid output succeeded")
	}
	if err := f.store.Fail(context.Background(), job, "invalid"); err != nil {
		t.Fatal(err)
	}
	if run := f.steps(workflows.StepActive, workflows.StepPending); run.Steps[0].InvestigationStatus != domain.InvestigationFailed {
		t.Fatalf("run hides the failure: %+v", run)
	}
	var retry struct {
		ID domain.InvestigationID `json:"investigation_id"`
	}
	pilotHTTP(t, f.server, "POST", "/v1/admin/investigations/"+string(id)+"/retry", "pilot-operator", caseCommand("retry-step-1"), 202, &retry)
	valid = true
	if f.next() != retry.ID {
		t.Fatal("retry did not run")
	}
	run := f.steps(workflows.StepCompleted, workflows.StepActive)
	if run.Steps[0].InvestigationID != retry.ID {
		t.Fatalf("step kept the failed attempt: %+v", run.Steps[0])
	}
	// The second step is queued. Its specialist cannot read what the first could.
	path := "/v1/admin/workflows/runs/" + string(run.ID) + "/cancel"
	pilotHTTP(t, f.server, "POST", path, "pilot-operator", caseCommand("cancel-run-1"), 200, nil)
	run = f.steps(workflows.StepCompleted, workflows.StepStopped)
	if run.Status != workflows.RunCancelled || run.Steps[1].InvestigationStatus != domain.InvestigationCancelled {
		t.Fatalf("cancelled run = %+v", run)
	}
	f.idle()
}

func TestWorkflowWithholdsReportsAcrossEvidenceScopes(t *testing.T) {
	f := newWorkflowFixture(t, customWorkflow(
		workflows.Step{ID: "look", Type: workflows.StepInvestigate, Specialist: "security_triage"},
		workflows.Step{ID: "again", Type: workflows.StepInvestigate, Specialist: "help_desk"},
	), func(agent.Request) agent.Result { return report("") })
	f.intake("SEC-25", nil)
	f.next()
	f.next()
	encoded, _ := json.Marshal(f.model.requests[1])
	if previous := f.model.requests[1].Workflow.PreviousSteps; len(previous) != 1 || !strings.HasPrefix(previous[0].Summary, "Withheld") || strings.Contains(string(encoded), "Priority P2") {
		t.Fatalf("narrower specialist saw the report: %s", encoded)
	}
}

func TestWorkflowKeepsRepliesAndDraftsNotice(t *testing.T) {
	f := newWorkflowFixture(t, customWorkflow(
		workflows.Step{ID: "look", Type: workflows.StepInvestigate, Specialist: "security_triage"},
		workflows.Step{ID: "fix", Type: workflows.StepTask, Assignee: "Ops", Instructions: "Fix it", Due: time.Nanosecond},
		workflows.Step{ID: "check", Type: workflows.StepInvestigate, Specialist: "security_triage"},
		workflows.Step{ID: "tell", Type: workflows.StepNotify, Message: "The fix is recorded as complete."},
	), func(agent.Request) agent.Result { return report("") })
	first := f.intake("SEC-30", nil)
	f.next()
	run := f.steps(workflows.StepCompleted, workflows.StepActive)
	if !run.Steps[1].Overdue {
		t.Fatal("overdue task is not marked")
	}
	var stored struct {
		ID domain.InvestigationID `json:"investigation_id"`
	}
	pilotHTTP(t, f.server, "POST", "/v1/tickets/jira/replies", "pilot-webhook", jira.ReplyPayload{ExternalID: "SEC-30", CommentID: "comment-30", Author: "Scanner@example.com", Body: "It also affects build servers"}, 202, &stored)
	if stored.ID != first {
		t.Fatal("a reply created work outside the open workflow")
	}
	f.idle()
	pilotHTTP(t, f.server, "POST", "/v1/admin/workflows/runs/"+string(run.ID)+"/steps/fix/complete", "pilot-operator", workflows.TaskReport{Command: caseCommand("fixed-by-hand"), Outcome: "done"}, 200, nil)
	check := f.next()
	conversation := f.model.requests[1].Conversation
	if len(conversation) != 1 || conversation[0].Body != "It also affects build servers" {
		t.Fatalf("conversation = %+v", conversation)
	}
	run = f.steps(workflows.StepCompleted, workflows.StepCompleted, workflows.StepCompleted, workflows.StepCompleted)
	if run.Status != workflows.RunCompleted || run.Steps[1].Proof != workflows.ProofPerson || run.Steps[3].Outcome != "drafted" {
		t.Fatalf("run = %+v", run)
	}
	messages, err := f.store.ListMessages(context.Background(), check)
	if err != nil || len(messages) != 2 || messages[1].Body != "The fix is recorded as complete." {
		t.Fatalf("messages = %+v err=%v", messages, err)
	}
	if deliveries, err := f.store.ListDeliveries(context.Background(), check); err != nil || len(deliveries) != 0 {
		t.Fatalf("notice was queued without review: %+v err=%v", deliveries, err)
	}
	// With the workflow finished, a new reply is new work.
	pilotHTTP(t, f.server, "POST", "/v1/tickets/jira/replies", "pilot-webhook", jira.ReplyPayload{ExternalID: "SEC-30", CommentID: "comment-31", Author: "scanner@example.com", Body: "It came back"}, 202, &stored)
	if f.next() != stored.ID || stored.ID == check || len(f.list().Runs) != 1 {
		t.Fatal("reply after completion was not followed up exactly once")
	}
	last := f.model.requests[len(f.model.requests)-1]
	if last.Workflow != nil || last.Specialist != "security_triage" || last.Conversation[len(last.Conversation)-1].Body != "It came back" {
		t.Fatalf("follow-up request = %+v", last)
	}
}

func TestTransientFailureReturnsJobToTheQueue(t *testing.T) {
	f := newWorkflowFixture(t, nil, func(agent.Request) agent.Result { return report("") })
	id := f.intake("OPS-1", nil)
	ctx := context.Background()
	job, err := f.store.Claim(ctx, "w", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.store.StartInvestigation(worker.WithLease(ctx, job), id, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if err := f.store.Retry(ctx, job, "model returned 503", time.Hour); err != nil {
		t.Fatal(err)
	}
	if err := f.store.Retry(ctx, job, "stale worker", 0); !errors.Is(err, worker.ErrLeaseLost) {
		t.Fatalf("stale retry err = %v", err)
	}
	f.idle()
	if item, err := f.store.GetInvestigation(ctx, id); err != nil || item.Status != domain.InvestigationPending {
		t.Fatalf("item = %+v err=%v", item, err)
	}
}
