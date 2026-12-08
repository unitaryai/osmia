# Security

## Overview

Osmia runs autonomous AI coding agents: software that can read, write and
execute code against production repositories with little human supervision.
Security is therefore a design constraint, not an add-on.

The project is security-first. Every architectural decision is checked against
the threat model. Agents are treated as untrusted workloads. They run in
ephemeral, sandboxed containers with the minimum privileges they need. Several
independent guard rail layers mean that a failure in one layer does not by
itself cause a breach.

This document describes the controls in place and the reasons for them.

---

## Threat model

These are the main risks when running autonomous AI agents against live
codebases.

| Threat | Description | Mitigations |
|---|---|---|
| Prompt injection | Malicious content in ticket descriptions or repository files tricks the agent into unintended behaviour. | Input sanitisation, command blocking hooks, guardrails.md/CLAUDE.md (advisory only, not yet injected by the controller, see roadmap). |
| Agent escape | The agent breaks out of its intended scope and reaches files, networks or APIs it should not. | Container isolation, NetworkPolicy, `readOnlyRootFilesystem`, hook-based command blocking. |
| Secret exfiltration | The agent leaks API keys or credentials via logs, network calls, or committed code. | No secrets in prompts, no secrets in logs, restricted egress, sensitive-file write blocking. |
| Supply chain attacks | Compromised dependencies or container images inject malicious code. | Distroless base images, image signing, SBOM generation, vulnerability scanning. |
| Denial of service | Runaway agents exhaust compute, tokens, or API quota. | ResourceQuotas, `ActiveDeadlineSeconds`, cost velocity watchdog, concurrent job limits. |
| Cross-tenant data leakage | In multi-tenant deployments, one tenant's data is exposed to another. | Namespace isolation, separate RBAC, separate secrets, optional dedicated node pools. |

---

## Defence in depth: the six guard rail layers

Osmia is designed around six independent layers. Layers 1, 2 and 6 are
enforced at runtime, with two conditions. Layer 2 is enforced by hooks only for
Claude Code; other engines receive the same rules as prompt text, which the
agent is asked but not forced to follow. Layer 6, the watchdog, runs only when
`progress_watchdog.enabled` is true, which the Helm chart does not set by
default. Layers 3 and 4 are advisory or partially implemented, and
layer 5 is not built yet; see the notes under each layer and the [roadmap](roadmap.md).

```mermaid
graph LR
    A["Incoming<br/>Ticket"] --> L1["1. Controller<br/>Validation"]
    L1 --> L2["2. Engine<br/>Hooks"]
    L2 --> L3["3. Repo Rules<br/>(guardrails.md)"]
    L3 --> L4["4. Task<br/>Profiles"]
    L4 --> L5["5. Quality<br/>Gate"]
    L5 --> L6["6. Progress<br/>Watchdog"]
    L6 --> Z["Safe<br/>Output"]
```

### Layer 1: Controller validation

The reconciler (`internal/controller/controller.go`) validates every ticket
before creating a TaskRun:

- Allowed repositories: the ticket's `RepoURL` is matched against a
  configurable glob list (`guardrails.allowed_repos`). Unrecognised repositories
  are rejected.
- Allowed task types: when the ticket has a `TicketType`, it must appear in
  `guardrails.allowed_task_types`. A ticket with no type is not checked
  against this list.
- Concurrent job limit: `guardrails.max_concurrent_jobs` (default: 5)
  prevents resource exhaustion.

### Layer 2: Engine hooks

The Claude Code engine (`pkg/engine/claudecode/hooks.go`) generates a
`settings.json` with `PreToolUse`, `PostToolUse`, and `Stop` hooks:

- PreToolUse (Bash): runs `block-dangerous-commands.sh` before every shell
  command, blocking patterns such as `rm -rf /`, `curl|bash`, `sudo`, `eval`,
  `chmod 777`, and force-pushes to main/master.
- PreToolUse (Write|Edit): runs `block-sensitive-files.sh`, blocking writes
  to `.env*`, `*.pem`, `*.key`, credential directories, and other sensitive paths.
