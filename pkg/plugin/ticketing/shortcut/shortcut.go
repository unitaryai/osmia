// Package shortcut provides a built-in ticketing.Backend implementation
// that integrates with Shortcut (formerly Clubhouse) via the REST API.
// It uses net/http directly to minimise external dependencies.
package shortcut

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/unitaryai/osmia/pkg/engine"
	"github.com/unitaryai/osmia/pkg/plugin/httpsafe"
	"github.com/unitaryai/osmia/pkg/plugin/ticketing"
)

const (
	defaultBaseURL = "https://api.app.shortcut.com/api/v3"
	backendName    = "shortcut"
	startComment   = "🤖 Osmia has picked up this story and is working on it. A pull request will be opened when the task is complete."
)

// Compile-time check that ShortcutBackend implements ticketing.Backend.
var _ ticketing.Backend = (*ShortcutBackend)(nil)

// scStory is the subset of the Shortcut Story response we parse.
type scStory struct {
	ID              int                  `json:"id"`
	Name            string               `json:"name"`
	Description     string               `json:"description"`
	AppURL          string               `json:"app_url"`
	Labels          []scLabel            `json:"labels"`
	OwnerIDs        []string             `json:"owner_ids"`
	ExternalLinks   []string             `json:"external_links"`
	WorkflowStateID int64                `json:"workflow_state_id"`
	CreatedAt       time.Time            `json:"created_at"`
	MovedAt         time.Time            `json:"moved_at"`
	CustomFields    []scCustomFieldValue `json:"custom_fields"`
}

type scCustomFieldValue struct {
	FieldID string `json:"field_id"`
	Value   string `json:"value"`
}

// scLabel is the subset of a Shortcut label response we parse.
type scLabel struct {
	Name string `json:"name"`
}

// scWorkflow is the subset of a Shortcut workflow response we parse.
type scWorkflow struct {
	ID     int64             `json:"id"`
	Name   string            `json:"name"`
	States []scWorkflowState `json:"states"`
}

// scWorkflowState represents a single state within a Shortcut workflow.
type scWorkflowState struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
	Type string `json:"type"` // "unstarted", "started", or "done"
}

// scMember is the subset of a Shortcut member response we parse.
type scMember struct {
	ID      string          `json:"id"`
	Profile scMemberProfile `json:"profile"`
}

// scMemberProfile holds the fields we care about from a Shortcut member profile.
type scMemberProfile struct {
	MentionName string `json:"mention_name"`
	Name        string `json:"name"`
}

// WorkflowMapping pairs a trigger state with an in-progress state for a single
// Shortcut workflow. When PollReadyTickets finds a story in TriggerState,
// MarkInProgress will transition it to InProgressState within its own workflow.
type WorkflowMapping struct {
	// TriggerState is the human-readable name of the state that signals a story
	// is ready for Osmia to pick up, e.g. "Ready for Development".
	TriggerState string
	// InProgressState is the human-readable name of the state that the story
	// should be transitioned to once Osmia begins work, e.g. "In Development".
	InProgressState string
	triggerStateID  int64
}

// ShortcutBackend implements ticketing.Backend by talking to the Shortcut
// REST API.
type ShortcutBackend struct {
	token                   string
	baseURL                 string
	httpClient              *http.Client
	logger                  *slog.Logger
	workflowStateID         int64
	workflowStateName       string            // human-readable name; resolved to workflowStateID by Init
	inProgressStateName     string            // e.g. "In Development"; resolved per-story at runtime
	workflowMappings        []WorkflowMapping // multi-workflow support; synthesised from legacy fields by Init
	ownerMentionName        string            // mention name (e.g. "osmia"); resolved to ownerMemberID by Init
	ownerMemberID           string            // resolved Shortcut member UUID for owner filtering
	labels                  []string
	excludeLabels           []string
	completedStateName      string       // if set, MarkComplete moves stories here instead of the first done-type state
	workflows               []scWorkflow // cached at Init; used for per-story state lookups
	triggerMappingByStateID map[int64]int
	customFieldName         string
	customFieldID           string
	tokenMemberMu           sync.Mutex
	tokenMemberID           string
}

// Option is a functional option for configuring a ShortcutBackend.
type Option func(*ShortcutBackend)

// WithCustomField exposes a named Shortcut custom field on fetched tickets.
func WithCustomField(name string) Option {
	return func(b *ShortcutBackend) { b.customFieldName = name }
}

// WithBaseURL sets a custom API base URL.
func WithBaseURL(url string) Option {
	return func(b *ShortcutBackend) {
		b.baseURL = strings.TrimRight(url, "/")
	}
}

// WithHTTPClient sets a custom http.Client for the backend.
func WithHTTPClient(c *http.Client) Option {
	return func(b *ShortcutBackend) {
		b.httpClient = c
	}
}

// WithWorkflowStateID sets the workflow state ID directly. Use this when you
// already know the numeric ID. See WithWorkflowStateName for name-based lookup.
func WithWorkflowStateID(id int64) Option {
	return func(b *ShortcutBackend) {
		b.workflowStateID = id
	}
}

