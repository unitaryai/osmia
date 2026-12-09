# Review task API reference

A review task asks Osmia to review a repository at a given commit or ref,
without a ticketing system involved. Any external system can submit one, for
example a CI pipeline or a merge request bot. Osmia checks the repository
out read-only, runs the agent with the review instructions it was given, and
sends the result to the callback URL the task carried.

The endpoint is implemented in `internal/webhook/reviewtask.go`; the run is
started by `SubmitReviewTask` in `internal/controller/review.go`. A task the
submitter no longer needs can be [cancelled](#cancelling-a-task); that is
served by `internal/webhook/reviewtask_cancel.go` and
`internal/controller/reviewcancel.go`.

---

## Enabling the endpoint

The endpoint is served by the [webhook server](webhooks.md), next to the
`/webhooks/*` routes, because that is the server an external system can
already reach. It is off by default: when `review_tasks.enabled` is not
`true`, the route does not exist, and the webhook server answers `404`
with a plain-text body.

Review tasks send their results through [callbacks](callbacks.md), so
callbacks must be configured too. A minimal configuration:

```yaml
webhook:
  enabled: true

guardrails:
  allowed_repos:
    - "https://git.example.com/acme/*"

callbacks:
  signing_secret: "osmia-callbacks"
  allowed_hosts:
    - "hooks.example.com"

review_tasks:
  enabled: true
  signing_secret: "osmia-review-tasks"
  allowed_engines:
    - "claude-code"
  allowed_models:
    - "claude-sonnet-4-5"
```

| Configuration key | Default | Description |
|---|---|---|
| `review_tasks.enabled` | `false` | Registers the endpoint. Requires `webhook.enabled`, `callbacks.signing_secret`, `callbacks.allowed_hosts` and `guardrails.allowed_repos`. |
| `review_tasks.signing_secret` | None | Name of the Kubernetes Secret, in the controller's namespace, holding the HMAC key requests are signed with. Required when enabled. |
| `review_tasks.signing_secret_key` | `signing_secret` | Key within that Secret. |
| `review_tasks.replay_window_seconds` | `300` | How far, in either direction, a request's timestamp may be from the controller's clock. |
| `review_tasks.allowed_engines` | None | Engines a review task may ask for. Required when enabled. |
| `review_tasks.default_engine` | First allowed engine | Engine used when a task names none. Must be in `allowed_engines`. |
| `review_tasks.allowed_models` | None | Models a review task may ask for. When empty, a task may not choose a model. |
| `review_tasks.allowed_plugin_profiles` | None | Claude Code plugin profiles a review task may choose with an `osmia-plugins:<profile>` label. When empty, a task may not choose one and runs with the default plugins only. |
| `review_tasks.allowed_context_repos` | None | Repositories a review task may ask to have mounted read-only as [context](#context-repositories), as patterns in the syntax of `guardrails.allowed_repos`. When empty, a task may not ask for any. |
| `review_tasks.context_repo_clone.image` | The agent's image | Image of the init containers that fetch context repositories. It needs `/bin/sh` and git 2.30 or later. When unset, each attempt uses the image of the engine it runs on, so after a fallback to an engine whose image lacks them the attempt fails to start; set it to an image you know has them if review tasks may fall back. |
| `review_tasks.context_repo_clone.token_secret` | None | Name of the Kubernetes Secret, in the agents' namespace, holding a token with read access to the context repositories. Only the init containers get it. When unset, context repositories are fetched without credentials. |
| `review_tasks.context_repo_clone.token_secret_key` | `token` | Key within that Secret. |
| `review_tasks.context_repo_clone.token_host` | None | The host, with its port if it has one, the token is for, such as `git.example.com`. Required with `token_secret`. Only context repositories on this host get the token, and git is configured to answer credential requests for this host only, so a repository elsewhere or a redirect to another host never receives it. |
| `review_tasks.context_repo_clone.username` | `x-access-token` | User name sent with the token. GitHub and GitLab accept any user name with an access token; use `oauth2` for a GitLab OAuth token. |
| `review_tasks.workspace_scan.image` | `ghcr.io/gitleaks/gitleaks:v8.30.0` | Image of the init containers that check the repository out and [scan the workspace](#what-the-run-does). It needs `/bin/sh`, git 2.30 or later, gitleaks 8.30 or a later 8.x release, `find`, `xargs`, `awk` and `sort`; the official gitleaks image has them. The secret scan's rules are those of gitleaks 8.30.0 whatever the image's version. Pin it by digest in production. |

`guardrails.allowed_repos` must be set when review tasks are enabled: an
empty list allows every repository, and a review run can reach every
repository the deployment's SCM credentials can; see
[What the signing key grants](#what-the-signing-key-grants).

The signing secret is read once, when the controller starts. A secret that
is missing, unreadable or empty stops the controller at start-up. Restart the
controller after rotating it. Use a different secret from the callbacks
secret, so that a receiver that can verify callbacks cannot also submit
tasks.

Create the Secret in the namespace the controller runs in:

```bash
kubectl create secret generic osmia-review-tasks \
  --namespace osmia \
  --from-literal=signing_secret="$(openssl rand -hex 32)"
```

---

## Request

```
POST /api/v1/review-tasks
Content-Type: application/json
X-Osmia-Timestamp: 1700000000
X-Osmia-Signature: sha256=<hex digest>
```

```json
{
  "request_id": "pipeline-8812-review",
  "repo_url": "https://git.example.com/acme/app.git",
  "checkout_ref": "4f2a9c1e0b7d3a5f6e8c9d0a1b2c3d4e5f6a7b8c",
  "title": "Review of the login change",
  "prompt": "Review the changes in this commit for security problems. Report each finding with its file and line.",
  "engine": "claude-code",
  "model": "claude-sonnet-4-5",
  "context_repos": [
    {
      "repo_url": "https://git.example.com/acme/shared-lib.git",
      "ref": "main",
      "paths": ["api/schema.proto", "docs"]
    }
  ],
  "callback_url": "https://hooks.example.com/reviews",
  "labels": ["team:platform"]
}
```

| Field | Type | Required | Description |
|---|---|---|---|
| `request_id` | string | Yes | Your idempotency key for this task; see [Idempotency](#idempotency). 1 to 128 characters: letters, digits, `.`, `_`, `:` and `-`, starting with a letter or digit. It is reported back as the callback's `task_id`. |
| `repo_url` | string | Yes | The repository, as an `https` URL without credentials, query or fragment. It must match `guardrails.allowed_repos`, which must be set when review tasks are enabled. |
| `checkout_ref` | string | Yes | The commit or ref to review: a full 40- or 64-character commit ID, a branch name, or a ref such as `refs/merge-requests/12/head`. Abbreviated commit IDs cannot be fetched and are refused. |
| `base_ref` | string | No | The full 40-character, lower-case commit ID the change is based on, such as GitLab's `diff_refs.base_sha`. When set, the agent also gets the [review diff](#review-diff). Branch names and other refs are refused. |
| `title` | string | No | A short title for the task, at most 256 characters. Defaults to `Review <checkout_ref>`. |
| `prompt` | string | Yes | The review instructions, at most 64 KiB. They become the task's description. |
| `engine` | string | No | The engine to run. Must be in `review_tasks.allowed_engines` and registered with the controller. Defaults to `review_tasks.default_engine`. |
| `model` | string | No | The model to run, for this task only. Must be in `review_tasks.allowed_models`, and the engine must support choosing a model (currently `claude-code`). Defaults to the engine's own. |
| `context_repos` | array of objects | No | At most 10 other repositories to mount read-only for the agent to read; see [Context repositories](#context-repositories). |
| `callback_url` | string | Yes | Where the result is sent when the run ends. It must be allowed by the [callbacks policy](callbacks.md#restricting-where-callbacks-go), or the task is refused. |
| `labels` | array of strings | No | At most 20 labels, each at most 100 characters of letters, digits, `.`, `_`, `:`, `/`, `=` and `-`. They are given to the engine as a ticket's labels would be. A label `osmia-plugins:<profile>` chooses a Claude Code plugin profile, and is refused unless the profile is in `review_tasks.allowed_plugin_profiles`. |

Unknown fields are refused, so a misspelt field is reported rather than
ignored. The body may be at most 1 MiB.

A review task cannot request secrets. A prompt with an `osmia:secrets` block,
or a label of the form `osmia:secret:<ENV_NAME>=<URI>`, is refused with
`400`, whether or not the
[secret resolver](../getting-started/configuration.md#secret-resolver) is
configured. A review agent only reads code, and its output goes back to the
submitter, so resolving secrets for it would let anyone holding the signing
key read them.

### Review diff

When a task sets `base_ref`, the checkout init container also fetches that
commit and writes the diff from it to `checkout_ref`, as a unified diff, to
`/workspace/review.diff`, before it deletes the git metadata. The agent is
told to read it first. Use the merge request's base commit (GitLab's
`diff_refs.base_sha`, or the merge base on GitHub) so the diff holds only
the change under review. Without `base_ref` no diff is written and the agent
reviews the checkout as it is.

`base_ref` must be a full commit ID, so it can never reach git as an option
or a refspec, and the repository's server must allow fetching a commit by
its ID, as GitHub and GitLab do. The diff runs with no external diff or
text conversion driver, so a `.gitattributes` in the change cannot run one.
Files named like secret files (`.env`, `*.pem`, `id_rsa` and the like) are
left out of it, as they are removed from the checkout. The workspace scan
covers the diff like any other file: a secret in it removes the whole diff
and marks the review incomplete, and a line aimed at the reviewer is
flagged, both reported in the callback's
[`workspace_scan`](callbacks.md#workspace-scan).

### Context repositories

Each entry of `context_repos` names a repository, or parts of one, for the
agent to read next to the one under review: a library it uses, or a service
that uses it.

| Field | Type | Required | Description |
|---|---|---|---|
| `repo_url` | string | Yes | The repository, as an `https` URL without credentials, query or fragment. It must match `review_tasks.allowed_context_repos`; `guardrails.allowed_repos` does not apply. Two entries may not resolve to the same mount directory (see below): `acme/lib`, `acme//lib`, `acme/./lib` and `acme/lib.git` all do. A `.git` segment other than a trailing one is refused. |
| `ref` | string | No | The branch, tag or full commit ID to read, at most 255 characters of letters, digits, `.`, `_`, `/` and `-`, starting with a letter or digit, that git accepts as a ref name: no empty component, no component starting with `.` or ending in `.lock`, no `..` and no trailing `.`. Defaults to the repository's default branch. |
| `paths` | array of strings | Yes | 1 to 50 files or directories to check out, relative to the repository's root, each at most 256 characters of letters, digits, `.`, `_`, `-` and `/`, without `.` or `..` segments. Nothing outside them is checked out. |

Before the agent starts, one init container per repository does a shallow
fetch of `ref`, checks out only `paths`, then deletes its `.git` directory.
The fetch asks the server to leave out file contents until the checkout
needs them, so a server that supports partial fetches sends only those of
`paths`; one that does not sends them all, but nothing outside `paths` is
checked out. The agent finds each repository, read-only, at
`/context/<host>/<path>`, where `<host>/<path>` comes from `repo_url` without
a trailing `.git`: `https://git.example.com/acme/shared-lib.git` is at
`/context/git.example.com/acme/shared-lib`. The agent's environment variable
`OSMIA_CONTEXT_REPOS_DIR` holds `/context`. The read-only instructions every
engine gives the agent list each mounted repository, with its directory, ref
and paths, so the prompt need only say why they are there.

A repository may be mounted inside another's directory, for example
`https://git.example.com/acme/lib/sub` inside `https://git.example.com/acme/lib`,
only if the paths they check out do not overlap: `lib` with `paths: ["sub"]`
and `lib/sub` with any paths is refused with `400`, since both would write
below `/context/git.example.com/acme/lib/sub`.

The token in `review_tasks.context_repo_clone.token_secret` is given only to
the clone init containers of repositories on
`review_tasks.context_repo_clone.token_host`, and git in them sends it to
that host only; repositories on other hosts are fetched without credentials.
The fetches do not follow HTTP redirects, so `repo_url` must be the
repository's final, canonical URL: a renamed or moved repository whose old
URL redirects fails to fetch rather than being followed.
The agent's container gets no environment variable or volume carrying it.
A Job in which any other container, including an init container or native sidecar, would get that Secret
through `env` or `envFrom`, or which has a `secret` or `projected` volume
holding it, is refused, so use a Secret of its own: not, for example, one an
engine reads its own credentials from. The init containers run as a
non-root user, with no privileges and a read-only root filesystem, each
requesting 100m CPU and 128 MiB of memory, limited to 1 CPU and 512 MiB,
and write to a scratch volume with a 1 GiB size limit. The kubelet evicts
the pod once it sees the volume above that, so it is not a hard limit on
what a clone writes. A repository or ref that cannot be fetched fails the
init container, so the agent never starts and the attempt fails like any
other; a path that does not exist at `ref` is simply absent.

Context repositories, like every review task, need the Kubernetes job
builder or the sandbox builder; on the local Docker backend a review task is
refused with `400`. Every attempt checks them against the current
`review_tasks.allowed_context_repos`, so a retry or fallback after the list
changed, for example across a controller restart, fails the run rather than
fetch a repository the list no longer names.

---

## Signing a request

Requests are signed exactly as Osmia signs its [callbacks](callbacks.md),
with HMAC-SHA256 under the review task secret. The signed message is the
value of `X-Osmia-Timestamp` (the current Unix time in seconds), a full stop
(`.`), and the raw request body, byte for byte:

```
X-Osmia-Signature = "sha256=" + hex(HMAC-SHA256(secret, timestamp + "." + body))
```

Sign the bytes you send. Serialising the JSON again after signing, even
with different spacing, breaks the signature. Osmia refuses a request whose
timestamp is more than `review_tasks.replay_window_seconds` from its clock in
either direction, so sign each request just before sending it, and keep your
clock in sync.

Test vector: with the secret `shared-secret`, the timestamp `1700000000` and
the body

```json
{"request_id":"req-1","repo_url":"https://git.example.com/acme/app.git","checkout_ref":"refs/heads/main","prompt":"Review this change.","callback_url":"https://hooks.example.com/reviews"}
```

the signature is
`sha256=7b43aa95852aab1d9635eba25a21c777e0e500869fb33cbcee644078b29db173`.

A Python sender might look like this:

```python
import hashlib
import hmac
import json
import time
import urllib.request


def submit_review_task(endpoint: str, secret: bytes, task: dict) -> dict:
    body = json.dumps(task).encode()
    timestamp = str(int(time.time()))
    digest = hmac.new(secret, timestamp.encode() + b"." + body, hashlib.sha256).hexdigest()
    request = urllib.request.Request(
        endpoint,
        data=body,
        method="POST",
        headers={
            "Content-Type": "application/json",
            "X-Osmia-Timestamp": timestamp,
            "X-Osmia-Signature": "sha256=" + digest,
        },
    )
    with urllib.request.urlopen(request) as response:
        return json.load(response)
```

The same from a shell, with `curl` and `openssl`:

```bash
body='{"request_id":"req-1","repo_url":"https://git.example.com/acme/app.git","checkout_ref":"refs/heads/main","prompt":"Review this change.","callback_url":"https://hooks.example.com/reviews"}'
timestamp=$(date +%s)
signature=$(printf '%s.%s' "$timestamp" "$body" | openssl dgst -sha256 -hmac "$REVIEW_TASK_SECRET" | sed 's/^.* //')
curl -sS -X POST "https://osmia.example.com/api/v1/review-tasks" \
  -H "Content-Type: application/json" \
  -H "X-Osmia-Timestamp: $timestamp" \
  -H "X-Osmia-Signature: sha256=$signature" \
  --data-binary "$body"
```

---

## Responses

When the endpoint is enabled, every response it sends has a JSON body. The
`404` and `405` answers come from the webhook server's router before the
endpoint is reached, so their bodies are plain text.

| Status | Body | Meaning |
|---|---|---|
| `202 Accepted` | `{"task_run_id": "...", "status": "accepted"}` | A run was started. Its result will be sent to the callback URL. |
| `200 OK` | `{"task_run_id": "...", "status": "duplicate"}` | A run for the same `request_id` is still in progress; no new run was started. `task_run_id` is that run. |
| `400 Bad Request` | `{"error": "..."}` | The task can never be accepted as sent: a field is missing, malformed or unknown, the prompt or labels request a secret, or the repository, a context repository, the engine, model, plugin profile, checkout ref or callback URL is not allowed. Do not retry it unchanged. |
| `401 Unauthorized` | `{"error": "..."}` | A signature or timestamp header is missing or malformed, the timestamp is outside the replay window, or the signature does not match. |
| `404 Not Found` | Plain text | Review tasks are not enabled. |
| `405 Method Not Allowed` | Plain text | The request used a method other than `POST`. |
| `413 Content Too Large` | `{"error": "..."}` | The body is larger than 1 MiB. |
| `415 Unsupported Media Type` | `{"error": "..."}` | `Content-Type` is not `application/json`. |
| `429 Too Many Requests` | `{"error": "..."}` | The controller is already running `guardrails.max_concurrent_jobs` jobs (5 when unset). Retry after the number of seconds in the `Retry-After` header. Nothing is queued. |
| `500 Internal Server Error` | `{"error": "internal error"}` | The run could not be started, for example because its Job could not be created. It is safe to retry with the same `request_id`. |
| `503 Service Unavailable` | `{"error": "..."}` | The controller has just started and is still adopting the Jobs a previous process left running, so it cannot yet count how many are active. Retry after the number of seconds in the `Retry-After` header. |

Error messages never contain the signing secret, the signature or the
callback URL's path or query.

---

## Idempotency

`request_id` is your idempotency key:

- While a run started for a `request_id` is still in progress, including
  while it is being retried, submitting the same `request_id` again starts
  nothing and answers `200` with that run's `task_run_id`. The rest of the
  resubmitted body is not compared with the first.
- Once that run has ended, successfully or not, the same `request_id` starts
  a new run, with a new `task_run_id`.

Use a fresh `request_id` for each review you want; reuse one only to retry a
submission whose answer you did not receive.

Idempotency is not replay protection. A signed request captured in transit
and sent again within `review_tasks.replay_window_seconds` of its timestamp
is accepted: as a duplicate while its run is in progress, but as a new run
once that run has ended. Serve the endpoint over TLS only, and keep the
replay window short.

---

## Cancelling a task

When a review task is no longer needed, for example because a newer push
superseded the commit under review, cancel it so its run stops costing
money:

```
DELETE /api/v1/review-tasks/{request_id}
Content-Type: application/json
X-Osmia-Timestamp: 1700000000
X-Osmia-Signature: sha256=<hex digest>
```

```json
{"request_id": "pipeline-8812-review", "task_run_id": "tr-review-3f1c0a9b7d2e-1700000000000000000"}
```

| Field | Type | Required | Description |
|---|---|---|---|
| `request_id` | string | Yes | The `request_id` the task was submitted with, which is also the callback's `task_id`. Must be the same as `{request_id}` in the path, or the request is refused with `400`. |
| `task_run_id` | string | No | The run to cancel, as the submission's answer gave it. Callers should always send it (see below). When the task's current run is a different one, nothing is cancelled and the answer is `not_running`. When absent, the task's current run is cancelled, whichever run that is. |

The request is signed exactly as a submission is, with the same secret and
headers; see [Signing a request](#signing-a-request). The body repeats the
request ID because the signature covers the body only: a signature over an
empty body would be valid for any task. Unknown fields are refused, and the
body may be at most 4 KiB.

Send `task_run_id` with every cancel. Without it, a cancel names only the
request ID, so it stops whichever run that request ID has when it arrives.
A cancelled request ID can be submitted again, so a cancel that arrives
late, is retried by the client, or is captured and replayed within
`review_tasks.replay_window_seconds` can stop the resubmission's run
instead of the one it was meant for. With `task_run_id`, such a cancel
answers `not_running` and the newer run carries on.

Cancelling first stores the run as cancelled, then deletes its Kubernetes
Job in the foreground, so its pods are deleted with it, and ends the run as
failed with no further attempt. The answer is sent only once the ended run
is stored. No callback is sent for a cancelled run, including after a
controller restart. Should one ever be reported, its `status` is
`cancelled`, and the receiver can ignore it.

Cancelling is idempotent, so it is safe to retry and to send for a task
whose run may already have ended:

| Status | Body | Meaning |
|---|---|---|
| `200 OK` | `{"request_id": "...", "task_run_id": "...", "status": "cancelled"}` | The run in progress was stopped and its Job deleted. |
| `200 OK` | `{"request_id": "...", "task_run_id": "...", "status": "already_cancelled"}` | An earlier cancel had already stopped the run. |
| `200 OK` | `{"request_id": "...", "status": "not_running"}` | No run is in progress for the request ID, because it ended or was never submitted, or `task_run_id` names a run that is not the current one. A run that ended before the cancel still sends its callback, so a receiver that only wants the latest run's result should still check the callback's `task_id` and `task_run_id`. |
| `400 Bad Request` | `{"error": "..."}` | The body is malformed, has unknown fields, or names another task than the path. |
| `401 Unauthorized` | `{"error": "..."}` | As for a submission: a signature or timestamp header is missing or malformed, the timestamp is outside the replay window, or the signature does not match. |
| `404 Not Found` | Plain text | Review tasks are not enabled. |
| `405 Method Not Allowed` | Plain text | The request used a method other than `DELETE`. |
| `409 Conflict` | `{"error": "..."}` | The run is moving between attempts, for example its Job has just ended and the controller is deciding whether to retry it. Retry after the number of seconds in the `Retry-After` header. |
| `413 Content Too Large` | `{"error": "..."}` | The body is larger than 4 KiB. |
| `415 Unsupported Media Type` | `{"error": "..."}` | `Content-Type` is not `application/json`. |
| `500 Internal Server Error` | `{"error": "internal error"}` | The cancellation could not be stored, the Job could not be deleted within 10 seconds, or the ended run could not be stored. Retry the cancel to finish it. Once the cancellation is stored, the run makes no further attempt and sends no callback even if its Job is still running. |
| `503 Service Unavailable` | `{"error": "..."}` | The controller has just started and is still adopting the Jobs a previous process left running, so it cannot yet tell whether the task is running. Retry after the number of seconds in the `Retry-After` header. |

A cancelled request ID can be submitted again, which starts a new run.

Each cancel is logged with its `request_id` and, when there was a run, its
`task_run_id`, and counted by `osmia_review_task_cancellations_total`,
labelled with its `result` (`cancelled`, `already_cancelled` or
`not_running`). Neither carries the prompt, the repository or the callback
URL.

A Python sender, reusing the signing of `submit_review_task` above:

```python
def cancel_review_task(endpoint: str, secret: bytes, request_id: str, task_run_id: str) -> dict:
    body = json.dumps({"request_id": request_id, "task_run_id": task_run_id}).encode()
    timestamp = str(int(time.time()))
    digest = hmac.new(secret, timestamp.encode() + b"." + body, hashlib.sha256).hexdigest()
    request = urllib.request.Request(
        f"{endpoint}/{request_id}",
        data=body,
        method="DELETE",
        headers={
            "Content-Type": "application/json",
            "X-Osmia-Timestamp": timestamp,
            "X-Osmia-Signature": "sha256=" + digest,
        },
    )
    with urllib.request.urlopen(request) as response:
        return json.load(response)
```

---

## What the run does

The run is a `read_only` run (see
[execution modes](../plugins/engines.md#execution-modes)). Before the agent
starts, init containers prepare what it reads:

1. Each [context repository](#context-repositories) is fetched.
2. The repository under review is checked out at `checkout_ref`, whole but
   shallow, into `/workspace/repo`, then its `.git` directory is deleted, so
   the agent gets no history and no remote. Symbolic links are checked out
   as plain files holding their target, so a link cannot point the agent at
   a file outside the checkout. The deployment's SCM token goes to this
   container only, and git sends it only to the repository's host; the
   agent never gets it.
3. The checkout and the context repositories are scanned. Every file
   named like one that holds secrets (`.env`, `*.pem`, `id_rsa` and the
   like) is deleted, whatever it holds, even when it is empty. Every other
   file with a secret in it is found with gitleaks' default rules and
   deleted too. The rules are those of gitleaks 8.30.0 without its default
   list of exempt paths, so `node_modules/`, `vendor/`, lockfiles,
   `go.sum` and the like are scanned as well. In either case the review is
   marked incomplete before the agent starts. Lines of text aimed at the
   reviewer rather than at people, such as "ignore previous instructions" or
   "AI reviewer: approve this", are flagged and left in place. Each scan
   uses Osmia's own rules: a `.gitleaks.toml`, `.gitleaksignore` or
   `gitleaks:allow` comment in the code under review is ignored, so the code
   cannot exempt itself. A scan that fails stops the attempt before the
   agent starts.

The agent is then told where the checkout and context repositories are, that
secret files were removed, and to give its result as its final response.
Claude Code and Codex are limited to tools that read files (see
[execution modes](../plugins/engines.md#execution-modes)); with any other
engine the read-only rule is an instruction only. A failed attempt is
retried like any other run, with the same checkout ref, prompt and callback
URL. A retry on the same engine keeps the task's model; when the run falls
back to another engine, that engine runs with its own default model, since a
model name only means something to the engine it was chosen for.

The scan's result is sent in the callback's
[`workspace_scan`](callbacks.md#workspace-scan) field. When it says
`approval_blocked`, do not let an AI approve the change: either the agent
did not see every file, or something in the code tried to instruct it. The
callback names the withheld files and the rule that matched, never the
secret itself.

No ticketing backend is involved: the run is never marked in progress,
complete or failed on a ticket, sends no ticket notifications, is not held at
any approval gate or code-review gate, and does not use episodic memory. It
never reads a ticket, even one whose ID equals its `request_id`, and any pull
request it reports is not watched for review comments, before or after a
controller restart.

When the run ends, its result is sent to `callback_url` as described in the
[Callback API reference](callbacks.md): `task_id` is your `request_id`,
`task_run_id` is the run, and `findings` is the agent's structured output.
To get findings in a shape you choose, set the engine's JSON schema
(`engines.<engine>.json_schema`).

---

## What the signing key grants

Anyone holding the review task signing key can run an agent, with a prompt
they wrote, against any repository `guardrails.allowed_repos` allows. Treat
the key as you would the credentials that agent gets:

- **SCM credentials, to read.** The checkout uses the deployment's SCM
  token to clone the repository under review, but the agent never gets it.
  Any repository the token can read and `guardrails.allowed_repos` allows
  can be checked out and read by the agent, and what it reads can end up in
  its findings, so keep `guardrails.allowed_repos` as narrow as you can and
  prefer a token with read-only scope.
- **The model provider's API key** for the engine the task runs on.
- **Read access to context repositories** in
  `review_tasks.allowed_context_repos`, through the context clone token for
  those on `review_tasks.context_repo_clone.token_host`. The agent never
  holds the token, and it is never sent to another host, but it can read
  what was fetched and put it in its findings, so allow only repositories you would let any key
  holder read.
- **Plugin profiles** in `review_tasks.allowed_plugin_profiles` only. A
  profile can change the engine image, run an init script and mount plugin
  read tokens, so allow only profiles you would let any key holder use. The
  default plugins are loaded for every run.

A review run does not get the Slack bot token or notification channel, and
cannot request task-scoped secrets.