- PostToolUse: writes a heartbeat to `/workspace/heartbeat.json` after every
  tool invocation, which gives the watchdog its telemetry.
- Stop: runs `on-complete.sh` to write `/workspace/result.json`.

### Layer 3: guardrails.md and CLAUDE.md

A per-repository `guardrails.md` or `CLAUDE.md` file can instruct the agent
to follow repo-specific conventions, for example forbidding changes to
deployment manifests or limiting modifications to specific directories.

These files take effect when a Claude Code agent reads its `CLAUDE.md`
naturally during execution. The controller does not currently inject them into
the agent prompt; prompt-builder injection is on the [roadmap](roadmap.md#guardrailsmd-prompt-injection). This layer is
advisory: the agent may read and follow the file, but the controller does not
enforce compliance.

### Layer 4: Task profiles

Task profiles define cost and duration budgets per task type. The config
schema is defined and values are stored, but per-task-type file pattern
restrictions (`allowed_file_patterns`, `blocked_file_patterns`) are not yet
enforced at runtime.

### Layer 5: Quality gate

Not built yet. The `quality_gate` settings are read from the config file, but
the controller does not run a review. The design is a review of the agent's
output before a pull request is merged, to catch issues that got past the
earlier layers.

### Layer 6: Progress watchdog

The watchdog (`internal/watchdog/watchdog.go`) continuously monitors running
agents for anomalous behaviour:

- Loop detection: terminates agents calling the same tool with identical
  arguments more than 10 consecutive times with no file progress.
- Thrashing detection: warns (then terminates) agents consuming more than
  80,000 tokens without meaningful file changes.
- Stall detection: terminates agents idle for more than 300 seconds.
- Cost velocity: warns when spending exceeds $15 USD per 10-minute window.
- Telemetry failure: warns when heartbeat sequence numbers stop advancing.
- Unanswered human timeout: terminates jobs waiting on human input for
  longer than 30 minutes.

All thresholds are configurable. Anomalies must persist for a minimum number of
consecutive ticks before action is taken, which avoids false positives.

---

## Container security

Every agent job pod is created by the JobBuilder (`internal/jobbuilder/builder.go`)
with a restrictive `SecurityContext`:

```yaml
securityContext:
  runAsNonRoot: true
  runAsUser: 10000
  readOnlyRootFilesystem: true
  allowPrivilegeEscalation: false
  capabilities:
    drop: ["ALL"]
  seccompProfile:
    type: RuntimeDefault
```

Key properties:

- `runAsNonRoot` / `runAsUser: 10000`: containers never run as root. The agent
  user (`osmia`, UID 10000) has no elevated privileges.
- `readOnlyRootFilesystem`: prevents the agent from modifying the container
  filesystem outside explicitly mounted writable volumes.
- Drop ALL capabilities: removes every Linux capability, including
  `NET_RAW`, `SYS_ADMIN`, and `PTRACE`.
- `allowPrivilegeEscalation: false`: prevents gaining privileges via setuid
  binaries or kernel exploits.
- `seccompProfile: RuntimeDefault`: applies the container runtime's default
  seccomp filter, blocking dangerous syscalls.
- `ActiveDeadlineSeconds`: every job has a hard timeout, so the kubelet kills
  runaway agents.

---

## Network isolation

Agent pods should have tightly restricted network access. The Helm chart includes
built-in NetworkPolicy templates for both the controller and agent pods. Enable
them by setting `networkPolicy.enabled: true` in your `values.yaml`:

```yaml
networkPolicy:
  enabled: true
  agent:
    # egressRules: []             # replace the default egress rules (see below)
    extraEgressRules: []          # add custom egress rules if needed
  controller:
    webhookSourceCIDR: ""         # restrict webhook ingress to a CIDR
    metricsSourceSelector: {}     # restrict metrics scraping to specific pods
    kubeAPIServerCIDR: "10.0.0.1/32"  # lock down K8s API access (defaults to 0.0.0.0/0)
    extraIngressRules: []
    extraEgressRules: []
```

### Agent NetworkPolicy

The agent policy selects pods with `app.kubernetes.io/component: agent` and
`app.kubernetes.io/managed-by: osmia`, labels that both `JobBuilder` and
`SandboxBuilder` apply to every agent pod.

| Direction | Rule | Ports |
|-----------|------|-------|
| Ingress | Deny ALL. Agent pods do not serve any network endpoints | None |
| Egress | DNS resolution | UDP+TCP 53 |
| Egress | HTTPS: LLM providers, SCM APIs, package registries | TCP 443 |
| Egress | SSH: `git clone`/`push` over SSH | TCP 22 |

Additional egress rules can be added via `networkPolicy.agent.extraEgressRules`.

To restrict agents further, set `networkPolicy.agent.egressRules` to a list of
rules. It replaces the three default rules above, DNS included, so list DNS
yourself if agents need it. `extraEgressRules` is still added after it. For
example, to allow only DNS and HTTPS to one internal range:

```yaml
networkPolicy:
  enabled: true
  agent:
    egressRules:
      - ports:                    # DNS
          - protocol: UDP
            port: 53
          - protocol: TCP
            port: 53
      - to:
          - ipBlock:
              cidr: 10.0.0.0/8
        ports:
          - protocol: TCP
            port: 443
```

A NetworkPolicy matches IP ranges, not host names. Public endpoints, such as
a cloud provider's model or token service or a hosted git service, sit behind
addresses that change, so pinning the addresses they resolve to today will
break later. In practice a tight list means reaching the cloud services
through private endpoints inside your network, which have stable private
addresses (on AWS, VPC interface endpoints), and using the ranges your git
host and package index publish. The `10.0.0.0/8` in the example above stands
for such a private range.

An empty list (`egressRules: []`) allows no egress at all apart from
`extraEgressRules`. On the command line, pass it with
`--set-json 'networkPolicy.agent.egressRules=[]'`: `--set` would pass the
string `[]`, and a value that is not a list is refused when the chart is
rendered. Leaving `egressRules` unset, or setting it to `null`, keeps the
default rules.

### Controller NetworkPolicy

The controller policy uses the Helm chart's standard selector labels.

| Direction | Rule | Ports |
|-----------|------|-------|
| Ingress | Webhook (if `webhook.enabled`), optionally restricted by source CIDR | TCP 8081 (default) |
| Ingress | Metrics scraping (if `metrics.enabled`), optionally restricted by pod selector | TCP 8080 (default) |
| Egress | DNS resolution | UDP+TCP 53 |
| Egress | HTTPS: ticketing, notifications, SCM, LLM APIs | TCP 443 |
| Egress | Kubernetes API server: defaults to `0.0.0.0/0`; set `kubeAPIServerCIDR` to lock down | TCP 443, 6443 |

### What is blocked

- Agent-to-agent traffic: agent pods cannot communicate with each other or
  with unrelated services.
- Inbound connections to agents: all agent ingress is denied.
- Non-HTTPS egress: plain HTTP (port 80) is blocked by default. If your
  environment uses internal registries on port 80, add a rule via
  `networkPolicy.agent.extraEgressRules`.
- With `networkPolicy.agent.egressRules` set: any agent egress that neither
  that list nor `extraEgressRules` allows, DNS included.
- Controller access from arbitrary sources: webhook and metrics ingress can
  be restricted to specific CIDRs or pod selectors.

### Hardening recommendations

- Set `kubeAPIServerCIDR`: the default (`0.0.0.0/0`) allows the controller
  to reach any IP on ports 443/6443. Lock it down to your cluster's API server IP.
- Restrict egress by FQDN: where supported by your CNI (e.g. Cilium),
  restrict agent egress to specific FQDNs such as `api.anthropic.com`,
  `api.github.com`, and your SCM host.
- Set `webhookSourceCIDR`: restrict webhook ingress to your SCM provider's
  IP ranges (e.g. GitHub's documented webhook IPs).

---

## Secret management

Secrets are injected into agent pods via Kubernetes `SecretKeyRef` references,
never as plain-text environment variables in the Job spec. The JobBuilder's
`buildEnvFromSources` function sources secrets from named Kubernetes Secrets:

```go
// Each secret is injected via a SecretRef, never as a literal value.
sources = append(sources, corev1.EnvFromSource{
    SecretRef: &corev1.SecretEnvSource{
        LocalObjectReference: corev1.LocalObjectReference{
            Name: secretName,
        },
    },
})
```

Hard rules:

- No secrets in logs: structured logging (via `slog`) does not include
  secret values. Log fields are explicitly chosen; there is no catch-all
  serialisation of request bodies.
- No secrets in prompts: API keys are injected as environment variables,
  never included in the task description or agent prompt.
- No secrets in container images: images contain no baked-in credentials.

For production deployments, integrate with an external secrets manager:

- HashiCorp Vault: use the Vault Agent injector or CSI driver.
- AWS Secrets Manager: use IRSA with the AWS Secrets Store CSI driver.
- External Secrets Operator: synchronises external secret stores to
  Kubernetes Secrets, giving one interface whatever the backend.

---

## Input validation

All external input is treated as untrusted. The controller validates ticket
content before it reaches an agent.

**Controller-level validation:**

- Repository URL must match an entry in `guardrails.allowed_repos` (glob
  matching via `matchGlob`).
- When the ticket has a task type, it must be in
  `guardrails.allowed_task_types`. A ticket with no task type is not checked
  against this list.
- A ticket with no repository URL is rejected, unless Osmia can find one in
  the description or ask for it in Slack.

**Command blocking** (`block-dangerous-commands.sh`):

The following patterns are blocked by default in the PreToolUse Bash hook:

| Pattern | Reason |
|---|---|
| `rm -rf /`, `rm -rf /*` | Filesystem destruction |
| `curl\|bash`, `wget\|sh` | Remote code execution |
| `eval`, `sudo` | Privilege escalation |
| `chmod 777` | Insecure permissions |
| `git push --force` to main/master | Destructive SCM operations |
| `mkfs.*`, `dd if=.*/dev/` | Disk/device manipulation |
| Fork bomb patterns | Denial of service |

**Sensitive file blocking** (`block-sensitive-files.sh`):

Writes to the following paths are blocked by default:

- `.env*`: environment files containing secrets
- `**/credentials/**`, `**/secrets/**`: credential directories
- `*.pem`, `*.key`, `*.p12`, `*.pfx`, `*.jks`, `*.keystore`: cryptographic keys

Both blocked-command and blocked-file lists are configurable via the engine
configuration and the `BLOCKED_FILE_PATTERNS` environment variable.

---

## Image security

### Controller image

The controller (`docker/controller/Dockerfile`) uses a multi-stage build:

1. Builder stage: `golang:1.23-alpine` compiles the binary with
   `-trimpath -ldflags="-s -w"`, stripping debug information and file paths.
2. Runtime stage: `gcr.io/distroless/static-debian12:nonroot` contains no
   shell, no package manager, and no unnecessary libraries. The `nonroot` tag
   makes the image run as a non-root user by default.

### Agent image

The Claude Code engine image (`docker/engine-claude-code/Dockerfile`) uses
`node:22-slim` as a base (required for the Claude Code CLI), installs only
the tools it needs (`git`, `jq`, `gh`), and creates a dedicated non-root user
(`osmia`, UID 10000).

### Image signing and provenance

For production deployments, the following practices are recommended:

- cosign: sign all images with `cosign sign` and verify signatures in your
  admission controller (e.g. Kyverno, Gatekeeper).
- SBOM generation: generate software bills of materials with `syft` for
  every image build, so vulnerabilities can be tracked downstream.
- Vulnerability scanning: integrate `trivy`, `grype`, or your preferred
  scanner into CI. Fail builds on critical/high CVEs.
- Pinned base images: use image digests (`@sha256:...`) rather than mutable
  tags for reproducible builds.

---

## Multi-tenancy security

In multi-tenant deployments, each tenant should be isolated to prevent data
leakage and resource contention.

**Namespace isolation:**

- Deploy each tenant's workloads in a dedicated Kubernetes namespace.
- Apply NetworkPolicies per namespace to prevent cross-namespace traffic.

**RBAC separation:**

- Each tenant's service account should only have access to resources within its
  own namespace.
- Use `RoleBinding` (namespace-scoped) rather than `ClusterRoleBinding` for
  tenant-specific access.

**Secret isolation:**

- Secrets are namespace-scoped in Kubernetes by default. Make sure no
  `ClusterRoleBinding` grants cross-namespace secret access to tenant service
  accounts.

**Resource quotas:**

```yaml
apiVersion: v1
kind: ResourceQuota
metadata:
  name: osmia-tenant-quota
  namespace: tenant-a
spec:
  hard:
    requests.cpu: "8"
    requests.memory: 16Gi
    limits.cpu: "16"
    limits.memory: 32Gi
    count/jobs.batch: "10"
```

**Compute isolation (optional):**

For workloads requiring stronger isolation, use dedicated node pools with taints:

```yaml
# Karpenter NodePool example
apiVersion: karpenter.sh/v1beta1
kind: NodePool
metadata:
  name: tenant-a-agents
spec:
  template:
    spec:
      taints:
        - key: osmia.io/agent
          effect: NoSchedule
      requirements:
        - key: kubernetes.io/arch
          operator: In
          values: ["amd64"]
```

The JobBuilder adds a toleration for `osmia.io/agent`, so agent
pods will schedule onto dedicated nodes when available.

---

## RBAC

The controller's service account (`charts/osmia/templates/rbac.yaml`) follows
the principle of least privilege:

| API Group | Resources | Verbs | Rationale |
|---|---|---|---|
| `batch` | `jobs` | create, delete, get, list, watch, update, patch | Manage agent job lifecycle |
| `""` (core) | `pods`, `pods/log` | get, list, watch | Monitor agent pod status and retrieve logs |
| `""` (core) | `configmaps` | get, list, watch, create, update, patch | Store controller state and configuration |
| `""` (core) | `secrets` | get, list, watch | Read secrets for injection into agent pods |
| `""` (core) | `serviceaccounts` | get | Check at startup that the account named by `execution.service_account_name` exists |
| `coordination.k8s.io` | `leases` | get, list, watch, create, update, patch, delete | Leader election (RBAC granted ahead of implementation; leader election itself is not yet implemented, see [roadmap](roadmap.md#leader-election-controller-ha)) |

Key constraints:

- The controller cannot create or modify Deployments, DaemonSets, or other
  workload types, only batch Jobs.
- The controller cannot create or modify Secrets, only read them.
- The controller cannot create or modify Namespaces, Nodes, or
  cluster-scoped resources beyond its own ClusterRole.
- For multi-tenant deployments, consider scoping the binding to a `Role` +
  `RoleBinding` per namespace instead of a `ClusterRole` + `ClusterRoleBinding`.

---

## Audit logging

Osmia uses Go's standard `slog` package with structured JSON output for all
controller logs. Every significant action is logged with contextual fields:

```json
{
  "time": "2026-02-26T10:15:30Z",
  "level": "INFO",
  "msg": "job created",
  "ticket_id": "TICKET-1234",
  "engine": "claude-code",
  "job": "osmia-tr-TICKET-1234-1740564930000",
  "task_run_id": "tr-TICKET-1234-1740564930000"
}
```

Logged events include:

- Ticket polling and processing decisions
- Guard rail rejections (with reason)
- Job creation, completion, and failure
- Watchdog anomaly detections and actions taken
- Retry attempts
- Notification dispatch results

**Recommendations for production:**

- Forward controller logs to a centralised log aggregation system (e.g. Loki,
  Elasticsearch, Datadog) for retention and analysis.
- Enable Kubernetes audit logging at the API server level to capture all resource
  creation and modification events.
- Set up alerts on guard rail rejection events, watchdog terminations, and
  repeated job failures.
- Retain logs for a minimum of 90 days to support incident investigation.

---

## Vulnerability disclosure

If you discover a security vulnerability in Osmia, please report it
responsibly. See the [Security Policy](security-policy.md) for our disclosure process.

Do not open public issues for security vulnerabilities.
