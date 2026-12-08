# Ticketing backend interface

!!! info "Interface version: 1"
    All ticketing backends must implement the `Handshake` RPC with `interface_version: 1`.

## Overview

The ticketing backend is the primary input source for Osmia. It polls an issue tracker for tickets ready to be processed, manages their lifecycle state transitions (in-progress, complete, failed), and posts progress comments. The controller calls `PollReadyTickets` on every reconciliation cycle to discover new work.

## Interface summary

| Property | Value |
|---|---|
| Proto definition | `proto/ticketing.proto` |
| Go interface | `pkg/plugin/ticketing/ticketing.go` |
| Interface version | `1` |
| Role in lifecycle | Entry point: the controller calls `PollReadyTickets` every poll interval |
| Criticality | Critical: the controller cannot operate without a ticketing backend |

## Go interface

```go
type Backend interface {
    PollReadyTickets(ctx context.Context) ([]Ticket, error)
    MarkInProgress(ctx context.Context, ticketID string) error
    MarkComplete(ctx context.Context, ticketID string, result engine.TaskResult) error
    MarkFailed(ctx context.Context, ticketID string, reason string) error
    AddComment(ctx context.Context, ticketID string, comment string) error
    Name() string
    InterfaceVersion() int
}
```

## Ticket struct

The `Ticket` struct is a unit of work from an external issue tracker:

```go
type Ticket struct {
    ID          string            // Unique identifier (e.g. issue number or Jira key).
    Title       string            // Short summary of the task.
    Description string            // Full task description (used as agent prompt input).
    TicketType  string            // Task category (e.g. "bug", "enhancement", "refactor").
    Labels      []string          // Labels or tags from the source system.
    RepoURL     string            // Repository the agent should work on.
    ExternalURL string            // Link back to the original issue for humans.
    Raw         map[string]any    // Unstructured data from the source system.
}
```

Backends can pass arbitrary metadata from the source system through the `Raw` field. Engines and other plugins can inspect `Raw` for backend-specific fields (e.g. Jira priority, custom fields).

## RPC methods

### Handshake

Version negotiation called once at plugin startup. The controller verifies that the plugin implements a compatible interface version before using it.

```protobuf
rpc Handshake(HandshakeRequest) returns (HandshakeResponse);
```

### PollReadyTickets

Retrieves tickets that are ready for processing. The controller calls this on every reconciliation cycle (default: every 30 seconds).

```protobuf
rpc PollReadyTickets(PollReadyTicketsRequest) returns (PollReadyTicketsResponse);

message PollReadyTicketsRequest {
  repeated string labels = 1;    // Filter tickets by these labels.
  int32 max_results = 2;         // Maximum number of tickets to return.
}

message PollReadyTicketsResponse {
  repeated Ticket tickets = 1;
}
```

**Implementation guidance:**

- Return only tickets in a "ready" state (e.g., open issues with the `osmia` label that have not already been picked up).
- Respect `max_results` so a large backlog does not overwhelm the controller.
- The controller handles deduplication via idempotency keys, but filtering out in-progress tickets at the source is cheaper and saves API calls.
- Consider caching the last poll result to avoid redundant API requests when the source system has not changed.

### MarkInProgress

Transitions a ticket to in-progress state. Called after the controller creates a TaskRun and launches a K8s Job.

```protobuf
rpc MarkInProgress(MarkInProgressRequest) returns (MarkInProgressResponse);

message MarkInProgressRequest {
  string ticket_id = 1;
}
```

**Implementation guidance:**

- Typically this adds a label (e.g., `in-progress`) or moves the ticket to a "doing" column/status.
- This operation must be idempotent: calling it twice for the same ticket must not fail or have side effects.
- Remove the trigger label (e.g., `osmia`) if appropriate, so the ticket is not picked up again on the next poll.

### MarkComplete

Transitions a ticket to complete with the task result. Called when the agent job finishes successfully.