// WithWorkflowStateName sets the human-readable workflow state name (e.g.
// "Ready for Development"). Init must be called to resolve it to a numeric ID
// before polling.
func WithWorkflowStateName(name string) Option {
	return func(b *ShortcutBackend) {
		b.workflowStateName = name
	}
}

// WithInProgressStateName sets the human-readable workflow state name that
// stories are moved into when Osmia picks them up (e.g. "In Development").
// Init must be called to resolve it to a numeric ID. When set, MarkInProgress
// transitions the story's state rather than adding a label, which provides
// cleaner visibility in the Shortcut board.
func WithInProgressStateName(name string) Option {
	return func(b *ShortcutBackend) {
		b.inProgressStateName = name
	}
}

// WithCompletedStateName sets the workflow state name that stories are moved to
// when Osmia successfully completes a task (e.g. "Ready for Review"). When
// not set, MarkComplete uses the first done-type state in the story's workflow.
func WithCompletedStateName(name string) Option {
	return func(b *ShortcutBackend) {
		b.completedStateName = name
	}
}

// WithWorkflowMappings configures multiple workflow mappings on the backend.
// Each mapping pairs a trigger state name with an in-progress state name for a
// single Shortcut workflow. When this option is used it supersedes
// WithWorkflowStateName and WithInProgressStateName; those legacy options are
// ignored for the purposes of polling and state transitions.
//
// Init must be called after applying this option so that each mapping's
// TriggerState name is resolved to its numeric Shortcut state ID.
func WithWorkflowMappings(mappings []WorkflowMapping) Option {
	return func(b *ShortcutBackend) {
		b.workflowMappings = mappings
	}
}

// WithOwnerMentionName sets the Shortcut mention name of the user that stories
// must be assigned to in order to be picked up (e.g. "osmia"). Init must be
// called to resolve it to a member UUID before polling.
func WithOwnerMentionName(name string) Option {
	return func(b *ShortcutBackend) {
		// Strip a leading "@" if the caller included it.
		b.ownerMentionName = strings.TrimPrefix(name, "@")
	}
}

// WithLabels sets the labels a story must all carry to be picked up. Each is
// added to the search query and checked again on every story returned.
func WithLabels(labels []string) Option {
	return func(b *ShortcutBackend) {
		b.labels = labels
	}
}

// WithExcludeLabels overrides the default client-side label exclusion list.
// Stories carrying any of these labels are filtered out after fetching.
func WithExcludeLabels(labels []string) Option {
	return func(b *ShortcutBackend) {
		b.excludeLabels = labels
	}
}

// NewShortcutBackend creates a new Shortcut ticketing backend.
//
// workflowStateID may be zero when WithWorkflowStateName is used; Init will
// resolve it. If both are provided, the explicit ID takes precedence.
func NewShortcutBackend(token string, workflowStateID int64, logger *slog.Logger, opts ...Option) *ShortcutBackend {
	b := &ShortcutBackend{
		token:           token,
		baseURL:         defaultBaseURL,
		httpClient:      http.DefaultClient,
		logger:          logger,
		workflowStateID: workflowStateID,
		excludeLabels:   []string{"in-progress", "osmia-failed"},
	}
	for _, opt := range opts {
		opt(b)
	}
	// Every request carries the API token in a custom header, which Go's
	// client would copy onto a redirect to any host.
	b.httpClient = httpsafe.CredentialSafeRedirects(b.httpClient, "Shortcut-Token")
	if len(b.excludeLabels) == 0 {
		b.logger.Warn("exclude_labels is empty; in-progress and failed stories will not be filtered out automatically")
	}
	return b
}

// Init resolves human-readable configuration (workflow state names, owner
// mention name) to the numeric / UUID values required by the Shortcut API.
// Workflows are cached so that MarkInProgress and MarkComplete can look up
// the correct target state for each story's actual workflow at runtime.
// It must be called once before PollReadyTickets.
//
// Each trigger state name is resolved across all workflows. Init synthesises a
// mapping when the legacy single-state configuration is used.
func (b *ShortcutBackend) Init(ctx context.Context) error {
	// Always fetch and cache workflows — needed both for state name resolution
	// and for per-story runtime lookups in MarkInProgress/MarkComplete.
	var err error
	b.workflows, err = b.fetchWorkflows(ctx)
	if err != nil {
		return fmt.Errorf("fetching workflows: %w", err)
	}

	b.triggerMappingByStateID = make(map[int64]int)
	if len(b.workflowMappings) > 0 {
		for i, m := range b.workflowMappings {
			ids, err := findStateIDs(b.workflows, m.TriggerState)
			if err != nil {
				return fmt.Errorf("resolving trigger state for mapping %d (%q): %w", i, m.TriggerState, err)
			}
			b.registerTriggerStates(i, ids)
			b.logger.Info("resolved trigger workflow states for mapping",
				slog.Int("mapping_index", i),
				slog.String("trigger_state", m.TriggerState),
				slog.Any("ids", ids),
				slog.String("in_progress_state", m.InProgressState),
			)
		}
	} else {
		// Legacy single-state path: resolve the workflow state name if needed,
		// then synthesise a single WorkflowMapping so the rest of the code only
		// needs to deal with workflowMappings.
		ids := []int64{b.workflowStateID}
		if b.workflowStateName != "" && b.workflowStateID == 0 {
			resolved, err := findStateIDs(b.workflows, b.workflowStateName)
			if err != nil {
				return fmt.Errorf("resolving trigger state: %w", err)
			}
			ids = resolved
			b.workflowStateID = ids[0]
			b.logger.Info("resolved trigger workflow states",
				slog.String("name", b.workflowStateName),
				slog.Any("ids", ids),
			)
		}

		if b.inProgressStateName != "" {
			// Log the configured name; actual resolution happens per-story at
			// runtime so that stories in any workflow are handled correctly.
			b.logger.Info("in-progress state will be resolved per story",
				slog.String("name", b.inProgressStateName),
			)
		}

		// Synthesise a single mapping from the legacy fields so that
		// PollReadyTickets and MarkInProgress have a uniform code path.
		if b.workflowStateID != 0 || b.workflowStateName != "" {
			b.workflowMappings = []WorkflowMapping{
				{
					TriggerState:    b.workflowStateName,
					InProgressState: b.inProgressStateName,
				},
			}
			b.registerTriggerStates(0, ids)
		}
	}

	if b.ownerMentionName != "" {
		if err := b.resolveMemberID(ctx); err != nil {
			return fmt.Errorf("resolving owner %q: %w", b.ownerMentionName, err)
		}
		b.logger.Info("resolved owner member",
			slog.String("mention_name", b.ownerMentionName),
			slog.String("member_id", b.ownerMemberID),
		)
	}

	if b.customFieldName != "" {
		if err := b.resolveCustomField(ctx); err != nil {
			return err
		}
	}

	return nil
}

