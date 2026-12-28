package investigations_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/wardstone-project/wardstone/internal/agent"
	"github.com/wardstone-project/wardstone/internal/audit"
	"github.com/wardstone-project/wardstone/internal/domain"
	"github.com/wardstone-project/wardstone/internal/investigations"
	"github.com/wardstone-project/wardstone/internal/investigations/memory"
	"github.com/wardstone-project/wardstone/internal/worker"
)

func receive(t *testing.T, service *investigations.Service, key string) domain.InvestigationID {
	t.Helper()
	id, _, err := service.Receive(context.Background(), ticket(key))
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func reply(t *testing.T, service *investigations.Service, key, comment, author, body string) (domain.InvestigationID, error) {
	t.Helper()
	id, _, err := service.ReceiveRequesterReply(context.Background(), "jira", key, domain.CaseMessage{ID: domain.NewMessageID(), Source: "jira",
		ExternalID: comment, Direction: domain.MessageInbound, Author: author, Body: body, CreatedAt: time.Now().UTC()})
	return id, err
}

func countEvents(t *testing.T, store *memory.Store, id domain.InvestigationID, kind audit.EventType) int {
	t.Helper()
	events, err := store.Timeline(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, event := range events {
		if event.Type == kind {
			count++
		}
	}
	return count
}

func TestInvalidAnswerGetsOneExplainedRetry(t *testing.T) {
	t.Parallel()
	store := memory.NewStore()
	var calls []agent.Request
	service := newService(t, store, nil, modelFunc(func(_ context.Context, r agent.Request) (agent.Result, error) {
		calls = append(calls, r)
		if len(calls) == 1 {
			r.Ticket.Metadata.Fields = map[string][]string{"forged": {"value"}}
			return agent.Result{}, nil
		}
		return agent.Result{Diagnosis: "Usable answer"}, nil
	}), registryForTest(t), 1)
	id := receive(t, service, "RETRY-INVALID")
	if err := service.Run(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	item, _ := store.GetInvestigation(context.Background(), id)
	if len(calls) != 2 || item.Diagnosis != "Usable answer" || countEvents(t, store, id, audit.ModelRetried) != 1 {
		t.Fatalf("calls=%d item=%+v", len(calls), item)
	}
	last := calls[1].Warnings[len(calls[1].Warnings)-1]
	if !strings.Contains(last, "rejected") || !strings.Contains(last, "empty diagnosis") || calls[1].Ticket.Metadata.Fields != nil {
		t.Fatalf("retry request = %+v", calls[1])
	}
}

func TestOutageAndInvalidAnswerHaveSeparateRetries(t *testing.T) {
	t.Parallel()
	outage, invalid := &agent.TransientError{Err: errors.New("model returned 503")}, agent.InvalidOutput(errors.New("not JSON"))
	for _, test := range []struct {
		name     string
		failures []error
		calls    int
		ok       bool
	}{
		{"outage then invalid", []error{outage, invalid}, 3, true},
		{"invalid then outage", []error{invalid, outage}, 3, true},
		{"invalid twice", []error{invalid, invalid}, 2, false},
		{"three failures", []error{outage, invalid, outage}, 3, false},
	} {
		store := memory.NewStore()
		var last agent.Request
		calls := 0
		service := newService(t, store, nil, modelFunc(func(_ context.Context, r agent.Request) (agent.Result, error) {
			calls++
			last = r
			if calls <= len(test.failures) {
				return agent.Result{}, test.failures[calls-1]
			}
			return agent.Result{Diagnosis: "Usable answer"}, nil
		}), registryForTest(t), 1)
		err := service.Run(context.Background(), receive(t, service, "RETRY-MIXED"))
		if (err == nil) != test.ok || calls != test.calls {
			t.Fatalf("%s: calls=%d err=%v", test.name, calls, err)
		}
		// The model still needs to know what was wrong after an outage.
		if test.ok && !strings.Contains(strings.Join(last.Warnings, " "), "not JSON") {
			t.Fatalf("%s: warnings=%v", test.name, last.Warnings)
		}
	}
}

func TestPermanentModelErrorIsNotRetried(t *testing.T) {
	t.Parallel()
	calls := 0
	store := memory.NewStore()
	service := newService(t, store, nil, modelFunc(func(context.Context, agent.Request) (agent.Result, error) {
		calls++
		return agent.Result{}, errors.New("model returned 401")
	}), registryForTest(t), 1)
	id := receive(t, service, "RETRY-PERMANENT")
	if err := service.Run(context.Background(), id); err == nil || calls != 1 {
		t.Fatalf("calls=%d err=%v", calls, err)
	}
}

func TestOutageLeavesCaseOpenOnlyWhileTheJobCanRetry(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name    string
		attempt int
		want    domain.InvestigationStatus
	}{{"retry left", 1, domain.InvestigationRunning}, {"last attempt", worker.MaxAttempts, domain.InvestigationFailed}, {"no lease", 0, domain.InvestigationFailed}} {
		store := memory.NewStore()
		calls := 0
		service := newService(t, store, nil, modelFunc(func(context.Context, agent.Request) (agent.Result, error) {
			calls++
			return agent.Result{}, &agent.TransientError{Err: errors.New("model returned 503")}
		}), registryForTest(t), 1)
		id := receive(t, service, "OUTAGE")
		ctx := context.Background()
		if test.attempt > 0 {
			ctx = worker.WithLease(ctx, worker.Job{InvestigationID: id, Attempt: test.attempt})
		}
		err := service.Run(ctx, id)
		item, _ := store.GetInvestigation(ctx, id)
		if _, transient := agent.AsTransient(err); !transient || calls != 2 || item.Status != test.want {
			t.Fatalf("%s: calls=%d status=%s err=%v", test.name, calls, item.Status, err)
		}
	}
}

func TestLongProviderDelayGoesBackToTheQueue(t *testing.T) {
	t.Parallel()
	calls := 0
	store := memory.NewStore()
	service := newService(t, store, nil, modelFunc(func(context.Context, agent.Request) (agent.Result, error) {
		calls++
		return agent.Result{}, &agent.TransientError{Err: errors.New("throttled"), RetryAfter: time.Minute}
	}), registryForTest(t), 1)
	id := receive(t, service, "THROTTLED")
	err := service.Run(context.Background(), id)
	if transient, ok := agent.AsTransient(err); !ok || transient.RetryDelay() != time.Minute || calls != 1 {
		t.Fatalf("calls=%d err=%v", calls, err)
	}
}

func TestModelTimeoutIsTransient(t *testing.T) {
	t.Parallel()
	store := memory.NewStore()
	service := newService(t, store, nil, modelFunc(func(ctx context.Context, _ agent.Request) (agent.Result, error) {
		<-ctx.Done()
		return agent.Result{}, ctx.Err()
	}), registryForTest(t), 1, func(c *investigations.Config) { c.ModelTimeout = 5 * time.Millisecond })
	id := receive(t, service, "TIMEOUT")
	if _, transient := agent.AsTransient(service.Run(context.Background(), id)); !transient {
		t.Fatal("a model timeout was treated as permanent")
	}
}

func TestReplyDuringRunRepeatsWithTheWholeConversation(t *testing.T) {
	t.Parallel()
	store := memory.NewStore()
	var service *investigations.Service
	var seen []int
	service = newService(t, store, nil, modelFunc(func(_ context.Context, r agent.Request) (agent.Result, error) {
		seen = append(seen, len(r.Conversation))
		if len(seen) == 1 {
			if _, err := reply(t, service, "MID-RUN", "mid-run", "JANE@example.com", "It is the finance group"); err != nil {
				t.Error(err)
			}
			return agent.Result{Diagnosis: "Answer without the reply"}, nil
		}
		return agent.Result{Diagnosis: "Answer with the reply"}, nil
	}), registryForTest(t), 1)
	id := receive(t, service, "MID-RUN")
	if err := service.Run(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	item, _ := store.GetInvestigation(context.Background(), id)
	if len(seen) != 2 || seen[0] != 0 || seen[1] != 1 || item.Diagnosis != "Answer with the reply" {
		t.Fatalf("seen=%v item=%+v", seen, item)
	}
}

func TestReplyAfterCompletionCreatesLinkedFollowUp(t *testing.T) {
	t.Parallel()
	store := memory.NewStore()
	var last agent.Request
	service := newService(t, store, nil, modelFunc(func(_ context.Context, r agent.Request) (agent.Result, error) {
		last = r
		return agent.Result{Diagnosis: "Result for " + string(r.InvestigationID)}, nil
	}), registryForTest(t), 1)
	id := receive(t, service, "AFTER-DONE")
	if err := service.Run(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	if _, err := reply(t, service, "AFTER-DONE", "late", "someone@example.com", "me too"); !errors.Is(err, investigations.ErrUnauthorizedReply) {
		t.Fatalf("stranger reply err=%v", err)
	}
	next, err := reply(t, service, "AFTER-DONE", "late", "jane@example.com", "Still broken")
	if err != nil || next == id {
		t.Fatalf("next=%s err=%v", next, err)
	}
	if again, err := reply(t, service, "AFTER-DONE", "late", "jane@example.com", "Still broken"); err != nil || again != next {
		t.Fatalf("webhook retry created another attempt: %s err=%v", again, err)
	}
	if err := service.Run(context.Background(), next); err != nil {
		t.Fatal(err)
	}
	original, _ := store.GetInvestigation(context.Background(), id)
	followUp, _ := store.GetInvestigation(context.Background(), next)
	if original.Diagnosis != "Result for "+string(id) || followUp.ParentID != id || followUp.CaseID != id || followUp.Specialist != original.Specialist {
		t.Fatalf("original=%+v followUp=%+v", original, followUp)
	}
	if len(last.Conversation) != 2 || last.Conversation[0].Direction != domain.MessageOutbound || last.Conversation[1].Body != "Still broken" {
		t.Fatalf("follow-up conversation = %+v", last.Conversation)
	}
}
