// Package workflows defines administrator-owned processes. A workflow decides
// what happens next for a matching ticket. It never grants a specialist,
// connector, or model any authority beyond the existing profiles and policy.
package workflows

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/wardstone-project/wardstone/internal/domain"
	"github.com/wardstone-project/wardstone/internal/specialists"
)

type StepType string

const (
	// StepInvestigate runs one specialist and records its cited report.
	StepInvestigate StepType = "investigate"
	// StepApproval waits for an operator to continue or stop the workflow.
	StepApproval StepType = "approval"
	// StepTask waits for work done outside Wardstone to be reported complete.
	StepTask StepType = "task"
	// StepNotify drafts a fixed requester message. Sending still needs review.
	StepNotify StepType = "notify"
)

const (
	MaxWorkflows = 64
	MaxSteps     = 20
	maxText      = 4000
	maxDue       = 366 * 24 * time.Hour
)

type Step struct {
	ID    string   `yaml:"id" json:"id"`
	Type  StepType `yaml:"type" json:"type"`
	Title string   `yaml:"title" json:"title,omitempty"`
	// Instructions tell the specialist, approver, or assignee what this step needs.
	Instructions string `yaml:"instructions" json:"instructions,omitempty"`

	// Investigate only.
	Specialist domain.SpecialistName `yaml:"specialist" json:"specialist,omitempty"`
	// Inputs select administrator-configured sources for this step, for example
	// "Knowledge topic". They override ticket fields of the same name.
	Inputs map[string]string `yaml:"inputs" json:"inputs,omitempty"`
	// NoQuestions suits tickets opened by tools, where nobody can answer.
	NoQuestions bool `yaml:"no_questions" json:"no_questions,omitempty"`

	// Task only.
	Assignee string        `yaml:"assignee" json:"assignee,omitempty"`
	Due      time.Duration `yaml:"due" json:"due_ns,omitempty"`

	// Notify only.
	Message string `yaml:"message" json:"message,omitempty"`
}

func (s Step) Label() string {
	if s.Title != "" {
		return s.Title
	}
	return s.ID
}

type Definition struct {
	Name        string                 `yaml:"name" json:"name"`
	Description string                 `yaml:"description" json:"description,omitempty"`
	Match       specialists.RouteMatch `yaml:"match" json:"-"`
	// GroupBy names a ticket field, such as CVE. A new ticket whose value matches
	// an open run of the same workflow joins that run instead of starting another.
	GroupBy string `yaml:"group_by" json:"group_by,omitempty"`
	Steps   []Step `yaml:"steps" json:"steps"`
}

var identifier = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

func (d Definition) Validate(registry *specialists.Registry) error {
	if !identifier.MatchString(d.Name) {
		return errors.New("workflow name must use 1-64 lowercase letters, digits, hyphens, or underscores")
	}
	if err := optionalText("description", d.Description); err != nil {
		return err
	}
	if err := d.Match.Validate(); err != nil {
		return fmt.Errorf("match: %w", err)
	}
	if d.GroupBy != strings.TrimSpace(d.GroupBy) || len(d.GroupBy) > 128 {
		return errors.New("group_by must be a trimmed ticket field name of at most 128 bytes")
	}
	if len(d.Steps) < 1 || len(d.Steps) > MaxSteps {
		return fmt.Errorf("a workflow needs 1-%d steps", MaxSteps)
	}
	if d.Steps[0].Type != StepInvestigate {
		return errors.New("the first step must be an investigate step")
	}
	seen := make(map[string]bool, len(d.Steps))
	for i, step := range d.Steps {
		// Only the newest draft can be reviewed, so the first would be lost.
		if i > 0 && step.Type == StepNotify && d.Steps[i-1].Type == StepNotify {
			return errors.New("two notify steps cannot follow each other; combine their messages")
		}
		if !identifier.MatchString(step.ID) || seen[step.ID] {
			return fmt.Errorf("step id %q must be unique and use lowercase letters, digits, hyphens, or underscores", step.ID)
		}
		seen[step.ID] = true
		if err := step.validate(registry); err != nil {
			return fmt.Errorf("step %q: %w", step.ID, err)
		}
	}
	return nil
}