func (b *ShortcutBackend) registerTriggerStates(mappingIndex int, ids []int64) {
	b.workflowMappings[mappingIndex].triggerStateID = ids[0]
	for _, id := range ids {
		if _, exists := b.triggerMappingByStateID[id]; !exists {
			b.triggerMappingByStateID[id] = mappingIndex
		}
	}
}

func (b *ShortcutBackend) resolveCustomField(ctx context.Context) error {
	body, err := b.doGet(ctx, b.baseURL+"/custom-fields")
	if err != nil {
		return fmt.Errorf("listing Shortcut custom fields: %w", err)
	}
	var fields []struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	if err := json.Unmarshal(body, &fields); err != nil {
		return fmt.Errorf("decoding Shortcut custom fields: %w", err)
	}
	for _, field := range fields {
		if field.Name == b.customFieldName && field.ID != "" {
			b.customFieldID = field.ID
			return nil
		}
	}
	return fmt.Errorf("no Shortcut custom field named %q", b.customFieldName)
}

// InProgressStateID returns zero; state resolution is now done per-story at
// runtime to support stories across multiple workflows.
func (b *ShortcutBackend) InProgressStateID() int64 {
	return 0
}

// WorkflowStateID returns the first resolved trigger state ID.
func (b *ShortcutBackend) WorkflowStateID() int64 {
	if len(b.workflowMappings) > 0 {
		return b.workflowMappings[0].triggerStateID
	}
	return b.workflowStateID
}

// IsTriggerState reports whether the ID is a configured trigger state.
func (b *ShortcutBackend) IsTriggerState(id int64) bool {
	if id == 0 {
		return false
	}
	if len(b.workflowMappings) == 0 {
		return id == b.workflowStateID
	}
	_, ok := b.triggerMappingByStateID[id]
	return ok
}

// WorkflowMappings returns the resolved workflow mappings configured on this
// backend. The slice is nil until Init has been called.
func (b *ShortcutBackend) WorkflowMappings() []WorkflowMapping {
	return b.workflowMappings
}

// WorkflowState is a resolved Shortcut workflow state with its workflow name
// for display purposes. It is returned by ListWorkflowStates.
type WorkflowState struct {
	ID           int64
	Name         string
	WorkflowName string
}

// ListWorkflowStates fetches all workflows and returns a flat list of states
// across all workflows. Use this to discover state names for
// workflow_state_name and in_progress_state_name configuration.
func (b *ShortcutBackend) ListWorkflowStates(ctx context.Context) ([]WorkflowState, error) {
	workflows, err := b.fetchWorkflows(ctx)
	if err != nil {
		return nil, err
	}

	var states []WorkflowState
	for _, wf := range workflows {
		for _, s := range wf.States {
			states = append(states, WorkflowState{
				ID:           s.ID,
				Name:         s.Name,
				WorkflowName: wf.Name,
			})
		}
	}
	return states, nil
}

// fetchWorkflows retrieves all Shortcut workflows from the API.
func (b *ShortcutBackend) fetchWorkflows(ctx context.Context) ([]scWorkflow, error) {
	body, err := b.doGet(ctx, b.baseURL+"/workflows")
	if err != nil {
		return nil, fmt.Errorf("fetching workflows: %w", err)
	}

	var workflows []scWorkflow
	if err := json.Unmarshal(body, &workflows); err != nil {
		return nil, fmt.Errorf("decoding workflows response: %w", err)
	}
	return workflows, nil
}

