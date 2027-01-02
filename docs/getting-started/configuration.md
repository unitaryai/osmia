# Configuration reference

Osmia is configured via a YAML file (`osmia-config.yaml`) which is mounted into the controller pod as a ConfigMap. When deploying with Helm, you set configuration under the `config:` key in your `values.yaml` and the chart creates the ConfigMap for you.

## Top-level sections

| Section | Purpose |
|---|---|
| `shadow` | Run agents on real tickets without updating the ticketing system (default: `false`) |
| `ticketing` | Where tasks come from (GitHub Issues, GitLab Issues, Jira via plugin) |
| `engines` | Which execution engines are available and which is the default |
| `notifications` | Where status updates are sent (Slack, Microsoft Teams via plugin) |
| `secrets` | How the controller retrieves credentials (`k8s` for Kubernetes Secrets) |
| `scm` | Source code management backend for cloning and opening PRs |
| `guardrails` | Safety boundaries: cost limits, concurrency limits, blocked file patterns |
| `tenancy` | Multi-tenancy config schema (namespace-per-tenant runtime isolation is planned) |
| `quality_gate` | Review of agent output before merging. Not built yet: the settings are read but have no effect |
| `review` | Review backend configuration |
| `review_response` | Automated follow-up on PR/MR review comments |
| `progress_watchdog` | Detects stalled or looping agent jobs and intervenes |
| `plugin_health` | Health monitoring and restart behaviour for gRPC plugins |
| `execution` | Execution backend (`job`, `sandbox`, or `local`) |
| `webhook` | Optional webhook receiver for instant ticket ingestion |
| `secret_resolver` | Task-scoped secret resolution: backends, aliases and the policy that decides what a task may request (see [Secret Resolver](#secret-resolver)) |
| `streaming` | Real-time agent output streaming configuration |
| `taskrun_store` | Persistent TaskRun store backend (`memory`, `sqlite`, `postgres`) |
| `prm` | Process Reward Model for real-time agent coaching (disabled by default) |
| `memory` | Episodic memory knowledge graph (disabled by default) |
| `diagnosis` | Causal failure diagnosis for informed retries (disabled by default) |
| `routing` | Intelligent engine selection based on historical data (disabled by default) |
| `estimator` | Pre-execution cost and duration prediction (disabled by default) |
| `competitive_execution` | Tournament-style parallel execution (disabled by default) |
| `callbacks` | Signed callbacks that send a run's result to the callback URL its task carried (see [Callbacks](#callbacks)) |
| `review_tasks` | Signed endpoint on the webhook server through which an external system submits read-only review tasks (see [Review tasks](#review-tasks)) |

!!! note "Intelligence features"
    The intelligence subsystems (`prm`, `memory`, `diagnosis`, `routing`, `estimator`, `competitive_execution`) are integrated into the controller and work when enabled. They are all disabled by default and have no effect unless you add their configuration blocks.

For the full set of fields and their defaults, see `charts/osmia/values.yaml` and the struct definitions in [`internal/config/config.go`](https://github.com/unitaryai/osmia/blob/main/internal/config/config.go).

## Ticketing

The ticketing backend is the primary input source. The controller polls it every reconciliation cycle (default: 30 seconds).

### Shadow mode

```yaml
shadow: true
taskrun_store:
  backend: sqlite
  sqlite:
    path: /data/taskruns.db
```

Shadow mode reads real tickets through polling and webhooks. The controller logs skipped ticketing writes and only recovers shadow Jobs while shadow mode is enabled. Review monitoring and follow-ups are disabled, including for PRs and MRs opened before the switch to shadow mode. Shadow runs skip approval holds, code review, PR/MR monitoring and competitive execution. Shadow mode requires incident triage intake to be disabled.

When switching to shadow mode, the controller waits for live Jobs recorded in its task-run store to finish or be removed before admitting new shadow work.

The controller refuses to start in shadow mode when any notifier is configured. Remove all entries from `notifications.channels` before enabling shadow mode.

The controller withholds its SCM and Slack credentials from shadow agents. Shadow mode trusts the operator’s configured model credentials. Give those credentials only the permissions the model needs. Prompt-driven engines in shadow mode support public repositories only. Use a public HTTP(S) clone URL. Shadow mode refuses non-model secret references for prompt-driven engines. SSH clone URLs containing a username and scp-style clone URLs fail repository URL validation. Shadow sandbox jobs receive only filtered model secret references.

Keep the SQLite database on a persistent volume so shadow runs are deduplicated across restarts. For Helm, set `config.shadow: true`, configure SQLite under `config.taskrun_store` and enable `persistence.enabled`. Shortcut polling and native webhooks deduplicate stories within the configured token’s workspace. Native webhooks accept a story ID and re-check the current story against the polling filters for excluded labels, owner and trigger state. Tickets rejected before reservation can run once corrected.

The TaskRun stores the agent's reported outcome and extra JSON fields. Claude's validated structured response takes precedence over the termination payload. Prompt-driven engines other than Claude report through the termination payload. A result can succeed without a branch or PR/MR URL. Missing or malformed results fail the run.

To use the [command engine](#command-engine) in shadow mode, configure `engines.command.shadow_command`. Operators can set `shadow_secret_key_refs` on the command engine and on each sidecar using the same format as `secret_key_refs`, including `per_repository` references. Point SCM references (names beginning with `GITHUB_`, `GITLAB_`, `GH_`, `GLAB_` or `GIT_TOKEN`) at read-only tokens in Secrets the controller does not use, and ensure the shadow command and its sidecars perform no external writes. Live Jobs ignore `shadow_secret_key_refs`, and shadow Jobs refuse SCM references in `secret_key_refs` or any name configured in both maps for the same container. The sandbox backend accepts only model secret references in shadow mode.

With [`service_account_token`](#command-engine-kubernetes-api-token), shadow
command Jobs receive the same Kubernetes API token as live Jobs. Shadow mode
does not filter the agent account's RBAC, so bind it only to read access the
shadow command may use.

### GitHub Issues

```yaml
ticketing:
  backend: github
  config:
    owner: "your-org"               # GitHub org or username
    repo: "your-repo"               # Repository name
    token_secret: "osmia-github-token"
    labels:
      - "osmia"                   # Issues must have this label to be picked up
    exclude_labels:
      - "osmia-in-progress"       # Skip issues already in flight
      - "osmia-failed"            # Skip issues that previously failed
```

| Field | Required | Description |
|---|---|---|
| `token_secret` | Yes | Kubernetes Secret name containing a GitHub token with `repo` + `issues` scopes |
| `owner` | Yes | GitHub organisation or username |
| `repo` | Yes | Repository name |
| `labels` | No | Issues must carry at least one of these labels. Defaults to `["osmia"]` |
| `exclude_labels` | No | Issues carrying any of these labels are skipped |

### Shortcut

```yaml
ticketing:
  backend: shortcut
  config:
    token_secret: "osmia-shortcut-token"
    workflow_state_name: "Ready for Development"   # trigger state — exact name
    in_progress_state_name: "In Development"       # state set when agent starts
    completed_state_name: "Ready for Review"       # state set on success (optional)
    owner_mention_name: "osmia"                  # mention name of the Osmia user
    failure_owner: "@pat"                         # mention name or member UUID
    failure_state_name: "Needs a person"
    labels:                                      # stories must carry all of these (optional)
      - "team-a"
    exclude_labels:
      - "osmia-failed"
```

| Field | Required | Description |
|---|---|---|
| `token_secret` | Yes | Kubernetes Secret name containing a Shortcut API token |
| `workflow_state_name` | Yes | Exact name of the state that triggers pickup (e.g. `"Ready for Development"`) |
| `in_progress_state_name` | No | State the story is moved to when the agent starts work |
| `completed_state_name` | No | State the story is moved to on success. Defaults to the first done-type state in the workflow |
| `owner_mention_name` | For handback | The Osmia bot’s Shortcut mention name (e.g. `"osmia"`). When set, only stories assigned to this user are picked up |
| `failure_owner` | No | Add this Shortcut member as an owner when Osmia gives up. Accepts a mention name (with optional `@`) or member UUID |
| `failure_state_name` | No | Move failed stories to this state in their current workflow. The state must exist in every workflow containing a configured trigger state |
| `labels` | No | Stories must carry every one of these labels, named exactly as written in Shortcut. Blank entries are refused at start-up |
| `exclude_labels` | No | Stories with any of these labels are skipped |

Either failure option requires `owner_mention_name` to name the Osmia bot. Handback removes that member from failed stories and preserves other owners. With both failure options omitted, Shortcut records the label and reason comment alone.

**Several instances on one workspace.** When more than one Osmia instance polls the same workspace, state and owner, give each its own label in `labels` and put that label on the stories it should take. A story carrying two instances' labels is taken by both. An instance without `labels` still takes every story, labelled ones included, so the split holds only if every instance polling the same state and owner has a label of its own. The Shortcut webhook applies the same label filters as polling.

**Multi-workflow support.** If your workspace has several workflows with different state names, use the `workflows` array instead of the flat keys above:

```yaml
ticketing:
  backend: shortcut
  config:
    token_secret: "osmia-shortcut-token"
    owner_mention_name: "osmia"
    completed_state_name: "Ready for Review"
    workflows:
      - trigger_state: "Ready for Development"
        in_progress_state: "In Development"
      - trigger_state: "Agent Queue"
        in_progress_state: "In Progress"
```

When `workflows` is set it supersedes `workflow_state_name` and `in_progress_state_name`.

### Linear

```yaml
ticketing:
  backend: linear
  config:
    token_secret: "osmia-linear-token"
    team_id: "YOUR_TEAM_ID"          # Linear team UUID
    state_filter: "Todo"             # only pick up issues in this state
    labels:
      - "osmia"
    exclude_labels:
      - "in-progress"
      - "osmia-failed"
    completed_state_name: "In Review" # optional; default is the first "completed" state
```

| Field | Required | Description |
|---|---|---|
| `token_secret` | Yes | Kubernetes Secret name containing a Linear API key |
| `team_id` | Yes | Linear team UUID (find it in Settings → API) |
| `state_filter` | No | Only pick up issues in this workflow state name |
| `labels` | No | Issues must carry at least one of these labels |
| `exclude_labels` | No | Issues carrying any of these labels are skipped. Defaults to `["in-progress", "osmia-failed"]` |

### Local

```yaml
ticketing:
  backend: local
  config:
    store_path: "/data/local-ticketing.db"  # required
    seed_file: "/data/tasks.yaml"           # optional one-time import
```

| Field | Required | Description |
|---|---|---|
| `store_path` | Yes | SQLite database path for the local ticket store |
| `seed_file` | No | YAML file imported once at startup; existing ticket IDs are left unchanged |

When `ticketing.backend` is `local`, the controller exposes an embedded frontend on a dedicated local UI listener. By default it binds to `http://127.0.0.1:8082/`; override this with the `-local-ui-addr` flag if needed. That UI shows a small local board with `To do`, `In progress`, and `Done` columns, lets you inspect comment history, create tickets, add operator comments, and move tickets back to `To do` for another local run.

The legacy `ticketing.config.task_file` key is no longer supported. Replace it with `ticketing.backend: local`, set `ticketing.config.store_path` to the SQLite database path, and optionally use `ticketing.config.seed_file` to import tickets from YAML once at startup.

## Engines

```yaml
engines:
  default: claude-code     # Default engine for all tasks
  fallback_engines:        # Tried in order if the default fails
    - codex
    - aider
  claude-code:
    auth:
      method: api_key
      api_key_secret: "osmia-anthropic-key"
    fallback_model: haiku
    append_system_prompt: "Always run the test suite before committing."
    # Built-in tools only; Skill and Task are needed for skills and sub-agents.
    tool_whitelist: [Bash, Edit, Glob, Grep, Read, Skill, Task, Write]
    # Optional: enable session persistence so retry pods resume via --resume
    # instead of starting fresh. Disabled by default; requires a shared PVC.
    session_persistence:
      enabled: false
      backend: shared-pvc
      pvc_name: osmia-agent-sessions
    skills:                              # custom skills for the agent
      - name: create-changelog
        inline: |
          # Create Changelog
          Generate a CHANGELOG.md entry for the changes made.
      - name: security-review
        path: /opt/osmia/skills/security-review.md
      - name: deploy-guide
        configmap: deploy-skills         # load from a K8s ConfigMap
    sub_agents:                          # delegate subtasks to specialised agents
      - name: reviewer
        description: "Reviews code for correctness"
        prompt: "You are a code reviewer."
        model: haiku
      - name: architect
        description: "Architecture review"
        configmap: architect-agent       # load prompt from ConfigMap
    plugins:                             # Claude Code plugins from a git repo
      sources:
        - name: team
          repo_url: https://gitlab.example.com/team/claude-plugins.git
          ref: 3f2c1e0a9b8d7c6e5f4a3b2c1d0e9f8a7b6c5d4e   # pinned commit
          token_secret: osmia-plugin-token                 # private repos only
      default: [team/engineer]           # every task
      profiles:                          # ticket label osmia-plugins:<name>
        review: [team/reviewer]          # extra plugins
        build:                           # extra plugins and an engine image
          plugins: [team/implementations]
          image: ghcr.io/unitaryai/osmia/engine-claude-code-build:0.5.2
  codex:
    auth:
      method: api_key
      api_key_secret: "osmia-openai-key"
  opencode:
    provider: anthropic    # "anthropic", "openai", "google"
    auth:
      method: api_key
      api_key_secret: "osmia-anthropic-key"
  # cline: no pre-built image is published yet — see Engine Reference.
```

See [Engine Reference](../plugins/engines.md) for the full list of Claude Code fields (skills, agent teams, tool whitelist/blacklist, JSON schema, etc.) and detailed per-engine configuration.

### Agent CPU and memory

By default Osmia sets no CPU or memory requests or limits on the agent container, so when a node runs short of memory the agent is usually among the first pods evicted. Set them per engine:

```yaml
engines:
  claude-code:
    resource_requests:
      cpu: 500m
      memory: 1Gi
    resource_limits:
      cpu: "2"
      memory: 4Gi
```

`claude-code`, `codex`, `aider`, `opencode` and `cline` all take both settings, and every field is optional. An agent that goes over its memory limit can be killed, so leave room for the builds and tests it runs. An invalid quantity, or a request above its limit, is rejected when the config is loaded at startup. With the Helm chart, set them under `config.engines`.

### Command engine

```yaml
engines:
  command:
    image: registry.example.com/tools/repo-check:v1
    command: ["/usr/local/bin/repo-check", "check"]
    env:
      CHECK_MODE: strict
    repository_secrets:
      https://gitlab.example.com/team/first-repo: first-repo-auth
      https://gitlab.example.com/team/second-repo: second-repo-auth
    secret_key_refs:
      GITLAB_TOKEN:
        per_repository: true
        key: token
    active_deadline_seconds: 600
```

`image` and `command` are required. Use `env` for literals and `secret_key_refs` for individual Kubernetes Secret keys. Osmia reserves `OSMIA_TASK_ID`, `OSMIA_TASK_RUN_ID`, `OSMIA_TICKET_ID` and `OSMIA_REPO_URL` in both maps. Optional `resource_requests` and `resource_limits` take Kubernetes `cpu` and `memory` quantities. `active_deadline_seconds` can shorten the global `guardrails.max_job_duration_minutes` deadline.

`max_retries` sets how many times Osmia relaunches a failed live run that starts on the command engine. It defaults to `1`; set `0` when a reported failure is a final outcome that a relaunch would only repeat. Engine fallback is unaffected, and shadow runs, review follow-ups and merge release Jobs are never retried.

Set `secret_name` on a reference to use a fixed Secret. For a repository-scoped
reference, set `per_repository: true`, omit `secret_name`, and configure
`repository_secrets` with Kubernetes Secret names keyed by HTTPS repository URL.
Use an ASCII host and omit userinfo, queries, fragments, dot segments and empty
path segments. Osmia lowercases the host, removes an optional trailing slash and
`.git` suffix, and preserves explicit ports and path case. It uses the same
normalised URL for Secret lookup and `OSMIA_REPO_URL`. An invalid or unmapped
repository fails the TaskRun before a Job is created.

Any `per_repository` reference in `secret_key_refs`, including a sidecar reference, requires
`competitive_execution.enabled: false`.

Per-repository references in `shadow_secret_key_refs` read the same Secrets
from `repository_secrets` as live per-repository references. A shadow reference
can use a Secret key only if no live reference on the command or any sidecar
resolves to the same Secret name and key. This applies to both static and
per-repository references. The check includes live keys for every repository
in `repository_secrets`.

Kubernetes expands `$(NAME)` in the command and its arguments using the container environment. Use `$$(NAME)` to pass the literal string `$(NAME)`. [Kubernetes Pod API](https://kubernetes.io/docs/reference/kubernetes-api/core/pod-v1/#Container).

See the [command result format](../plugins/engines.md#command).

#### Command engine sidecars

Sidecars require `execution.backend: job`, a Kubernetes API server on version
1.29 or later, and eligible worker nodes on version 1.29 or later with native
sidecars enabled (the `SidecarContainers` feature gate where available). The
controller checks the API server version at startup. Installations without
sidecars still support Kubernetes 1.28.

!!! warning "Worker node version"
    The start-up check covers the API server only. Version skew allows a 1.28
    worker node under a 1.29 API server, and such a node ignores
    `restartPolicy: Always` on init containers: the sidecar then runs as a
    plain init container, blocks the agent from starting, and the pod hangs
    until its deadline. Keep every node that can run agent pods on 1.29 or
    later.

!!! warning "AWS role"
    Every container in the pod, sidecars included, receives the pod's IRSA
    role; `automountServiceAccountToken: false` does not stop the EKS webhook
    injecting it. Either give the pod role nothing a sidecar must not have, or
    exclude the sidecar with the `eks.amazonaws.com/skip-containers` pod
    annotation through `execution.pod_annotations`.

```yaml
engines:
  command:
    image: registry.example.com/tools/driver:v1
    command: ["/usr/local/bin/driver", "--socket", "/run/session/session.sock"]
    secret_key_refs:
      DRIVER_TOKEN: {secret_name: driver-auth, key: token}
    repository_secrets:
      https://gitlab.example.com/team/first-repo: first-repo-auth
    volumes:
      - {name: session-socket, mount_path: /run/session}
    sidecars:
      - name: session
        image: registry.example.com/tools/session:v1
        command:
          - /bin/sh
          - -ec
          - |
            umask 0007
            exec /usr/local/bin/session --socket /run/session/session.sock
        run_as_user: 10001
        run_as_group: 10000
        secret_key_refs:
          GITLAB_TOKEN: {per_repository: true, key: token}
        volume_mounts:
          - {name: session-socket, mount_path: /run/session}
```

The driver's UID and the pod's `fsGroup` are both 10000. The session creates
a group-writable socket owned by GID 10000. The driver should wait until it can connect.

Volumes default to `emptyDir`. Set `configmap_name` for a read-only ConfigMap.
Omit a volume's `mount_path` to mount it only through sidecar `volume_mounts`.
Sidecar mounts can set `read_only: true`. The sandbox backend supports only
mounted `emptyDir` command volumes.

Each sidecar needs a unique name and positive `run_as_user`. It can set
`run_as_group`, `env`, `resource_requests` and `resource_limits`. Omit `image`
to use the driver image. Environment variables and `secret_key_refs` apply to
the declaring container. Sidecar refs with `per_repository: true` use the
command engine's `repository_secrets` map. Pods with sidecars disable the
default Kubernetes service account token mount. Containers share the pod network
and any IAM role available through IRSA or EKS Pod Identity.

#### Command engine Kubernetes API token

```yaml
engines:
  command:
    service_account_token: true
```

`service_account_token` defaults to `false`. When `true`, the command container
receives a Kubernetes API token for the pod's service account, mounted
read-only at `/var/run/secrets/kubernetes.io/serviceaccount` with `token`,
`ca.crt` and `namespace`, as an in-cluster client expects. The token expires
after one hour and uses the API server's default audience. Pod-level
`automountServiceAccountToken` stays `false`.

The token is mounted in the command container of every command-engine Job:
live and shadow runs, retries, review follow-ups and competitive execution
candidates. Merge release Jobs, sidecars and init containers receive no token.

The setting requires `execution.backend: job` and a named
[`execution.service_account_name`](#giving-agents-a-cloud-identity). The
controller refuses to start if that account is its own, or if
`OSMIA_CONTROLLER_SERVICE_ACCOUNT` and `OSMIA_CONTROLLER_NAMESPACE` are unset
so it cannot tell. The Helm chart sets both.

The token grants whatever the agent account is bound to. Bind it to a `Role`
limited to the resources the command needs, for example `get` on one named
Secret:

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: osmia-agent-driver
  namespace: osmia
rules:
  - apiGroups: [""]
    resources: ["secrets"]
    resourceNames: ["driver-session"]
    verbs: ["get"]
```

### Engine image updates

Agent jobs re-check the registry for the engine image every time they start, unless the image is pinned by digest. A tag such as `main` is rewritten on every build, and without this a node that had downloaded an earlier `main` would keep running it, so which version a job got depended on which node it landed on. Layers the node already has are not downloaded again, so an unchanged tag costs one small registry request.

The trade-off is that a job on a tagged image cannot start while the registry is unreachable, even on a node that already has the image. If you need jobs to survive a registry outage, or you run without registry access, pin the engine image by digest:

```yaml
engines:
  claude-code:
    image: ghcr.io/unitaryai/osmia/engine-claude-code@sha256:<digest>
```

A digest can only ever mean one image, so a node that already has it uses its cached copy without asking the registry. Pinning does not put the image on a node, though: a job scheduled onto a node that has never pulled that digest still needs the registry to fetch it. To keep jobs starting through an outage, or to run with no registry access at all, pre-pull the pinned image onto every node that can run agent jobs, for example by baking it into the node image or running a DaemonSet that references it, and pull it again whenever you change the digest.

### Authentication methods

| Method | Description |
|---|---|
| `api_key` | API key stored in a Kubernetes Secret |
| `bedrock` | Amazon Bedrock in one region, with the agent pod's AWS identity. Claude Code only; see below |
| `vertex` | Google Vertex AI via Workload Identity Federation |
| `credentials_file` | Credentials file mounted from a Kubernetes Secret |
| `setup_token` | Setup token for initial authentication |

### Claude Code on Amazon Bedrock

With `auth.method: bedrock`, the Claude Code agent calls Amazon Bedrock in the
region you name instead of the Anthropic API, and no API key is mounted:

```yaml
engines:
  claude-code:
    auth:
      method: bedrock
      bedrock_region: <region>
    models:
      main: <model id>     # the main session
      opus: <model id>     # wherever "opus" is asked for
      sonnet: <model id>   # wherever "sonnet" is asked for
      haiku: <model id>    # wherever "haiku" is asked for, and background calls
```

The agent's Job gets `CLAUDE_CODE_USE_BEDROCK=1`, `AWS_REGION` and
`AWS_DEFAULT_REGION` set to `bedrock_region`, and `ANTHROPIC_MODEL`,
`ANTHROPIC_DEFAULT_OPUS_MODEL`, `ANTHROPIC_DEFAULT_SONNET_MODEL` and
`ANTHROPIC_DEFAULT_HAIKU_MODEL` set from `models`. These are applied after
every other source of environment the engine merges, and a secret reference
of the same name, or named `ANTHROPIC_API_KEY`, is dropped. `auth.method` must
be written exactly `bedrock`: the controller refuses to start on a value that
differs from it only in case or surrounding whitespace, such as `Bedrock`. It
also refuses to start when `bedrock_region` or any of the four models is
missing or blank, when `api_key_secret` or `api_key_key` is also set, or
when `fallback_model` is set to anything but one of the four models, and
refuses `models` and `allow_other_engines` with any other method, where
they would be ignored. Surrounding whitespace in `bedrock_region` and the
models is removed before they are checked and passed to the agent.
Every model is required because Claude Code's own defaults on Bedrock are
cross-region inference profiles, which would send calls outside the region
without saying so.

- **AWS identity.** Agent pods sign their Bedrock calls with the AWS identity
  bound to their service account, for example through IRSA or EKS Pod
  Identity. That identity must be allowed to invoke the four models in the
  region. By default agent pods run under the `default` service account of
  their namespace, which every pod there shares; to give agents an identity of
  their own, set `execution.service_account_name` (see
  [Giving agents a cloud identity](#giving-agents-a-cloud-identity)). Osmia
  does not create the account. IRSA
  works with the chart's agent network policy as it is, since it exchanges
  the pod's token with AWS STS over port 443. If you replace the default
  rules with `networkPolicy.agent.egressRules`, that list must still allow
  port 443 to AWS STS, and DNS. EKS Pod Identity fetches
  credentials from the Pod Identity Agent at `169.254.170.23` on TCP port 80,
  which that policy blocks, so when `networkPolicy.enabled` is `true` add an
  egress rule for it (and for `fd00:ec2::23/128` on IPv6 clusters):

    ```yaml
    networkPolicy:
      enabled: true
      agent:
        extraEgressRules:
          - to:
              - ipBlock:
                  cidr: 169.254.170.23/32
            ports:
              - protocol: TCP
                port: 80
    ```
- **Other places a model is named.** `agent_teams.teammate_model` and a
  sub-agent's `model` are passed to Claude Code as given. If either names a
  model ID rather than an alias, it must also be one that stays in the
  region. Osmia does not check what kind of ID it is given.
- **Other engines.** Only Claude Code uses the configured Bedrock region.
  Other engines may send task data outside that region, so the controller
  refuses to start when `engines.default`, any entry of
  `engines.fallback_engines`, `competitive_execution.judge_engine` (with
  competitive execution enabled) or `incident_triage.engine` names an engine
  other than `claude-code`, or when any other engine's block
  (`engines.aider`, `engines.cline`, `engines.codex`, `engines.command`, `engines.opencode`) is
  set. A configured engine is registered, and a registered engine can be
  given a task by an `osmia:engine:<name>` ticket label, by intelligent
  routing, or as a tournament candidate or judge, so refusing the block is
  what keeps those routes in the region. To allow other engines anyway, set
  `engines.claude-code.allow_other_engines: true`.
- **Task-scoped secrets.** A task may not set any variable named `ANTHROPIC_*`,
  `AWS_*` or `CLAUDE_CODE_*` on an agent that calls Bedrock, so a ticket can
  neither bring an API key back nor point the calls elsewhere.

## Guard rails

```yaml
guardrails:
  max_cost_per_job: 50.0              # Maximum USD spend per task
  max_concurrent_jobs: 5              # Concurrent job limit
  max_job_duration_minutes: 120       # Hard timeout for jobs
  allowed_repos:                      # Glob patterns for permitted repos
    - "org/frontend-*"
    - "org/backend-*"
  blocked_file_patterns:              # Files the agent must never modify
    - "*.env"
    - "**/secrets/**"
    - "**/credentials/**"
  allowed_task_types:                 # Restrict to specific task categories
    - "bug_fix"
    - "documentation"
    - "dependency_upgrade"
  task_profiles:                      # Per-task-type permissions
    documentation:
      allowed_file_patterns: ["*.md", "docs/**"]
      max_cost_per_job: 10.0
  approval_gates:                     # Cost thresholds requiring approval
    - "high_cost"
  approval_cost_threshold_usd: 25.0
```

See [Guard Rails](../guardrails.md) for the full specification.

## Notifications

```yaml
notifications:
  channels:
    - backend: slack
      config:
        channel_id: "C0123456789"
        token_secret: "osmia-slack-token"
    - backend: teams
      config:
        webhook_url_secret: "osmia-teams-webhook"
```

Multiple channels can be configured simultaneously. All channels receive all events. Notification failures are logged but do not block the controller.

## Secrets

```yaml
secrets:
  backend: k8s             # "k8s" (built-in) or a plugin name
  config:
    namespace: "osmia"   # Optional — defaults to the controller's namespace
```

For external secret stores, see the [Secrets plugin documentation](../plugins/secrets.md).

### Secret key resolution

When a backend reads a token from a Kubernetes Secret, it tries keys in this order:

1. **Explicit `token_key`** from the backend's config (if set)
2. **Well-known key** for the specific backend (e.g. `SHORTCUT_API_TOKEN`, `GITLAB_TOKEN`)
3. **Generic `token`** fallback

This means you can use a single shared secret with descriptive key names:

```yaml
# Single secret with all tokens
apiVersion: v1
kind: Secret
metadata:
  name: osmia
data:
  SHORTCUT_API_TOKEN: ...
  GITLAB_TOKEN: ...
  SLACK_BOT_TOKEN: ...
  ANTHROPIC_API_KEY: ...
```

```yaml
# Config — all backends point to the same secret
ticketing:
  config:
    token_secret: osmia    # finds SHORTCUT_API_TOKEN automatically
scm:
  config:
    token_secret: osmia    # finds GITLAB_TOKEN automatically
notifications:
  channels:
    - backend: slack
      config:
        token_secret: osmia  # finds SLACK_BOT_TOKEN automatically
```

Or use dedicated per-service secrets with a `token` key. Both patterns work without any `token_key` configuration.

| Backend | Well-known keys tried |
|---|---|
| Shortcut | `SHORTCUT_API_TOKEN`, `SHORTCUT_TOKEN` |
| GitHub (ticketing + SCM) | `GITHUB_TOKEN` |
| GitLab (SCM) | `GITLAB_TOKEN` |
| Linear | `LINEAR_API_KEY`, `LINEAR_TOKEN` |
| Slack (notifications + approval) | `SLACK_BOT_TOKEN`, `SLACK_TOKEN` |
| Telegram | `TELEGRAM_BOT_TOKEN`, `TELEGRAM_TOKEN` |
| CodeRabbit | `CODERABBIT_API_KEY` |

## Secret resolver

The secret resolver provides task-scoped secret resolution with policy enforcement:

```yaml
secret_resolver:
  backends:
    - scheme: k8s
      backend: k8s
    - scheme: vault
      backend: vault
      config:
        address: "https://vault.example.com"
  aliases:
    anthropic-key:
      uri: "k8s://osmia-anthropic-key/api_key"
      env: "ANTHROPIC_API_KEY"
  policy:
    allowed_env_patterns: ["ANTHROPIC_*", "OPENAI_*", "GITHUB_*"]
    blocked_env_patterns: ["AWS_SECRET_*"]
    allow_raw_refs: false
    allowed_schemes: ["k8s", "vault"]
```

A `k8s://` URI is `k8s://<secret-name>/<data-key>`, resolved within the
controller's own namespace.

An alias's `env` is the variable it injects into when a task references the
alias without naming one. Set it unless the alias key is itself a valid
environment variable name, since the key is otherwise used and will not match
`allowed_env_patterns`.

### Declaring secrets on a task

A task asks for a secret either in an `osmia:secrets` comment block in the
ticket description:

```markdown
<!-- osmia:secrets
- ref: vault://secret/data/staging-db#url
  env: DATABASE_URL
- alias: anthropic-key
-->
```

or with a label, using `osmia:secret:<ENV_NAME>=<URI>`:

```text
osmia:secret:DATABASE_URL=k8s://staging-db/url
```

Both forms are read for every task, and the results are combined.

### How resolution behaves

- **Fail-closed.** A reference the policy rejects aborts the launch. The
  agent is never started without a secret it asked for. With the default
  `allow_raw_refs: false`, only `alias:` entries are accepted, so aliases are
  the practical way to grant access.
- **`k8s://` references are injected natively** as an
  `env[].valueFrom.secretKeyRef`. The controller never reads the value.
- **Values from other backends** (Vault, AWS Secrets Manager) are written to
  an ephemeral Secret named `osmia-task-secrets-<task-run-id>`, owned by the
  agent Job so Kubernetes deletes it with the run. Resolved values never
  appear as plaintext in the Job manifest. A Secret stranded by a controller
  crash before its Job could adopt it is deleted by a sweep on the
  reconciliation loop, 15 minutes after creation.
- **A task cannot shadow the engine's own environment.** If a declared
  environment variable collides with one the engine already sets (for example
  `ANTHROPIC_API_KEY`), the launch is rejected. See the limit on this below.
- **A task may declare at most 32 secrets**, and a single `osmia:secrets`
  block is capped at 64 KiB, since both originate in ticket or incident text.

### Limit of the collision check

The collision check compares a task's declared variable names against what
the engine puts in its execution spec. It cannot see inside a Kubernetes
Secret that the engine mounts wholesale.

Engines can attach a whole Secret to the pod with `envFrom`, which injects
every key in that Secret as an environment variable. Osmia knows the Secret's
name, not its contents, so it cannot tell that the Secret happens to contain
a key called, say, `GITLAB_TOKEN`. Kubernetes gives an explicit variable
precedence over one from `envFrom`, so a task naming that variable would
shadow it and the check would not object.

Closing this would mean reading every referenced Secret on every launch.
`blocked_env_patterns` is the intended control instead, and it is the
stronger one: it does not depend on knowing what any Secret contains.

```yaml
  policy:
    blocked_env_patterns: ["ANTHROPIC_*", "GITLAB_*", "GITHUB_*", "AWS_*"]
```

Set it for any credential a task must never be able to name, whether or not
the collision check would catch it.

## Quality gate

!!! warning "Not built yet"
    The `quality_gate` settings are read from the config file, but the controller does not run a review yet. Setting `enabled: true` has no effect.

```yaml
quality_gate:
  enabled: true
  mode: "post-completion"          # or "security-only"
  engine: claude-code              # Engine used for reviews
  max_cost_per_review: 5.0
  security_checks:
    scan_for_secrets: true
    check_owasp_patterns: true
    verify_guardrail_compliance: true
    check_dependency_cves: true
  on_failure: "retry_with_feedback"  # or "block_mr", "notify_human"
```

## Progress watchdog

```yaml
progress_watchdog:
  enabled: true
  check_interval_seconds: 60
  min_consecutive_ticks: 2
  research_grace_period_minutes: 5
  loop_detection_threshold: 10
  thrashing_token_threshold: 80000
  stall_idle_seconds: 300
  cost_velocity_max_per_10_min: 15.0
  unanswered_human_timeout_minutes: 30
```

See [Guard Rails Overview](../concepts/guardrails-overview.md) for an explanation of each detection rule.

## Execution

```yaml
execution:
  backend: job               # "job" (default), "sandbox", or "local"
  sandbox:
    runtime_class: gvisor     # or "kata"
    warm_pool:
      enabled: true
      size: 2
    env_stripping: true
  pod_annotations:            # added to every agent pod (job and sandbox backends)
    karpenter.sh/do-not-disrupt: "true"
  service_account_name: osmia-agent   # every agent pod runs as this account (job and sandbox backends)
  node_selector:              # every agent pod runs only on nodes with these labels (job and sandbox backends)
    topology.kubernetes.io/zone: eu-west-1b
```

### Keeping the autoscaler away from running work

A cluster autoscaler that consolidates nodes, such as Karpenter with `WhenEmptyOrUnderutilized`, will evict pods to pack them onto fewer machines. For an agent job that means losing the work in progress and the money already spent on it; the job is not resumed.

`execution.pod_annotations` adds annotations to every agent pod, which is how you tell the autoscaler to leave them alone until they finish. Annotations Osmia sets itself take precedence, and invalid keys are rejected at startup.

This only blocks *voluntary* disruption, such as consolidation and drift. It does not stop a spot interruption, a node failure, or a node pool's forced expiry (for example Karpenter's `terminationGracePeriod`) from ending the pod, and an agent ended that way is still not resumed. For work that must finish, run agents on on-demand capacity as well.

The controller pod is annotated separately, through the Helm chart's `podAnnotations` value:

```yaml
podAnnotations:
  karpenter.sh/do-not-disrupt: "true"
```

The controller tracks running agent jobs in memory, so moving it while a job is running orphans that job.

### Choosing the nodes agents run on

By default the scheduler places an agent pod on any node that will take it. When agents must run on particular nodes, for example in the one availability zone a private system answers from, name those nodes' labels:

```yaml
execution:
  node_selector:
    topology.kubernetes.io/zone: eu-west-1b
```

Every agent pod on the `job` and `sandbox` backends then gets that node selector, and a node must carry every label listed. An invalid label key or value is rejected when the config is loaded at startup. With the Helm chart, set it as `config.execution.node_selector`.

Agent pods still tolerate the `osmia.io/agent` taint, so a dedicated agent node pool keeps working as long as it can provide nodes with these labels. If no node matches and none can be added, agent pods stay `Pending`: until the job's deadline when one is configured, and indefinitely when none is.

The controller pod is placed separately, through the Helm chart's `nodeSelector` value.

### Giving agents a cloud identity

Without a service account named, agent pods run as the `default` account of the namespace their jobs run in. A cloud role is attached to a service account (for example through AWS IRSA, EKS Pod Identity or GKE Workload Identity), so to give agents a role of their own, name an account for them:

```yaml
execution:
  service_account_name: osmia-agent
```

Every agent pod on the `job` and `sandbox` backends then runs as that account. An invalid name is rejected when the config is loaded at startup. With the Helm chart, set it as `config.execution.service_account_name`.

The `job` and `sandbox` backends disable Kubernetes API token automount whether or not an account is named. IRSA projects its own token into the pod, and EKS Pod Identity and GKE Workload Identity serve credentials from an agent on the node.

With GKE Workload Identity and `networkPolicy.enabled: true`, allow TCP egress to the GKE metadata server through `networkPolicy.agent.extraEgressRules`. The example uses standard network policy enforcement (`169.254.169.252/32` on port `988`). For Dataplane V2, use `169.254.169.254/32` on port `80`. See [Google's GKE authentication guidance](https://docs.cloud.google.com/kubernetes-engine/docs/troubleshooting/authentication).

```yaml
networkPolicy:
  enabled: true
  agent:
    extraEgressRules:
      - to:
          - ipBlock:
              cidr: 169.254.169.252/32
        ports:
          - protocol: TCP
            port: 988
```

Osmia does not create the account. Create it and attach the cloud role in the namespace where agent jobs run. On the `job` and `sandbox` backends, the controller reads the named account at startup and refuses to start if it is missing or unreadable. When `serviceAccount.create` is `true`, the Helm chart creates a `Role` and `RoleBinding` granting the controller `get` on `serviceaccounts` in the release namespace. If `serviceAccount.create` is `false`, agent jobs run in another namespace, or you deploy without Helm, grant the controller that permission in the agent jobs' namespace.

When deployed with the Helm chart, the controller receives its service account name and namespace through `OSMIA_CONTROLLER_SERVICE_ACCOUNT` and `OSMIA_CONTROLLER_NAMESPACE`. On the `job` and `sandbox` backends, it refuses to start if the named agent account and the agent jobs' namespace match the controller's account and namespace. Other deployments need to set both variables for this check. If the agent account setting is unset, the check is skipped and agents use the namespace's `default` account, which the controller can also use.

The `local` (Docker) backend ignores this setting.

## Webhook

```yaml
webhook:
  enabled: true
  port: 8081
  github:
    secret: "your-github-webhook-secret"
  gitlab:
    secret: "your-gitlab-webhook-secret"
  slack:
    secret: "your-slack-signing-secret"
  shortcut:
    secret: "your-shortcut-webhook-secret"
  generic:
    auth_token: "your-bearer-token"
    field_map:
      title: "summary"
      description: "body"
```

## Callbacks

A task can carry a callback URL. When the run ends, Osmia posts the run's
status, the agent's structured output and its usage there, signed with
HMAC-SHA256. The payload, the signature and how a receiver verifies it are
described in the [Callback API reference](../api/callbacks.md).

```yaml
callbacks:
  signing_secret: "osmia-callbacks"   # Kubernetes Secret holding the HMAC key
  signing_secret_key: "signing_secret" # key within it (default: signing_secret)
  allowed_hosts:                       # the only hosts callbacks may go to
    - "hooks.example.com"
  allow_insecure_http: false           # true allows http URLs, for local testing only
  request_timeout_seconds: 10          # per request (default: 10)
  max_attempts: 5                      # network errors and 5xx are retried (default: 5)
  max_findings_bytes: 1048576          # larger structured output is sent as null (default: 1 MiB)
```

Set `signing_secret` and `allowed_hosts` together, or neither. With only one
of them, or a signing secret that is missing, unreadable or empty, the
controller stops at start-up. Callbacks fail closed: with neither set, no
callback is sent; nor is one sent to a URL that is not `https` (unless
`allow_insecure_http` is on), or whose host is not listed in `allowed_hosts`.
Each refusal is logged and recorded on the run, and never changes the run's
own outcome.

Create the Secret in the namespace the controller runs in (`osmia` in the
[Kubernetes guide](kubernetes.md)):

```bash
kubectl create secret generic osmia-callbacks \
  --namespace osmia \
  --from-literal=signing_secret="$(openssl rand -hex 32)"
```

## Review tasks

An external system, such as a CI pipeline or a merge request bot, can ask
Osmia to review a repository at a given commit or ref by posting a review
task to `POST /api/v1/review-tasks` on the [webhook server](#webhook). No
ticketing backend is involved: the agent checks the repository out
read-only, and the result is sent to the callback URL the task carried, as
a [callback](#callbacks). The request, its signature and the responses are
described in the [Review task API reference](../api/review-tasks.md).

```yaml
review_tasks:
  enabled: true                          # registers the endpoint (default: false)
  signing_secret: "osmia-review-tasks"   # Kubernetes Secret holding the HMAC key requests are signed with
  signing_secret_key: "signing_secret"   # key within it (default: signing_secret)
  replay_window_seconds: 300             # allowed clock difference for the signed timestamp (default: 300)
  allowed_engines:                       # engines a task may ask for (required)
    - "claude-code"
  default_engine: "claude-code"          # engine when a task names none (default: first allowed engine)
  allowed_models:                        # models a task may ask for; empty means none may be chosen
    - "claude-sonnet-4-5"
  allowed_plugin_profiles: []            # plugin profiles a task may choose by label; empty means none
  allowed_context_repos: []              # repositories a task may mount read-only as context; empty means none
  context_repo_clone:                    # how context repositories are fetched, by init containers only
    image: ""                            # image with sh and git (default: the agent's image)
    token_secret: ""                     # Secret holding a read token (default: fetch without credentials)
    token_secret_key: ""                 # key within it; set only with token_secret (default: token)
    token_host: ""                       # the only host the token is sent to (required with token_secret)
    username: "x-access-token"           # user name sent with the token (default: x-access-token)
```

Enabling review tasks requires `webhook.enabled` and a complete
[`callbacks`](#callbacks) block, since every review task sends its result to a
callback URL; a task whose callback URL the callbacks policy would refuse is
refused when it is submitted. With `engines.claude-code.auth.method: bedrock`,
`allowed_models` must be among `engines.claude-code.models`, and
`allowed_engines` may only name `claude-code` unless
`engines.claude-code.allow_other_engines` is set. Enabling review tasks
also requires `guardrails.allowed_repos`, and a review task's repository must
match it: a review run gets the deployment's SCM credentials, so the
[signing key grants](../api/review-tasks.md#what-the-signing-key-grants)
an agent with them. A task submitted while `guardrails.max_concurrent_jobs` jobs are running is
refused with `429` rather than queued.

The signing secret is read once at start-up, and a secret that is missing,
unreadable or empty stops the controller. Use a different secret from the
callbacks one. Create it in the namespace the controller runs in:

```bash
kubectl create secret generic osmia-review-tasks \
  --namespace osmia \
  --from-literal=signing_secret="$(openssl rand -hex 32)"
```

## Streaming

```yaml
streaming:
  enabled: true
  live_notifications: true
```

## TaskRun store

```yaml
taskrun_store:
  backend: memory            # "memory" (default), "sqlite", or "postgres"
  sqlite:
    path: "/data/taskruns.db"
```

!!! note "Current limitation"
    `memory` and `sqlite` are implemented. `postgres` is planned but not yet available, and the controller refuses to start if it is configured. Use `sqlite` wherever state should survive a restart, including the review-monitoring restore described under [Restarts](#restarts).

## Tenancy

```yaml
tenancy:
  mode: "namespace-per-tenant"   # or "shared"
  tenants:
    - name: "team-alpha"
      namespace: "osmia-alpha"
      ticketing:
        backend: github
        config:
          repo: "alpha-org/repos"
      secrets:
        backend: k8s
```

## Plugin health

```yaml
plugin_health:
  max_plugin_restarts: 3
  restart_backoff: [1, 5, 30]    # Seconds between restart attempts
  critical_plugins:
    - "ticketing"
```

## SCM

```yaml
scm:
  backend: github
  config:
    token_secret: "osmia-github-token"
```

| Field | Type | Default | Description |
|---|---|---|---|
| `backend` | string | none | SCM backend: `github` or `gitlab` |
| `config` | map | none | Backend-specific settings (e.g. `token_secret`, `base_url`, `group`) |
| `branch_prefix` | string | `"osmia/"` | Prepended to the ticket ID to form branch names and MR title references. Set to `"sc-"` for Shortcut VCS integration so branches like `sc-28671` auto-link to stories |
| `backends` | list | `[]` | Multi-backend routing entries (advanced) |

### Shortcut VCS integration

Shortcut auto-links branches and MRs to stories when the branch name contains `sc-<storyID>`. Set `branch_prefix: "sc-"` to enable this:

```yaml
scm:
  backend: gitlab
  branch_prefix: "sc-"
  config:
    token_secret: "osmia-gitlab"
```

This produces branches like `sc-28671` and MR titles like `fix: resolve null check [sc-28671]`, both of which Shortcut recognises automatically.

## Review

```yaml
review:
  backend: coderabbit
  config:
    api_key_secret: "coderabbit-api-key"
```

## Review response

When enabled, Osmia monitors merge requests it has opened for new review comments. Actionable comments (e.g. inline suggestions from CodeRabbit or human reviewers) trigger a follow-up job that uses the original engine to address the feedback and push to the existing MR branch.

```yaml
review_response:
  enabled: true
  poll_interval_minutes: 5        # How often to check for new comments
  settling_minutes: 10            # Wait before first poll (for bots to finish)
  min_severity: "warning"         # Minimum severity to act on
  max_follow_up_jobs: 3           # Default review revisions per PR
  reply_to_comments: true         # Post acknowledgement replies
  resolve_threads: true           # Resolve threads on completion (GitLab only)
  bot_authors: ["coderabbit-ai"]   # Restrict comment triggers to these usernames
  fix_failed_pipelines: true      # Start a follow-up when the MR's pipeline fails
  ignore_summary_authors:         # Regex patterns for bot summary filtering
    - "^group_\\d+_bot_"          # GitLab group bot tokens
```

| Field | Type | Default | Description |
|---|---|---|---|
| `enabled` | bool | `false` | Enables the review response subsystem |
| `poll_interval_minutes` | int | `5` | Minutes between comment polling cycles |
| `settling_minutes` | int | `0` | Minimum minutes to wait after a PR is registered before polling. Set this to give review bots time to finish posting, for example `10` for CodeRabbit, which typically takes 8-10 minutes |
| `min_severity` | string | `"warning"` | Minimum comment severity that triggers a follow-up. One of `info`, `warning`, `error` |
| `max_follow_up_jobs` | int | `3` | Maximum number of automatic revisions per PR, including failed-pipeline follow-ups |
| `reply_to_comments` | bool | `true` | Post an acknowledgement reply to each actionable comment |
| `resolve_threads` | bool | `false` | Resolve discussion threads on follow-up completion. Only supported on GitLab |
| `llm_classifier` | bool | `false` | Use LLM-backed classification with rule-based fallback |
| `bot_authors` | list | unset | Omit this field to allow comments from any author eligible under the other filters. A list restricts follow-ups to those usernames, matched case-insensitively. Use `[]` to disable comment-triggered follow-ups. A missing value or a blank list entry is invalid. Matching uses the original author of an edited comment. |
| `ignore_summary_authors` | list | `[]` | Regex patterns for author usernames whose non-inline comments (summaries, coverage reports) are ignored. Inline diff comments from these authors are still processed. Merged with built-in defaults (`osmia`, `dependabot`, `github-actions[bot]`, `copilot`, `gemini-code-assist`, `coderabbit-ai`) |
| `fix_failed_pipelines` | bool | `false` | Start a follow-up job when the CI pipeline on a PR Osmia opened fails. See [Failed pipelines](#failed-pipelines) |

### Settling period

Review bots like CodeRabbit take several minutes to analyse a diff and post all their comments. Without a settling period, Osmia may poll the MR before the bot has finished, act on the first few comments, and miss later ones. Setting `settling_minutes: 10` makes Osmia wait at least 10 minutes after the MR is opened before checking for comments.

### Comment batching

Each review batch starts one revision using the originating engine and saved profile labels. The revision works on the existing source branch. One follow-up job per PR can run at a time. Feedback posted during a run remains eligible and goes into the next batch.

Osmia requires a source branch recorded by the originating run, and checks that the SCM reports that branch in the originating repository. Before launching a job, Osmia rechecks the source and that the PR is still open. Closing or merging a PR prevents new jobs for it. Any job already running is left to finish, and the publishing tool must check the PR is still open before publishing.

When the revision budget is spent, Osmia posts one notice on the PR and one on the originating ticket. Raising `max_follow_up_jobs` allows subsequent feedback to use the new capacity.

### Bot summary filtering

Bots like CodeRabbit post both summary comments (general MR notes) and inline diff comments (positioned on specific file and line). The `ignore_summary_authors` patterns only filter non-inline comments. Inline review suggestions from matched authors are still treated as actionable, so Osmia acts on real code review feedback and ignores automated summaries.

For GitLab, group bot tokens use usernames like `group_123456_bot_abcdef...`. Add `"^group_\\d+_bot_"` to catch all of them.

### Restarts

The list of PRs/MRs Osmia is watching is rebuilt from the TaskRun store when the controller starts, so a restart, or the cluster autoscaler moving the controller to another node, does not stop it following up on PRs it opened. The store carries each PR’s revision budget, delivered feedback, permanently declined comment IDs and budget notices across restarts. Edits to processed comments are ignored. Older follow-ups without comment IDs or a pipeline ID are counted as revisions. PRs opened more than 30 days ago are not restored.

Use a shared SQLite `taskrun_store` when multiple controllers can dispatch revisions. SQLite claims the budget before Job creation. Budget notices are sent outside SQLite transactions so a slow SCM or ticketing backend leaves the store available. An unconfirmed submission whose Job has disappeared still spends its claim. With the default in-memory store, a restart forgets the watched PRs and their budgets.

### Failed pipelines

With `fix_failed_pipelines: true`, Osmia also checks the CI pipeline on each MR it is watching. When the latest pipeline on the MR's current commit has failed, Osmia starts a follow-up job on the same branch. The job is given the name and stage of each failed job, up to five, and the last 8 KiB of each job's log.

- **Once per failure.** Each failed pipeline is acted on at most once. A push that fails again, or failed jobs that are retried and fail again, count as a new failure. On GitLab this uses the MR's head pipeline, so merged-results pipelines work too.
- **Review budget.** Every follow-up job uses one revision, whether it handles comments, a failed pipeline, or both. When the review budget is exhausted, all automatic follow-ups for the PR stop.
- **No reacting too early.** A pipeline that is still running is left alone, and so is one on an older commit. A pipeline that failed before the MR's last follow-up is passed over too, since that follow-up will push a new commit and run CI again. After a restart, the last follow-up is read from the TaskRun store, so a failure nobody acted on before the restart is still picked up.
- **One job per poll.** If new review comments and a failed pipeline turn up in the same poll, they go into one follow-up job.
- **Logs are data.** Job logs can contain output from the code under review, so they are passed to the agent fenced and labelled as data.

This works with the GitHub and GitLab backends. On GitHub the pipeline is the set of check runs on the PR's head commit; full logs are read for GitHub Actions jobs, and other checks contribute their summary text. The token needs read access to pipelines and job logs (GitLab: `read_api`; GitHub: checks and actions read access).

### Osmia's own comments

Osmia never acts on a comment its own SCM account posted, inline or not. At startup it asks GitHub or GitLab which account its token belongs to (`GET /user`) and ignores that account's comments. This matters because a follow-up job ends by posting a summary such as "Addressed. Fixed the 2 pyright errors", which is full of words the classifier treats as actionable; without the check, each follow-up would trigger the next until `max_follow_up_jobs` ran out.

You do not need to list Osmia's own account in `ignore_summary_authors`. If the lookup fails, for example because a GitHub App installation token cannot call `GET /user`, Osmia logs a warning and falls back to recognising itself by name: only an account whose username contains `osmia` is caught by the built-in list. In that case add your account to `ignore_summary_authors`, anchored, such as `"^my_bot_account$"`.

## Process Reward Model (PRM)

Real-time agent coaching that scores tool calls and steps in when an agent becomes unproductive. See [Real-Time Agent Coaching](../concepts/prm.md) for a full explanation.

```yaml
prm:
  enabled: true                     # Enable PRM scoring
  evaluation_interval: 5            # Evaluate every N tool calls
  window_size: 10                   # Rolling window of recent events
  score_threshold_nudge: 7          # Scores below this trigger a nudge
  score_threshold_escalate: 3       # Scores below this trigger escalation
  hint_file_path: "/workspace/.osmia-hint.md"
  max_trajectory_length: 50         # Maximum trajectory points stored
```

| Field | Type | Default | Description |
|---|---|---|---|
| `enabled` | bool | `false` | Enables PRM scoring of agent tool calls |
| `evaluation_interval` | int | `5` | Tool calls between evaluations |
| `window_size` | int | `10` | Events in the scoring window |
| `score_threshold_nudge` | float | `7.0` | Score below this produces a nudge |
| `score_threshold_escalate` | float | `3.0` | Score below this produces an escalation |
| `hint_file_path` | string | `/workspace/.osmia-hint.md` | Path for hint files in the agent pod |
| `max_trajectory_length` | int | `50` | Maximum trajectory points retained |

## Episodic memory

Cross-task knowledge graph that accumulates lessons from every completed task and injects relevant prior knowledge into future prompts. See [Episodic Memory](../concepts/memory.md) for a full explanation.

```yaml
memory:
  enabled: true                     # Enable episodic memory
  store_path: "/data/memory.db"     # SQLite database path
  decay_interval_hours: 24          # Hours between decay cycles
  prune_threshold: 0.05             # Remove facts below this confidence
  max_facts_per_query: 10           # Max facts injected per prompt
  tenant_isolation: true            # Enforce cross-tenant boundaries
```

| Field | Type | Default | Description |
|---|---|---|---|
| `enabled` | bool | `false` | Enables episodic memory |
| `store_path` | string | `/var/lib/osmia/memory.db` | Path to the SQLite database |
| `decay_interval_hours` | int | `24` | Hours between confidence decay cycles |
| `prune_threshold` | float | `0.05` | Facts below this confidence are pruned |
| `max_facts_per_query` | int | `10` | Maximum facts returned per query |
| `tenant_isolation` | bool | `true` | Whether to enforce tenant boundaries |

!!! tip "Persistent storage"
    In Kubernetes, mount a PVC at the `store_path` directory so memory survives pod restarts.

## Environment variable overrides

Configuration values can be overridden via environment variables following the pattern `OSMIA_<SECTION>_<FIELD>`:

| Variable | Overrides |
|---|---|
| `OSMIA_TICKETING_BACKEND` | `ticketing.backend` |
| `OSMIA_ENGINE_DEFAULT` | `engines.default` |
| `OSMIA_GUARDRAILS_MAX_COST_PER_JOB` | `guardrails.max_cost_per_job` |
| `OSMIA_GUARDRAILS_MAX_CONCURRENT_JOBS` | `guardrails.max_concurrent_jobs` |
