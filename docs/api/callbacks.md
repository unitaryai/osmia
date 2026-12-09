# Callback API reference

A task can carry a callback URL. When the run started for that task ends,
Osmia sends the run's result to that URL in one signed HTTP `POST`: its
final status, the agent's structured output (the findings), the agent's
cost and token usage, and why the run failed, if it did.

Callbacks are implemented in `internal/callback/`. The controller decides
when a run has ended and makes sure it calls back once; see
[When a callback is sent](#when-a-callback-is-sent).

!!! note "Where the callback URL comes from"
    The URL is the `CallbackURL` field of the task (`engine.Task`), recorded
    on the run when it is launched. [Review tasks](review-tasks.md) always
    carry one, given by the system that submits them. No built-in ticketing
    backend sets it.

---

## Configuration

Callbacks are configured under `callbacks` in `osmia-config.yaml`. See
[Configuration reference](../getting-started/configuration.md#callbacks).

| Configuration key | Default | Description |
|---|---|---|
| `callbacks.signing_secret` | None | Name of the Kubernetes Secret, in the controller's namespace, holding the HMAC key. Set it together with `callbacks.allowed_hosts`, or neither. |
| `callbacks.signing_secret_key` | `signing_secret` | Key within that Secret. |
| `callbacks.allowed_hosts` | None | Host names callbacks may be sent to, matched exactly and without regard to case, on any port. Set them together with `callbacks.signing_secret`, or neither. |
| `callbacks.allow_insecure_http` | `false` | Also allow `http` URLs. Only for local testing. |
| `callbacks.request_timeout_seconds` | `10` | Timeout for each request. |
| `callbacks.max_attempts` | `5` | Most requests made for one callback. |
| `callbacks.max_findings_bytes` | `1048576` | Largest structured output sent as findings. |

Setting neither `callbacks.signing_secret` nor `callbacks.allowed_hosts`
turns callbacks off: a run that asks for one has it recorded as not sent.
Setting only one of them, or naming a signing secret that is missing,
unreadable or empty, stops the controller at start-up, so a controller asked
to send callbacks never runs unable to send any.

The signing secret is read once, when the controller starts. Restart the
controller after rotating it.

---

## Request

```
POST <callback URL>
Content-Type: application/json
X-Osmia-Timestamp: 1765103400
X-Osmia-Signature: sha256=<hex digest>
```

### Payload

```json
{
  "version": 1,
  "task_id": "TICKET-42",
  "task_run_id": "tr-TICKET-42-1765103000000",
  "status": "succeeded",
  "summary": "Found two problems.",
  "findings": {"items": [{"path": "main.go", "line": 12}]},
  "usage": {"cost_usd": 0.42, "input_tokens": 15230, "output_tokens": 2210},
  "ended_at": "2026-12-07T10:30:00Z"
}
```

| Field | Type | Description |
|---|---|---|
| `version` | integer | Payload format version, currently `1`. It changes only when a field is removed or changes meaning. New fields may be added without a change, so ignore fields you do not know. |
| `task_id` | string | The task the run was started for. For a [review task](review-tasks.md), its `request_id`. |
| `task_run_id` | string | The run. A run calls back once, but a delivery can be repeated (see below), so use this to discard repeats. |
| `status` | string | `succeeded`, `failed`, `timed_out` or `cancelled`. See [Statuses](#statuses). |
| `reason` | string | Why the run failed, when Osmia recorded a reason. Omitted otherwise. |
| `summary` | string | The agent's own summary of the run, when it gave one. Omitted otherwise. |
| `findings` | any JSON value or `null` | The agent's structured output, passed through unchanged. `null` when there is none, it is not valid JSON, or it is larger than `callbacks.max_findings_bytes`. |
| `findings_error` | string | Why `findings` is `null`. Omitted when `findings` is set. |
| `workspace_scan` | object | What the scan of a `read_only` run's workspace found before the agent started. See [Workspace scan](#workspace-scan). Omitted for other runs. |
| `usage` | object | `cost_usd`, `input_tokens` and `output_tokens` from the final result of the run's latest attempt. Zero when that attempt reported no result. |
| `ended_at` | string | When the run reached its final status, in RFC 3339 format, UTC. |

The findings are whatever the agent produced as structured output, that is
the result the run's JSON schema (`engines.<engine>.json_schema`) asked for.
Osmia checks only that they are valid JSON and within the size limit; their
shape is between the task's author and the receiver. Findings are also sent
for a run that failed, when the agent produced them before it failed.

### Workspace scan

A `read_only` run, such as a [review task](review-tasks.md#what-the-run-does),
has its checkout and context repositories scanned before its agent starts.
Its callback says what the scan found:

```json
"workspace_scan": {
  "complete": false,
  "approval_blocked": true,
  "withheld_files": [
    {"path": "/context/git.example.com/acme/lib/.env", "rule": "osmia-secret-file"}
  ],
  "flagged_lines": [
    {"path": "/workspace/repo/README.md", "line": 12, "rule": "osmia-injection-override"}
  ],
  "withheld_count": 1,
  "flagged_count": 1
}
```

| Field | Type | Description |
|---|---|---|
| `complete` | boolean | `false` when a file was withheld from the agent, or the scan's result could not be read: the review did not see everything. |
| `approval_blocked` | boolean | `true` when the review is incomplete or a line aimed at the reviewer was flagged. An AI must not approve the change. |
| `withheld_files` | array | Files deleted before the agent started, each with its `path` and the `rule` that matched: `osmia-secret-file` for a file withheld for its name, otherwise the ID of the gitleaks rule that found a secret in it. Never the secret itself. |
| `flagged_lines` | array | Lines that look like instructions to the reviewer, each with its `path`, `line` and `rule`. They were left in place. |
| `withheld_count`, `flagged_count` | integer | How many there were. The lists hold as many as fit in the scan's report, about 3.5 KB; the counts are always complete. |
| `error` | string | Why the scan's result could not be read, for example because the attempt ended before the scan finished. Omitted when it was read. |

### Statuses

| Status | Meaning |
|---|---|
| `succeeded` | The run completed and the agent reported success. |
| `failed` | The agent reported that it failed, its Job failed, the watchdog stopped it, a retry could not be started, or it was rejected at an approval gate. |
| `timed_out` | The run's last attempt was stopped at its Job's active deadline. |
| `cancelled` | The run's submitter [cancelled](review-tasks.md#cancelling-a-task) it. No callback is sent for a cancelled run; the status exists so that a receiver can recognise and ignore one should it ever be reported. |

A failed attempt that is retried does not call back; only the run's final
outcome does.

---

## Verifying a callback

Every request is signed with HMAC-SHA256 under the shared secret. The signed
message is the value of `X-Osmia-Timestamp`, a full stop (`.`), and the raw
request body, byte for byte:

```
X-Osmia-Signature = "sha256=" + hex(HMAC-SHA256(secret, timestamp + "." + body))
```

To verify a callback:

1. Read the raw body before parsing it. Re-serialising parsed JSON changes
   the bytes and breaks the signature.
2. Compute the signature from `X-Osmia-Timestamp` and the raw body, and
   compare it with `X-Osmia-Signature` in constant time.
3. Reject the request if the timestamp is more than a few minutes from your
   clock. The timestamp is signed, so this stops a captured request being
   replayed later.
4. Discard a callback whose `task_run_id` you have already processed.

Each retry is signed afresh with a new timestamp; the body stays the same.

A Python receiver might verify it like this:

```python
import hashlib
import hmac
import time

MAX_AGE_SECONDS = 300


def verify(secret: bytes, timestamp: str, body: bytes, signature: str) -> bool:
    if abs(time.time() - int(timestamp)) > MAX_AGE_SECONDS:
        return False
    message = timestamp.encode() + b"." + body
    expected = "sha256=" + hmac.new(secret, message, hashlib.sha256).hexdigest()
    return hmac.compare_digest(expected, signature)
```

Test vector: with the secret `shared-secret`, the timestamp `1700000000` and
the body `{"task_run_id":"tr-1","status":"succeeded"}`, the signature is
`sha256=ed3562b2a4b89013e86922ca691f33b8a47677a3f306084b2ac5ee6bc75095e7`.

---

## Response

Answer with any `2xx` status to accept the callback. The response body is
ignored.

| Answer | What Osmia does |
|---|---|
| `2xx` | Delivered. |
| `5xx`, timeout or network error | Retries with exponential backoff (1 second, doubling, at most 30 seconds between attempts), up to `callbacks.max_attempts` requests in all. |
| Any other status, including `3xx` and `4xx` | Gives up at once. Redirects are not followed, because their target has not been checked against `callbacks.allowed_hosts`. |

---

## When a callback is sent

The controller looks for runs that have ended on every reconciliation pass,
straight after it checks the status of running Jobs, and sends their
callbacks in the background, so a slow receiver never holds up the
controller.

Before it sends anything, the controller records the callback on the run
(`TaskRun.Callback`) and saves it, so the same run never calls back twice
from one process. A receiver can still see the same callback more than once:

- when it handled a request but its answer was lost, or came after the
  request timed out, the controller retries and sends the callback again;
- when the controller stops part way through a delivery, the next controller
  to start sends that callback again.

Receivers should discard repeats by `task_run_id`.

A callback is not sent, and the reason is logged and recorded on the run,
when:

- callbacks are not configured;
- the URL is not `https` (or `http` with `callbacks.allow_insecure_http`), has
  credentials in it, or its host is not in `callbacks.allowed_hosts`.

A callback that is refused or not delivered never changes the run's own
outcome. Delivery outcomes are counted by the
`osmia_callback_deliveries_total` metric, labelled `outcome` with
`delivered`, `failed` or `not_sent`.

### Restricting where callbacks go

Whoever sets a task's callback URL decides where the controller sends a
signed request. `callbacks.allowed_hosts` is what stops that being used to
reach other services, such as cloud metadata endpoints or services inside the
cluster. List only the hosts that receive callbacks. The allow list matches
host names, not the addresses they resolve to, so list only names whose DNS
you control.
