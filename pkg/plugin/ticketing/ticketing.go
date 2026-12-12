// Package ticketing defines the TicketingBackend interface for integrating
// with external issue trackers (GitHub Issues, Jira, Linear, etc).
// Built-in implementations are compiled into the controller; third-party
// backends communicate over gRPC via the hashicorp/go-plugin host.
package ticketing

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/unitaryai/osmia/pkg/engine"
)

// InterfaceVersion is the current version of the TicketingBackend interface.
// Bumped on breaking changes to the contract.
const InterfaceVersion = 1

// HTTPStatusError reports an unsuccessful HTTP response from a ticket backend.
type HTTPStatusError int

func (e HTTPStatusError) Error() string {
	return fmt.Sprintf("unexpected status %d", int(e))
}

// ErrInvalidTicketID indicates that the backend cannot address the ticket.
var ErrInvalidTicketID = errors.New("invalid ticket ID")

// Ticket represents a unit of work retrieved from a ticketing backend.
type Ticket struct {
	ID           string            `json:"id"`
	Title        string            `json:"title"`
	Description  string            `json:"description,omitempty"`
	TicketType   string            `json:"ticket_type"`
	Labels       []string          `json:"labels"`
	RepoURL      string            `json:"repo_url,omitempty"`
	ExternalURL  string            `json:"external_url"`
	CustomFields map[string]string `json:"custom_fields,omitempty"`
	ReadyAt      time.Time         `json:"ready_at,omitzero"`
	Raw          map[string]any    `json:"raw"` // Original ticket data from the backend
}

// TicketFetcher retrieves a full ticket when an event only contains its ID.
type TicketFetcher interface {
	FetchTicket(ctx context.Context, ticketID string) (Ticket, error)
}

// RunProgressMarker marks a ticket in progress with a start comment scoped to one task run.
type RunProgressMarker interface {
	MarkRunInProgress(ctx context.Context, ticketID, taskRunID string) error
}

// ErrRunStartCommentPending indicates the run's start comment is still due.
var ErrRunStartCommentPending = errors.New("run start comment pending")

// ErrRunStatusPending indicates the status update also failed when a start comment is pending.
var ErrRunStatusPending = errors.New("run status update pending")

// RunStartCommenter retries a run's start comment without moving the ticket.
type RunStartCommenter interface {
	RetryRunStartComment(ctx context.Context, ticketID, taskRunID string) error
}

// RunFailureMarker reports a failure for one task run with best-effort deduplication.
type RunFailureMarker interface {
	MarkRunFailed(ctx context.Context, ticketID, taskRunID, reason string) error
}

// Backend is the interface that ticketing backends must implement.
// It provides operations for polling, updating, and commenting on tickets.
type Backend interface {
	// PollReadyTickets returns tickets that are ready to be processed.
	// Implementations should filter by configured labels, states, or other
	// backend-specific criteria.
	PollReadyTickets(ctx context.Context) ([]Ticket, error)

	// MarkInProgress updates a ticket's state to indicate that an agent
	// is actively working on it. HTTP backends return HTTPStatusError for a 404.
	MarkInProgress(ctx context.Context, ticketID string) error

	// MarkComplete updates a ticket's state to indicate successful completion
	// and attaches the task result (e.g. merge request URL, summary).
	MarkComplete(ctx context.Context, ticketID string, result engine.TaskResult) error

	// MarkFailed updates a ticket's state to indicate failure and records
	// the reason for the failure.
	MarkFailed(ctx context.Context, ticketID string, reason string) error

	// AddComment posts a comment on the ticket, used for progress updates,
	// human interaction, and status reporting.
	AddComment(ctx context.Context, ticketID string, comment string) error

	// Name returns the unique identifier for this backend (e.g. "github", "jira").
	Name() string

	// InterfaceVersion returns the version of the TicketingBackend interface
	// that this backend implements.
	InterfaceVersion() int
}

// ReadyTicketVisitor lets a controller stop paged polling as soon as its slots are full.
type ReadyTicketVisitor interface {
	VisitReadyTickets(ctx context.Context, visit func(Ticket) bool) error
}