// findStateIDs returns the IDs of all states matching name, ignoring case.
func findStateIDs(workflows []scWorkflow, name string) ([]int64, error) {
	var ids []int64
	var available []string
	for _, wf := range workflows {
		for _, state := range wf.States {
			if strings.EqualFold(state.Name, name) {
				ids = append(ids, state.ID)
			}
			available = append(available, fmt.Sprintf("%q (workflow: %s)", state.Name, wf.Name))
		}
	}
	if len(ids) > 0 {
		return ids, nil
	}
	return nil, fmt.Errorf("no workflow state named %q found; available states: %s",
		name, strings.Join(available, ", "))
}

// resolveMemberID fetches all members and finds the one whose mention_name
// matches b.ownerMentionName, populating b.ownerMemberID.
func (b *ShortcutBackend) resolveMemberID(ctx context.Context) error {
	body, err := b.doGet(ctx, b.baseURL+"/members")
	if err != nil {
		return fmt.Errorf("fetching members: %w", err)
	}

	var members []scMember
	if err := json.Unmarshal(body, &members); err != nil {
		return fmt.Errorf("decoding members response: %w", err)
	}

	nameLower := strings.ToLower(b.ownerMentionName)
	for _, m := range members {
		if strings.ToLower(m.Profile.MentionName) == nameLower {
			b.ownerMemberID = m.ID
			return nil
		}
	}

	return fmt.Errorf("no member with mention_name %q found", b.ownerMentionName)
}

// searchResponse is the wrapper returned by the Shortcut search API.
type searchResponse struct {
	Data []scStory `json:"data"`
	Next string    `json:"next"`
}

// pollQuery executes a single Shortcut search query and returns the raw stories
// from the response. It is a helper used by PollReadyTickets.
func (b *ShortcutBackend) pollQuery(ctx context.Context, stateName string) ([]scStory, error) {
	query := fmt.Sprintf(`state:"%s"`, stateName)
	if b.ownerMentionName != "" {
		query += fmt.Sprintf(` owner:%s`, b.ownerMentionName)
	}
	for _, l := range b.labels {
		query += fmt.Sprintf(` label:"%s"`, l)
	}

	endpoint := b.baseURL + "/search/stories"
	pageQuery := "query=" + url.QueryEscape(query)
	seen := make(map[string]struct{})
	var stories []scStory
	for {
		if _, repeated := seen[pageQuery]; repeated {
			return nil, fmt.Errorf("repeated page in Shortcut story search")
		}
		seen[pageQuery] = struct{}{}
		body, err := b.doGet(ctx, endpoint+"?"+pageQuery)
		if err != nil {
			return nil, err
		}
		var result searchResponse
		if err := json.Unmarshal(body, &result); err != nil {
			return nil, fmt.Errorf("decoding stories response: %w", err)
		}
		stories = append(stories, result.Data...)
		if b.customFieldID == "" || result.Next == "" {
			return stories, nil
		}

		next, err := url.Parse(result.Next)
		if err != nil || next.RawQuery == "" {
			return nil, fmt.Errorf("invalid Shortcut story search cursor")
		}
		pageQuery = next.RawQuery
	}
}

// PollReadyTickets searches for stories matching every configured workflow
// mapping's trigger state, merges the results, deduplicates by story ID, and
// applies label filtering. If some—but not all—queries fail, the
// failures are logged as warnings and the partial results are returned. An
// error is returned when every query fails, or when any query fails in keyed mode.
func (b *ShortcutBackend) PollReadyTickets(ctx context.Context) ([]ticketing.Ticket, error) {
	if len(b.workflowMappings) == 0 && b.workflowStateName == "" && b.workflowStateID == 0 {
		return nil, fmt.Errorf("workflow state is not set; call Init first or provide a numeric ID")
	}

	// Collect the state names to query. workflowMappings is always populated
	// after Init (either directly or synthesised from the legacy fields), but we
	// also handle the case where Init has not been called and a numeric ID was
	// provided directly via the constructor.
	type querySpec struct {
		stateName string
	}
	var queries []querySpec
	if len(b.workflowMappings) > 0 {
		for _, m := range b.workflowMappings {
			// Prefer the human-readable name; fall back to the numeric ID.
			name := m.TriggerState
			if name == "" {
				name = strconv.FormatInt(m.triggerStateID, 10)
			}
			queries = append(queries, querySpec{stateName: name})
		}
	} else {
		// Pre-Init fallback: use the raw legacy fields.
		name := b.workflowStateName
		if name == "" {
			name = strconv.FormatInt(b.workflowStateID, 10)
		}
		queries = append(queries, querySpec{stateName: name})
	}

	// Execute one query per trigger state. Tolerate individual failures but
	// return an error if every query fails.
	seen := make(map[int]struct{})
	var allStories []scStory
	var lastErr error
	failCount := 0

	for _, q := range queries {
		stories, err := b.pollQuery(ctx, q.stateName)
		if err != nil {
			b.logger.Warn("failed to poll trigger state",
				slog.String("state", q.stateName),
				slog.String("error", err.Error()),
			)
			lastErr = err
			failCount++
			continue
		}
		for _, story := range stories {
			if _, dup := seen[story.ID]; dup {
				continue
			}
			seen[story.ID] = struct{}{}
			allStories = append(allStories, story)
		}
	}

	if failCount == len(queries) || (b.customFieldName != "" && failCount > 0) {
		return nil, fmt.Errorf("polling ready tickets: %w", lastErr)
	}

	var tickets []ticketing.Ticket
	for _, story := range allStories {
		if ticket := b.eligibleTicket(story); ticket != nil {
			tickets = append(tickets, *ticket)
		}
	}

	b.logger.Info("polled ready tickets", "count", len(tickets))
	return tickets, nil
}