```protobuf
rpc MarkComplete(MarkCompleteRequest) returns (MarkCompleteResponse);

message MarkCompleteRequest {
  string ticket_id = 1;
  TaskResult result = 2;
}
```

The `TaskResult` message includes:

| Field | Type | Description |
|---|---|---|
| `success` | `bool` | Whether the task completed successfully |
| `merge_request_url` | `string` | URL of the created pull request (may be empty) |
| `branch_name` | `string` | The branch containing the agent's changes |
| `summary` | `string` | Human-readable summary of what was done |
| `token_usage` | `TokenUsage` | Input and output token counts |
| `cost_estimate_usd` | `double` | Estimated cost in US dollars |
| `exit_code` | `int32` | 0=success, 1=agent failure, 2=guard rail blocked |

**Implementation guidance:**

- Post a summary comment with a link to the PR before closing the ticket, so people can find the result.
- The `merge_request_url` may be empty if the engine did not create a PR (e.g., the task was a linting fix committed directly, or the quality gate blocked PR creation).
- Include cost and token usage in the comment if your organisation tracks AI spend.

### MarkFailed

Transitions a ticket to failed state. Called when the agent job fails and retries are exhausted.

```protobuf
rpc MarkFailed(MarkFailedRequest) returns (MarkFailedResponse);

message MarkFailedRequest {
  string ticket_id = 1;
  string reason = 2;
}
```

**Implementation guidance:**

- Post the failure reason as a comment on the ticket so people can investigate.
- Consider adding a label (e.g., `osmia-failed`) rather than closing the ticket, so it can be retried manually by re-adding the trigger label.
- Include enough context in the reason for a person to understand what went wrong without reading controller logs.

### AddComment

Posts a progress comment on the ticket. Called during long-running tasks so people can see progress.

```protobuf
rpc AddComment(AddCommentRequest) returns (AddCommentResponse);

message AddCommentRequest {
  string ticket_id = 1;
  string comment = 2;
}
```

**Implementation guidance:**

- Keep comments short and useful. Do not flood the ticket with low-value updates.
- Consider formatting comments with markdown (most issue trackers support it).
- This method is fire-and-forget. Errors are logged but do not block the controller.

## Built-in: GitHub Issues

The GitHub Issues backend (`pkg/plugin/ticketing/github/`) polls GitHub Issues via the GitHub REST API.

### Configuration

```yaml
config:
  ticketing:
    backend: github
    config:
      owner: "your-org"
      repo: "your-repo"
      labels:
        - "osmia"
      token_secret: "osmia-github-token"
```

### Behaviour

| Method | GitHub action |
|---|---|
| `PollReadyTickets` | `GET /repos/{owner}/{repo}/issues?labels=osmia&state=open` |
| `MarkInProgress` | Adds the `osmia-in-progress` label, removes the `osmia` label |
| `MarkComplete` | Posts a comment with the PR link and summary, then closes the issue |
| `MarkFailed` | Posts a comment with the failure reason, adds the `osmia-failed` label |
| `AddComment` | `POST /repos/{owner}/{repo}/issues/{number}/comments` |

### Required permissions

The GitHub personal access token (or GitHub App installation token) needs these scopes:

| Scope | Reason |
|---|---|
| `repo` | Read/write access to repository contents (for agent work) |
| `issues` | Read/write access to issues (for polling and lifecycle management) |
| `pull_requests` | Create pull requests (used by the SCM backend, not the ticketing backend directly) |

For production deployments, prefer GitHub App installation tokens (1-hour expiry, scoped to specific repositories) over long-lived personal access tokens.

## Built-in: Shortcut

The Shortcut backend (`pkg/plugin/ticketing/shortcut/`) polls Shortcut stories via the Shortcut REST API v3.

### Configuration

