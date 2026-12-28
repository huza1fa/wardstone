package workflows

import (
	"strings"
	"testing"
	"time"

	"github.com/wardstone-project/wardstone/internal/domain"
	"github.com/wardstone-project/wardstone/internal/specialists"
)

func registry(t *testing.T) *specialists.Registry {
	t.Helper()
	result, err := specialists.NewRegistry(specialists.Profile{Name: "triage", Instructions: "Triage."})
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func valid() Definition {
	return Definition{Name: "cve", GroupBy: "CVE", Match: specialists.RouteMatch{Projects: []string{"SEC"}}, Steps: []Step{
		{ID: "triage", Type: StepInvestigate, Specialist: "triage"},
		{ID: "approve", Type: StepApproval, Instructions: "Confirm the plan"},
		{ID: "patch", Type: StepTask, Assignee: "Endpoint team", Instructions: "Patch", Due: time.Hour},
		{ID: "tell", Type: StepNotify, Message: "Done"},
	}}
}

func TestDefinitionValidation(t *testing.T) {
	if err := valid().Validate(registry(t)); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*Definition){
		"no match":               func(d *Definition) { d.Match = specialists.RouteMatch{} },
		"bad name":               func(d *Definition) { d.Name = "CVE triage" },
		"no steps":               func(d *Definition) { d.Steps = nil },
		"approval first":         func(d *Definition) { d.Steps = d.Steps[1:] },
		"duplicate step":         func(d *Definition) { d.Steps[1].ID = "triage" },
		"unknown specialist":     func(d *Definition) { d.Steps[0].Specialist = "root" },
		"unknown type":           func(d *Definition) { d.Steps[1].Type = "execute" },
		"approval without text":  func(d *Definition) { d.Steps[1].Instructions = "" },
		"task without assignee":  func(d *Definition) { d.Steps[2].Assignee = "" },
		"negative due":           func(d *Definition) { d.Steps[2].Due = -time.Hour },
		"due on an approval":     func(d *Definition) { d.Steps[1].Due = time.Hour },
		"specialist on a task":   func(d *Definition) { d.Steps[2].Specialist = "triage" },
		"notify without message": func(d *Definition) { d.Steps[3].Message = " " },
		"blank input":            func(d *Definition) { d.Steps[0].Inputs = map[string]string{"Topic": ""} },
		"consecutive notices":    func(d *Definition) { d.Steps = append(d.Steps, Step{ID: "again", Type: StepNotify, Message: "Again"}) },
	} {
		definition := valid()
		change(&definition)
		if err := definition.Validate(registry(t)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestSetMatchesInOrderAndRejectsDuplicates(t *testing.T) {
	first, second := valid(), valid()
	second.Name = "all-security"
	set, err := NewSet(registry(t), []Definition{first, second})
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := set.Match(domain.Ticket{Metadata: domain.TicketMetadata{Project: "sec"}}); !ok || got.Name != "cve" {
		t.Fatalf("match = %q %v", got.Name, ok)
	}
	if _, ok := set.Match(domain.Ticket{Metadata: domain.TicketMetadata{Project: "HR"}}); ok {
		t.Fatal("matched another project")
	}
	if _, ok := (*Set)(nil).Match(domain.Ticket{}); ok {
		t.Fatal("no configuration matched a ticket")
	}
	if _, err := NewSet(registry(t), []Definition{first, first}); err == nil || !strings.Contains(err.Error(), "duplicate") {
		t.Fatalf("err = %v", err)
	}
}

func TestGroupKeyNeedsOneUnambiguousValue(t *testing.T) {
	definition := valid()
	key := func(values ...string) string {
		return definition.GroupKey(domain.Ticket{Metadata: domain.TicketMetadata{Fields: map[string][]string{"CVE": values}}})
	}
	if key(" CVE-2026-1 ") != "cve-2026-1" || key("CVE-2026-1", "CVE-2026-2") != "" || definition.GroupKey(domain.Ticket{}) != "" {
		t.Fatal("unexpected group key")
	}
	definition.GroupBy = ""
	if key("CVE-2026-1") != "" {
		t.Fatal("grouped without group_by")
	}
}
