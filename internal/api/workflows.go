package api

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/wardstone-project/wardstone/internal/cases"
	"github.com/wardstone-project/wardstone/internal/domain"
	"github.com/wardstone-project/wardstone/internal/investigations"
	"github.com/wardstone-project/wardstone/internal/workflows"
)

const workflowRunLimit = 50

type WorkflowStore interface {
	ListRuns(context.Context, int, time.Time) ([]workflows.Run, error)
	DecideStep(context.Context, domain.WorkflowRunID, string, workflows.Decision, time.Time) error
	CompleteTask(context.Context, domain.WorkflowRunID, string, workflows.TaskReport, time.Time) error
	CompleteTaskByTool(context.Context, workflows.ToolReport, time.Time) error
	CancelRun(context.Context, domain.WorkflowRunID, cases.Command, time.Time) error
}

// WithWorkflows exposes workflow progress and operator commands. An empty
// callback token keeps the tool endpoint disabled.
func WithWorkflows(store WorkflowStore, definitions *workflows.Set, callbackToken string) Option {
	return func(s *Server) error {
		if store == nil {
			return errors.New("workflow store is required")
		}
		if callbackToken != "" && (callbackToken == s.operatorToken || callbackToken == s.webhookSecret) {
			return errors.New("workflow callback token must differ from the operator token and the webhook secret")
		}
		s.workflows, s.workflowDefinitions, s.workflowToken = store, definitions, callbackToken
		return nil
	}
}

func (s *Server) workflowAuth(w http.ResponseWriter, r *http.Request) bool {
	if !authorized(r, s.operatorToken) {
		writeError(w, http.StatusUnauthorized, "unauthorized")
		return false
	}
	if s.workflows == nil {
		writeError(w, http.StatusServiceUnavailable, "workflows are not configured")
		return false
	}
	return true
}

func (s *Server) listWorkflows(w http.ResponseWriter, r *http.Request) {
	if !s.workflowAuth(w, r) {
		return
	}
	runs, err := s.workflows.ListRuns(r.Context(), workflowRunLimit, s.now())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not load workflows")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"definitions": s.workflowDefinitions.Definitions(), "runs": runs, "runs_enabled": s.caseRunsEnabled})
}

func (s *Server) decideWorkflowStep(w http.ResponseWriter, r *http.Request) {
	var command workflows.Decision
	if !s.workflowAuth(w, r) || !decodeCase(w, r, &command) {
		return
	}
	writeWorkflowResult(w, s.workflows.DecideStep(r.Context(), domain.WorkflowRunID(r.PathValue("id")), r.PathValue("step"), command, s.now()))
}

func (s *Server) completeWorkflowTask(w http.ResponseWriter, r *http.Request) {
	var command workflows.TaskReport
	if !s.workflowAuth(w, r) || !decodeCase(w, r, &command) {
		return
	}
	writeWorkflowResult(w, s.workflows.CompleteTask(r.Context(), domain.WorkflowRunID(r.PathValue("id")), r.PathValue("step"), command, s.now()))
}

func (s *Server) cancelWorkflow(w http.ResponseWriter, r *http.Request) {
	var command cases.Command
	if !s.workflowAuth(w, r) || !decodeCase(w, r, &command) {
		return
	}
	writeWorkflowResult(w, s.workflows.CancelRun(r.Context(), domain.WorkflowRunID(r.PathValue("id")), command, s.now()))
}

// reportWorkflowTask lets an outside tool say that its work ended. Its token
// can do nothing else, and the record names the tool as the only witness.
func (s *Server) reportWorkflowTask(w http.ResponseWriter, r *http.Request) {
	if s.workflows == nil || s.workflowToken == "" {
		writeError(w, http.StatusServiceUnavailable, "workflow callbacks are not configured")
		return
	}
	if !authorized(r, s.workflowToken) {
		writeError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	var payload struct {
		RequestID string `json:"request_id"`
		Tool      string `json:"tool"`
		Ticket    string `json:"ticket"`
		Step      string `json:"step"`
		Outcome   string `json:"outcome"`
		Note      string `json:"note"`
	}
	if !decodeCase(w, r, &payload) {
		return
	}
	writeWorkflowResult(w, s.workflows.CompleteTaskByTool(r.Context(), workflows.ToolReport{
		TaskReport: workflows.TaskReport{Command: cases.Command{RequestID: payload.RequestID, Actor: payload.Tool, Reason: payload.Note}, Outcome: payload.Outcome},
		Ticket:     payload.Ticket, Step: payload.Step,
	}, s.now()))
}

func writeWorkflowResult(w http.ResponseWriter, err error) {
	switch {
	case err == nil:
		writeJSON(w, http.StatusOK, map[string]string{"status": "recorded"})
	case errors.Is(err, workflows.ErrInvalid), errors.Is(err, cases.ErrInvalid):
		writeError(w, http.StatusBadRequest, "provide a request_id (8–128 letters, digits, hyphens or underscores), who is reporting, a note or reason, and a supported decision or outcome")
	case errors.Is(err, workflows.ErrNotFound), errors.Is(err, investigations.ErrNotFound):
		writeError(w, http.StatusNotFound, "workflow run not found")
	case errors.Is(err, workflows.ErrConflict), errors.Is(err, cases.ErrConflict):
		writeError(w, http.StatusConflict, "the workflow is not waiting for this step, or the request ID was reused with different input; refresh before trying again")
	default:
		writeError(w, http.StatusInternalServerError, "workflow command could not be completed")
	}
}