```yaml
config:
  ticketing:
    backend: shortcut
    config:
      token_secret: "osmia-shortcut-token"
      workflow_state_name: "Ready for Development"
      in_progress_state_name: "In Development"
      completed_state_name: "Ready for Review"     # optional
      owner_mention_name: "osmia"
      failure_owner: "@pat"                      # optional, accepts a member UUID too
      failure_state_name: "Needs a person"       # optional
      labels:                                      # optional
        - "team-a"
      exclude_labels:
        - "osmia-failed"
```

When `labels` is set, a story is taken only if it carries every listed label, named exactly as written in Shortcut; `exclude_labels` still applies after it. A blank entry would match no story, so it is refused at start-up. To run several instances against one workspace, give each its own label; a story carrying two instances' labels is taken by both. An instance without `labels` still takes every story, labelled ones included, so the split holds only if every instance polling the same state and owner has a label of its own. The Shortcut webhook (`webhook.shortcut`) applies the same label filters as polling.

For workspaces with multiple workflows, use the `workflows` array instead of the flat state name keys (see the [Configuration reference](../getting-started/configuration.md#shortcut)).

### Behaviour

| Method | Shortcut action |
|---|---|
| `PollReadyTickets` | Lists stories in the configured trigger state, optionally filtered by assignee and by required labels |
| `MarkInProgress` | Moves the story to `in_progress_state_name` |
| `MarkComplete` | Posts a comment with the PR link, summary, cost, and token usage; moves the story to `completed_state_name` (or the first done-type state if not configured) |
| `MarkFailed` | Adds `osmia-failed` and comments with the failure reason. With either failure option set, removes the Osmia bot, adds `failure_owner` if set, and moves the story to `failure_state_name` if set |
| `AddComment` | `POST /api/v3/stories/{id}/comments` |

At start-up, Osmia checks that `failure_state_name` exists in every workflow containing a configured trigger state. At handback, it resolves the state in the story’s current workflow before changing the story. Either failure option requires `owner_mention_name` to name the Osmia bot. Osmia removes that member and preserves other owners.

Osmia adds the failure label and applies the configured handback before posting the story comment. That comment includes any available agent, continuation or code review summary. After recording the failure on the ticket, Osmia sends the short failure reason to configured notification channels. Slack uses the run’s thread when available and posts a channel message when there is no thread.

### Required permissions

The Shortcut API token needs member-level access. No special scopes are required beyond what the default member role provides. The token can read and update stories and post comments.

---

## Built-in: Linear

The Linear backend (`pkg/plugin/ticketing/linear/`) polls Linear issues via the Linear GraphQL API.

### Configuration

```yaml
config:
  ticketing:
    backend: linear
    config:
      token_secret: "osmia-linear-token"
      team_id: "YOUR_TEAM_UUID"
      state_filter: "Todo"
      labels:
        - "osmia"
      exclude_labels:
        - "in-progress"
        - "osmia-failed"
      completed_state_name: "In Review"           # optional
```

`completed_state_name` is the state `MarkComplete` moves issues to, such as "In Review". The default is the team's first "completed" state in board order. If the team has no state with that name, `MarkComplete` fails and leaves the issue unchanged.

### Behaviour

| Method | Linear action |
|---|---|
| `PollReadyTickets` | GraphQL `issues` query filtered by team, state name, and labels |
| `MarkInProgress` | Adds the `in-progress` label to the issue |
| `MarkComplete` | Moves the issue to `completed_state_name` (default: the first completed state), then comments with the PR link and summary |
| `MarkFailed` | Adds the `osmia-failed` label; posts a comment with the failure reason |
| `AddComment` | `commentCreate` GraphQL mutation |

### Required permissions

The Linear API key needs read and write access to issues and comments in the target team. Create a key under **Settings → API → Personal API keys**. For service accounts, use a team-scoped API key under **Settings → API → OAuth applications**.

---

## Built-in: Local

The local backend (`pkg/plugin/ticketing/local/`) stores tickets in a local SQLite database and is meant for local development, demos and evaluation runs where you want durable ticket lifecycle state without depending on GitHub, Linear or Shortcut.

### Configuration

```yaml
config:
  ticketing:
    backend: local
    config:
      store_path: "/data/local-ticketing.db"
      seed_file: "/data/tasks.yaml"   # optional one-time import
```

### Behaviour

| Method | Local action |
|---|---|
| `PollReadyTickets` | Reads `To do` tickets whose last run is idle, ordered by creation time |
| `MarkInProgress` | Moves the ticket to `In progress`, marks the current run as active, and records an audit event |
| `MarkComplete` | Persists the full task result, adds a system comment, and moves the ticket to `Done` |
| `MarkFailed` | Persists the failure reason, adds a system comment, and records the last run as failed without changing the tracker-facing board column |
| `AddComment` | Persists a durable comment on the ticket |

### Local admin surface

When the local backend is enabled, Osmia serves an embedded frontend on its own local UI listener. By default it binds to `http://127.0.0.1:8082/`; override this with the `-local-ui-addr` flag if needed. The UI can:

- list local tickets and inspect their state
- present a generic local board with `To do`, `In progress`, and `Done` columns
- show the persisted comment stream
- create new local tickets
- add operator comments
- reset a completed ticket or a failed run back to `To do`

The optional `seed_file` is bootstrap input only. It is imported once when the backend starts and does not remain the source of truth after import.

The legacy `ticketing.config.task_file` key is no longer supported. Use `ticketing.backend: local`, set `ticketing.config.store_path` to the SQLite database path, and optionally set `ticketing.config.seed_file` when you want to bootstrap local tickets from YAML.

---

## Writing a custom ticketing backend

See the [Writing a Plugin](writing-a-plugin.md) guide for complete examples in Go, Python and TypeScript. Key design points:

### Idempotency

All state transition methods (`MarkInProgress`, `MarkComplete`, `MarkFailed`) must be idempotent. The controller may call them more than once due to:

- Network timeouts followed by retries.
- The same ticket appearing in consecutive polls before `MarkInProgress` takes effect.
- Controller restarts during processing.

### Filtering

Return only actionable tickets from `PollReadyTickets`. The more precisely you filter, the less work the controller does. For example:

- Exclude tickets that already have an `in-progress` or `osmia-failed` label.
- Only return tickets from repositories in the allowed list (if your backend supports server-side filtering).
- Limit results to recent tickets to avoid processing stale backlog.

### Error handling

Return the matching gRPC error code:

| Code | When to use |
|---|---|
| `NOT_FOUND` | Ticket does not exist or has been deleted |
| `UNAVAILABLE` | The external API is temporarily down |
| `PERMISSION_DENIED` | Token is invalid or lacks required scopes |
| `INVALID_ARGUMENT` | Ticket ID is malformed |

### Timeouts

Respect the `context.Context` deadline. All RPCs should complete within a reasonable timeout (10–30 seconds). If your ticket source has slow API responses, implement client-side timeouts and retries within the plugin.

### Rate limiting

If your ticket source has API rate limits (e.g., GitHub's 5,000 requests/hour), implement backoff in the plugin rather than relying on the controller. Consider:

- Caching poll results for a short period.
- Exponential backoff on rate-limit responses (HTTP 429).
- Tracking remaining rate limit quota via response headers.

## Protobuf definition

The complete protobuf service is defined in `proto/ticketing.proto`:

```protobuf
service TicketingBackend {
    rpc Handshake(HandshakeRequest) returns (HandshakeResponse);
    rpc PollReadyTickets(PollReadyTicketsRequest) returns (PollReadyTicketsResponse);
    rpc MarkInProgress(MarkInProgressRequest) returns (MarkInProgressResponse);
    rpc MarkComplete(MarkCompleteRequest) returns (MarkCompleteResponse);
    rpc MarkFailed(MarkFailedRequest) returns (MarkFailedResponse);
    rpc AddComment(AddCommentRequest) returns (AddCommentResponse);
}
```

See `proto/common.proto` for the shared `Ticket`, `TaskResult`, and `HandshakeRequest`/`HandshakeResponse` message definitions.
