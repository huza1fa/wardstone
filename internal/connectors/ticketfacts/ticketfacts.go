// Package ticketfacts turns structured ticket fields into citable observations.
// It lets any alerting tool supply facts through the ticket it already opens.
package ticketfacts

import (
	"context"
	"encoding/json"
	"time"

	"github.com/wardstone-project/wardstone/internal/capabilities"
	"github.com/wardstone-project/wardstone/internal/domain"
)

const (
	Name    domain.ConnectorName  = "ticket"
	Collect domain.CapabilityName = "ticket.fields.collect"
	Kind                          = "ticket.fields"
)

func Capabilities() []capabilities.Definition {
	return []capabilities.Definition{{Name: Collect, Connector: Name, Effect: domain.EffectRead, ArgumentsVersion: 1, Idempotent: true,
		Description: "Read the structured fields reported in the ticket; values are not independently verified"}}
}

type Collector struct{}

func (Collector) Name() domain.ConnectorName        { return Name }
func (Collector) Capability() domain.CapabilityName { return Collect }

func (Collector) Collect(_ context.Context, ticket domain.Ticket) ([]domain.Evidence, error) {
	data, err := json.Marshal(struct {
		Ticket string `json:"ticket"`
		Status string `json:"verification"`
		domain.TicketMetadata
	}{ticket.ExternalID, "reported_not_verified", ticket.Metadata})
	if err != nil {
		return nil, err
	}
	return []domain.Evidence{{Source: Name, Capability: Collect, Kind: Kind, Data: data, ObservedAt: time.Now().UTC(),
		Summary: "Fields reported in ticket " + ticket.ExternalID + "; not independently verified"}}, nil
}