func (s Step) validate(registry *specialists.Registry) error {
	for name, value := range map[string]string{"title": s.Title, "instructions": s.Instructions, "assignee": s.Assignee, "message": s.Message} {
		if err := optionalText(name, value); err != nil {
			return err
		}
	}
	// A setting on the wrong step type would be silently ignored, so reject it.
	if s.Type != StepInvestigate && (s.Specialist != "" || len(s.Inputs) > 0 || s.NoQuestions) {
		return errors.New("specialist, inputs, and no_questions apply only to investigate steps")
	}
	if s.Type != StepTask && (s.Assignee != "" || s.Due != 0) {
		return errors.New("assignee and due apply only to task steps")
	}
	if s.Type != StepNotify && s.Message != "" {
		return errors.New("message applies only to notify steps")
	}
	switch s.Type {
	case StepInvestigate:
		if _, ok := registry.Get(s.Specialist); !ok {
			return fmt.Errorf("unknown specialist %q", s.Specialist)
		}
		if len(s.Inputs) > 16 {
			return errors.New("inputs must have at most 16 entries")
		}
		for name, value := range s.Inputs {
			if strings.TrimSpace(name) == "" || strings.TrimSpace(name) != name || len(name) > 128 || strings.TrimSpace(value) != value || value == "" || len(value) > 512 {
				return errors.New("inputs need trimmed, nonblank names and values")
			}
		}
	case StepApproval:
		if s.Instructions == "" {
			return errors.New("instructions must say what the operator is approving")
		}
	case StepTask:
		if s.Instructions == "" || s.Assignee == "" {
			return errors.New("task steps need an assignee and instructions")
		}
		if s.Due < 0 || s.Due > maxDue {
			return errors.New("due must be between zero and 366 days")
		}
	case StepNotify:
		if s.Message == "" {
			return errors.New("notify steps need a message")
		}
		if s.Instructions != "" {
			return errors.New("instructions do not apply to notify steps")
		}
	default:
		return fmt.Errorf("unknown step type %q; use investigate, approval, task, or notify", s.Type)
	}
	return nil
}

func optionalText(name, value string) error {
	if value == "" {
		return nil
	}
	if strings.TrimSpace(value) == "" || len(value) > maxText || !utf8.ValidString(value) || strings.ContainsRune(value, 0) {
		return fmt.Errorf("%s must be nonblank text of at most %d bytes", name, maxText)
	}
	return nil
}

// GroupKey returns the duplicate-detection key, or "" when the ticket must
// always get its own run. Missing and multi-valued fields never group.
func (d Definition) GroupKey(ticket domain.Ticket) string {
	if d.GroupBy == "" {
		return ""
	}
	for name, values := range ticket.Metadata.Fields {
		if strings.TrimSpace(name) == d.GroupBy && len(values) == 1 {
			return strings.ToLower(strings.TrimSpace(values[0]))
		}
	}
	return ""
}

// Set holds validated definitions in configuration order; the first match wins.
type Set struct {
	definitions []Definition
	matchers    []specialists.Matcher
}

func NewSet(registry *specialists.Registry, definitions []Definition) (*Set, error) {
	if registry == nil {
		return nil, errors.New("specialist registry is required")
	}
	if len(definitions) > MaxWorkflows {
		return nil, fmt.Errorf("at most %d workflows are supported", MaxWorkflows)
	}
	set := &Set{}
	names := make(map[string]bool, len(definitions))
	for _, definition := range definitions {
		if err := definition.Validate(registry); err != nil {
			return nil, fmt.Errorf("workflow %q: %w", definition.Name, err)
		}
		if names[definition.Name] {
			return nil, fmt.Errorf("duplicate workflow %q", definition.Name)
		}
		names[definition.Name] = true
		matcher, err := specialists.NewMatcher(definition.Match)
		if err != nil {
			return nil, fmt.Errorf("workflow %q: %w", definition.Name, err)
		}
		definition.Steps = append([]Step(nil), definition.Steps...)
		set.definitions = append(set.definitions, definition)
		set.matchers = append(set.matchers, matcher)
	}
	return set, nil
}

func (s *Set) Match(ticket domain.Ticket) (Definition, bool) {
	if s == nil {
		return Definition{}, false
	}
	for i, matcher := range s.matchers {
		if matcher.Matches(ticket) {
			return s.definitions[i], true
		}
	}
	return Definition{}, false
}

func (s *Set) Definitions() []Definition {
	if s == nil {
		return []Definition{}
	}
	return append([]Definition{}, s.definitions...)
}

// Routing records why a specialist owns a step. The administrator's workflow
// is a deterministic rule, so it uses the same provenance as a routing rule.
func Routing(definition Definition, step Step) domain.RoutingDecision {
	return domain.RoutingDecision{Specialist: step.Specialist, Classification: string(step.Specialist), Source: domain.RoutingSourceRule,
		RuleName: "workflow:" + definition.Name, Reason: fmt.Sprintf("workflow %s, step %s", definition.Name, step.ID)}
}