// ReadyTicket fetches a story and returns its ticket if it is eligible for dispatch.
// A missing or ineligible story returns a nil ticket and a nil error.
func (b *ShortcutBackend) ReadyTicket(ctx context.Context, storyID int) (*ticketing.Ticket, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	story, err := b.fetchStory(ctx, strconv.Itoa(storyID))
	if errors.Is(err, ticketing.HTTPStatusError(http.StatusNotFound)) {
		b.logger.WarnContext(ctx, "shortcut story no longer exists", "story_id", storyID)
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return b.eligibleTicket(story), nil
}

func (b *ShortcutBackend) eligibleTicket(story scStory) *ticketing.Ticket {
	if !b.IsTriggerState(story.WorkflowStateID) ||
		(b.ownerMemberID != "" && !slices.Contains(story.OwnerIDs, b.ownerMemberID)) ||
		!hasAllLabels(story.Labels, b.labels) || hasExcludedLabel(story.Labels, b.excludeLabels) {
		return nil
	}

	ticket := b.storyTicket(story)
	return &ticket
}

// FetchTicket returns the full story behind a Shortcut webhook or follow-up.
func (b *ShortcutBackend) FetchTicket(ctx context.Context, ticketID string) (ticketing.Ticket, error) {
	story, err := b.fetchStory(ctx, ticketID)
	if err != nil {
		return ticketing.Ticket{}, err
	}
	return b.storyTicket(story), nil
}

func (b *ShortcutBackend) storyTicket(story scStory) ticketing.Ticket {
	labels := make([]string, 0, len(story.Labels))
	for _, label := range story.Labels {
		labels = append(labels, label.Name)
	}
	readyAt := story.MovedAt
	if readyAt.IsZero() {
		readyAt = story.CreatedAt
	}

	ticket := ticketing.Ticket{
		ID: strconv.Itoa(story.ID), Title: story.Name, Description: story.Description,
		TicketType: "story", Labels: labels, ExternalURL: story.AppURL,
		RepoURL: repoURLFromLinks(story.ExternalLinks), ReadyAt: readyAt,
	}
	for _, field := range story.CustomFields {
		if b.customFieldID != "" && field.FieldID == b.customFieldID {
			ticket.CustomFields = map[string]string{b.customFieldName: field.Value}
			break
		}
	}
	return ticket
}

func hasExcludedLabel(storyLabels []scLabel, excluded []string) bool {
	for _, label := range storyLabels {
		if slices.Contains(excluded, label.Name) {
			return true
		}
	}
	return false
}

// hasAllLabels returns true if the story carries every one of the required
// labels, compared exactly.
func hasAllLabels(storyLabels []scLabel, required []string) bool {
	for _, want := range required {
		if !slices.ContainsFunc(storyLabels, func(l scLabel) bool { return l.Name == want }) {
			return false
		}
	}
	return true
}

// storyWorkflow fetches the story and returns the workflow it currently belongs
// to by matching its workflow_state_id against the cached workflows.
func (b *ShortcutBackend) storyWorkflow(ctx context.Context, ticketID string) (*scWorkflow, error) {
	story, err := b.fetchStory(ctx, ticketID)
	if err != nil {
		return nil, err
	}
	for i := range b.workflows {
		for _, s := range b.workflows[i].States {
			if s.ID == story.WorkflowStateID {
				return &b.workflows[i], nil
			}
		}
	}
	return nil, fmt.Errorf("no cached workflow contains state ID %d (story %s)", story.WorkflowStateID, ticketID)
}

func (b *ShortcutBackend) fetchStory(ctx context.Context, ticketID string) (scStory, error) {
	body, err := b.doGet(ctx, b.baseURL+"/stories/"+url.PathEscape(ticketID))
	if err != nil {
		return scStory{}, fmt.Errorf("fetching story %s: %w", ticketID, err)
	}
	var story scStory
	if err := json.Unmarshal(body, &story); err != nil {
		return scStory{}, fmt.Errorf("decoding story %s: %w", ticketID, err)
	}
	return story, nil
}

// findStateInWorkflow returns the ID of the first state in wf whose name
// matches (case-insensitive). Returns an error listing available states if
// not found.
func findStateInWorkflow(wf *scWorkflow, name string) (int64, error) {
	nameLower := strings.ToLower(name)
	var available []string
	for _, s := range wf.States {
		if strings.ToLower(s.Name) == nameLower {
			return s.ID, nil
		}
		available = append(available, fmt.Sprintf("%q", s.Name))
	}
	return 0, fmt.Errorf("no state named %q in workflow %q; available: %s",
		name, wf.Name, strings.Join(available, ", "))
}

// findDoneStateInWorkflow returns the ID of the first state of type "done" in wf.
func findDoneStateInWorkflow(wf *scWorkflow) (int64, error) {
	for _, s := range wf.States {
		if s.Type == "done" {
			return s.ID, nil
		}
	}
	return 0, fmt.Errorf("no done-type state found in workflow %q", wf.Name)
}

// resolveInProgressStateName returns the destination for the current trigger
// state and reports whether the story is already at a configured destination.
func (b *ShortcutBackend) resolveInProgressStateName(ctx context.Context, ticketID string) (string, bool, error) {
	if len(b.workflowMappings) == 0 {
		return b.inProgressStateName, false, nil
	}

	story, err := b.fetchStory(ctx, ticketID)
	if err != nil {
		return "", false, err
	}

	if index, ok := b.triggerMappingByStateID[story.WorkflowStateID]; ok {
		return b.workflowMappings[index].InProgressState, false, nil
	}
	for _, wf := range b.workflows {
		for _, state := range wf.States {
			if state.ID == story.WorkflowStateID && slices.ContainsFunc(b.workflowMappings, func(mapping WorkflowMapping) bool {
				return strings.EqualFold(mapping.InProgressState, state.Name)
			}) {
				return state.Name, true, nil
			}
		}
	}

	// No exact match — the story may have already advanced. Fall back to the
	// first mapping's InProgressState.
	fallback := b.workflowMappings[0].InProgressState
	b.logger.Warn("story trigger state does not match any mapping; using first mapping as fallback",
		slog.String("ticket_id", ticketID),
		slog.Int64("current_state_id", story.WorkflowStateID),
		slog.String("fallback_in_progress_state", fallback),
	)
	return fallback, false, nil
}

// MarkInProgress signals that Osmia has started working on the story. It
// posts a start comment for visibility, then transitions the story to the
// in-progress state determined by the matching WorkflowMapping. When multiple
// mappings are configured the correct mapping is selected by comparing the
// story's current workflow_state_id to each mapping's trigger state IDs.
func (b *ShortcutBackend) MarkInProgress(ctx context.Context, ticketID string) error {
	// Post a start comment so humans can see progress on the Shortcut board.
	if err := b.AddComment(ctx, ticketID, startComment); err != nil {
		// Non-fatal: log and continue — the agent should not be blocked by a
		// comment failure.
		b.logger.WarnContext(ctx, "failed to ensure start comment on story",
			slog.String("ticket_id", ticketID),
			slog.String("error", err.Error()),
		)
	}
	return b.moveStoryInProgress(ctx, ticketID)
}

// MarkRunInProgress checks for an existing task-run start comment before updating the story.
func (b *ShortcutBackend) MarkRunInProgress(ctx context.Context, ticketID, taskRunID string) error {
	if taskRunID == "" {
		return b.MarkInProgress(ctx, ticketID)
	}
	commentErr := b.RetryRunStartComment(ctx, ticketID, taskRunID)
	if err := b.moveStoryInProgress(ctx, ticketID); err != nil {
		return err
	}
	return commentErr
}

// RetryRunStartComment ensures the run has a start comment without moving the story.
func (b *ShortcutBackend) RetryRunStartComment(ctx context.Context, ticketID, taskRunID string) error {
	if err := b.postStartComment(ctx, ticketID, taskRunID); err != nil {
		// A comment endpoint's 404 does not mean the story is gone.
		return fmt.Errorf("%w on story %s: %v", ticketing.ErrRunStartCommentPending, ticketID, err)
	}
	return nil
}

func (b *ShortcutBackend) postStartComment(ctx context.Context, ticketID, taskRunID string) error {
	marker := fmt.Sprintf("<!-- osmia-start:%x -->", sha256.Sum256([]byte(taskRunID)))
	endpoint := fmt.Sprintf("%s/stories/%s/comments", b.baseURL, url.PathEscape(ticketID))
	body, err := b.doGet(ctx, endpoint)
	if err != nil {
		return fmt.Errorf("listing story comments: %w", err)
	}
	var comments []struct {
		AuthorID string `json:"author_id"`
		Text     string `json:"text"`
	}
	if err := json.Unmarshal(body, &comments); err != nil {
		return fmt.Errorf("decoding story comments: %w", err)
	}
	memberID, err := b.authenticatedMemberID(ctx)
	if err != nil {
		return err
	}
	for _, existing := range comments {
		if existing.AuthorID == memberID && slices.Contains(strings.Split(existing.Text, "\n"), marker) {
			return nil
		}
	}
	return b.AddComment(ctx, ticketID, startComment+"\n\n"+marker)
}

func (b *ShortcutBackend) authenticatedMemberID(ctx context.Context) (string, error) {
	b.tokenMemberMu.Lock()
	memberID := b.tokenMemberID
	b.tokenMemberMu.Unlock()
	if memberID != "" {
		return memberID, nil
	}
	body, err := b.doGet(ctx, b.baseURL+"/member")
	if err != nil {
		return "", fmt.Errorf("fetching authenticated shortcut member: %w", err)
	}
	var member scMember
	if err := json.Unmarshal(body, &member); err != nil {
		return "", fmt.Errorf("decoding authenticated shortcut member: %w", err)
	}
	if member.ID == "" {
		return "", errors.New("authenticated shortcut member has no id")
	}
	b.tokenMemberMu.Lock()
	defer b.tokenMemberMu.Unlock()
	if b.tokenMemberID == "" {
		b.tokenMemberID = member.ID
	}
	return b.tokenMemberID, nil
}

func (b *ShortcutBackend) moveStoryInProgress(ctx context.Context, ticketID string) error {
	// Determine which in-progress state name to use for this story.
	inProgressStateName, alreadyMoved, err := b.resolveInProgressStateName(ctx, ticketID)
	if err != nil {
		return fmt.Errorf("resolving in-progress state for story %s: %w", ticketID, err)
	}
	if alreadyMoved {
		return nil
	}

	if inProgressStateName == "" {
		// Fallback: add label when no in-progress state name is configured.
		if err := b.addLabel(ctx, ticketID, "in-progress"); err != nil {
			return fmt.Errorf("adding in-progress label: %w", err)
		}
		return nil
	}

	// Resolve the in-progress state within the story's actual workflow so that
	// stories from any workflow are handled correctly.
	wf, err := b.storyWorkflow(ctx, ticketID)
	if err != nil {
		return fmt.Errorf("resolving workflow for story %s: %w", ticketID, err)
	}
	stateID, err := findStateInWorkflow(wf, inProgressStateName)
	if err != nil {
		return fmt.Errorf("finding in-progress state in workflow %q: %w", wf.Name, err)
	}

	storyURL := fmt.Sprintf("%s/stories/%s", b.baseURL, ticketID)
	if err := b.doPut(ctx, storyURL, map[string]int64{"workflow_state_id": stateID}); err != nil {
		return fmt.Errorf("transitioning story %s to in-progress state: %w", ticketID, err)
	}
	return nil
}

// MarkComplete posts a summary comment and transitions the story to the first
// done-type state in its workflow.
func (b *ShortcutBackend) MarkComplete(ctx context.Context, ticketID string, result engine.TaskResult) error {
	comment := fmt.Sprintf("✅ Task completed successfully.\n\n**Summary:** %s", result.Summary)
	if result.MergeRequestURL != "" {
		comment += fmt.Sprintf("\n**Merge Request:** %s", result.MergeRequestURL)
	}
	if result.CostEstimateUSD > 0 {
		comment += fmt.Sprintf("\n**Cost:** $%.4f", result.CostEstimateUSD)
	}
	if result.TokenUsage != nil {
		comment += fmt.Sprintf("\n**Tokens:** %d in / %d out", result.TokenUsage.InputTokens, result.TokenUsage.OutputTokens)
	}
	if err := b.AddComment(ctx, ticketID, comment); err != nil {
		return fmt.Errorf("adding completion comment: %w", err)
	}

	wf, err := b.storyWorkflow(ctx, ticketID)
	if err != nil {
		return fmt.Errorf("resolving workflow for story %s: %w", ticketID, err)
	}
	var doneStateID int64
	if b.completedStateName != "" {
		doneStateID, err = findStateInWorkflow(wf, b.completedStateName)
		if err != nil {
			return fmt.Errorf("finding completed state %q in workflow %q: %w", b.completedStateName, wf.Name, err)
		}
	} else {
		doneStateID, err = findDoneStateInWorkflow(wf)
		if err != nil {
			return fmt.Errorf("finding done state in workflow %q: %w", wf.Name, err)
		}
	}

	storyURL := fmt.Sprintf("%s/stories/%s", b.baseURL, ticketID)
	if err := b.doPut(ctx, storyURL, map[string]int64{"workflow_state_id": doneStateID}); err != nil {
		return fmt.Errorf("marking story %s as done: %w", ticketID, err)
	}
	return nil
}

// MarkFailed adds a "osmia-failed" label and posts the failure reason
// as a comment.
func (b *ShortcutBackend) MarkFailed(ctx context.Context, ticketID string, reason string) error {
	if err := b.addLabel(ctx, ticketID, "osmia-failed"); err != nil {
		return fmt.Errorf("adding failed label: %w", err)
	}
	comment := fmt.Sprintf("Task failed.\n\n**Reason:** %s", reason)
	if err := b.AddComment(ctx, ticketID, comment); err != nil {
		return fmt.Errorf("adding failure comment: %w", err)
	}
	return nil
}

// AddComment posts a comment on the given story.
func (b *ShortcutBackend) AddComment(ctx context.Context, ticketID string, comment string) error {
	url := fmt.Sprintf("%s/stories/%s/comments", b.baseURL, ticketID)
	payload := map[string]string{"text": comment}
	if _, err := b.doPost(ctx, url, payload); err != nil {
		return fmt.Errorf("adding comment to ticket %s: %w", ticketID, err)
	}
	return nil
}

// Name returns the backend identifier.
func (b *ShortcutBackend) Name() string {
	return backendName
}

// InterfaceVersion returns the ticketing interface version implemented.
func (b *ShortcutBackend) InterfaceVersion() int {
	return ticketing.InterfaceVersion
}

// addLabel adds a single label to a story.
func (b *ShortcutBackend) addLabel(ctx context.Context, ticketID string, label string) error {
	url := fmt.Sprintf("%s/stories/%s/labels", b.baseURL, ticketID)
	payload := map[string]string{"name": label}
	if _, err := b.doPost(ctx, url, payload); err != nil {
		return fmt.Errorf("adding label %q to story %s: %w", label, ticketID, err)
	}
	return nil
}

// doGet performs a GET request and returns the response body.
func (b *ShortcutBackend) doGet(ctx context.Context, url string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("creating request: %w", err)
	}
	b.setAuthHeaders(req)

	resp, err := b.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("executing request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, ticketing.HTTPStatusError(resp.StatusCode)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("reading response body: %w", err)
	}
	return body, nil
}

// doPost performs a POST request with a JSON body and returns the response body.
func (b *ShortcutBackend) doPost(ctx context.Context, url string, payload any) ([]byte, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshalling payload: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("creating request: %w", err)
	}
	b.setAuthHeaders(req)
	req.Header.Set("Content-Type", "application/json")

	resp, err := b.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("executing request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, ticketing.HTTPStatusError(resp.StatusCode)
	}

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("reading response body: %w", err)
	}
	return respBody, nil
}

// doPut performs a PUT request with a JSON body.
func (b *ShortcutBackend) doPut(ctx context.Context, url string, payload any) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshalling payload: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPut, url, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("creating request: %w", err)
	}
	b.setAuthHeaders(req)
	req.Header.Set("Content-Type", "application/json")

	resp, err := b.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("executing request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return ticketing.HTTPStatusError(resp.StatusCode)
	}
	return nil
}

// setAuthHeaders adds the Shortcut authorisation header to a request.
func (b *ShortcutBackend) setAuthHeaders(req *http.Request) {
	req.Header.Set("Shortcut-Token", b.token)
	req.Header.Set("Content-Type", "application/json")
}

// repoURLFromLinks returns the first of a story's external links that points
// at a GitHub or GitLab repository, reduced to the repository URL.
//
// Stories often carry other links too (design docs, Notion pages, dashboards),
// in any order. Taking the first link regardless of what it was made Osmia try
// to clone a document as a repository. A link into a repository, such as a
// merge request, file or branch, is reduced to the repository it belongs to.
// It returns "" when no link qualifies, so the controller falls back to the
// description and then to asking a person.
func repoURLFromLinks(links []string) string {
	for _, link := range links {
		if repoURL := repoURLFromLink(strings.TrimSpace(link)); repoURL != "" {
			return repoURL
		}
	}
	return ""
}

// githubReservedOwners are first path segments on github.com that are site
// pages rather than an owner, so a link under them is never a repository.
var githubReservedOwners = map[string]struct{}{
	"about": {}, "account": {}, "apps": {}, "codespaces": {}, "collections": {},
	"dashboard": {}, "enterprise": {}, "explore": {}, "features": {}, "issues": {},
	"login": {}, "logout": {}, "marketplace": {}, "new": {}, "notifications": {},
	"organizations": {}, "orgs": {}, "pricing": {}, "pulls": {}, "search": {},
	"security": {}, "settings": {}, "site": {}, "sponsors": {}, "topics": {},
	"users": {},
}

// gitlabReservedRoots are first path segments on gitlab.com that are site,
// group or user pages rather than a namespace, so a link under them is never
// a project.
var gitlabReservedRoots = map[string]struct{}{
	"-": {}, "admin": {}, "api": {}, "dashboard": {}, "explore": {}, "groups": {},
	"help": {}, "projects": {}, "search": {}, "snippets": {}, "users": {},
}

// repoURLFromLink reduces a single GitHub or GitLab link to its repository
// URL, or returns "" if the link is not into a repository on either host.
//
// Site pages (settings, group pages, the marketplace and similar) are
// rejected by their first path segment. A GitLab link to a subgroup, such as
// gitlab.com/org/team, cannot be told apart from a project without calling
// the API, so it is accepted; cloning it then fails rather than working on
// the wrong repository.
func repoURLFromLink(link string) string {
	u, err := url.Parse(link)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") {
		return ""
	}

	path := strings.Trim(u.Path, "/")
	switch strings.ToLower(u.Host) {
	case "github.com":
		// github.com/{owner}/{repo}[/pull/1, /tree/main, ...]
		parts := strings.Split(path, "/")
		if len(parts) < 2 || parts[0] == "" || parts[1] == "" {
			return ""
		}
		if _, reserved := githubReservedOwners[strings.ToLower(parts[0])]; reserved {
			return ""
		}
		path = parts[0] + "/" + parts[1]
	case "gitlab.com":
		// gitlab.com/{group}[/{subgroup}...]/{project}[/-/merge_requests/1, ...]
		root, _, _ := strings.Cut(path, "/")
		if _, reserved := gitlabReservedRoots[strings.ToLower(root)]; reserved {
			return ""
		}
		if i := strings.Index(path, "/-/"); i >= 0 {
			path = path[:i]
		}
		if !strings.Contains(path, "/") {
			return ""
		}
	default:
		return ""
	}

	path = strings.TrimSuffix(path, ".git")
	return u.Scheme + "://" + u.Host + "/" + path
}
