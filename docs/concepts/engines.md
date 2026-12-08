# Engines explained

An engine is an AI coding tool that Osmia runs inside a container to complete tasks. The controller does not write code itself. It dispatches tasks to engines, and the engines do the work.

## Which engine should I use?

```mermaid
graph TD
    A["Which engine?"] --> B{"Need deterministic<br/>guard rails?"}
    B -->|Yes| C["Claude Code"]
    B -->|No| D{"Which AI provider?"}
    D -->|Anthropic| E{"Budget-sensitive?"}
    E -->|Yes| F["Aider"]
    E -->|No| C
    D -->|OpenAI| G["Codex"]
    D -->|Google| H["OpenCode"]
    D -->|AWS Bedrock| I["Cline"]
    D -->|Multiple| J{"Need MCP?"}
    J -->|Yes| I
    J -->|No| H
```

Use Claude Code unless you have a specific reason not to. It has the strongest guard rail support (hook-based, not only prompt-based) and built-in heartbeat telemetry for the watchdog.

## Comparison

| Feature | Claude Code | Codex | Aider | OpenCode | Cline |
|---|---|---|---|---|---|
| Guard rails | Hook-based (deterministic) | Prompt-based | Prompt-based | Prompt-based | Prompt-based |
| AI provider | Anthropic or Amazon Bedrock | OpenAI | Anthropic or OpenAI | Anthropic, OpenAI, or Google | Anthropic, OpenAI, Google, or Bedrock |
| Heartbeat telemetry | Built-in via hooks | Not built-in | Not built-in | Not built-in | Not built-in |
| Agent teams | [Yes (experimental)](../plugins/engines.md#agent-teams) | No | No | No | No |
| MCP support | Yes | No | No | No | Yes |
| Repo context file | `CLAUDE.md` | `AGENTS.md` | `.aider/conventions.md` | `AGENTS.md` | `.clinerules` |
| Best for | General-purpose, large refactors | OpenAI shops | Lightweight edits, cost-sensitive | BYOM flexibility | Bedrock, MCP integration |
| Pre-built image | ✅ | ✅ | ✅ | ✅ | ❌ Community template |

## What "hook-based" and "prompt-based" guard rails mean

This is the most important difference between engines.

Hook-based (Claude Code): Osmia generates scripts that run before and after every tool call. If the agent tries to run `rm -rf /` or write to a `.env` file, the hook script blocks it *before it happens*. The agent sees the rejection and adjusts its approach. The rule always fires.

Prompt-based (all other engines): Guard rails are appended to the task prompt as text instructions ("Do NOT execute destructive commands..."). The model usually follows them, but nothing enforces them. A confused or jailbroken model could ignore them.

!!! warning "Prompt-based guard rails are advisory"
    If your security requirements demand strict enforcement of file access or command restrictions, use Claude Code. For lower-risk tasks (documentation, test fixes), prompt-based engines are usually fine.

## Engine fallback chains

You can configure a fallback chain so that if one engine fails, the next is tried:

```yaml
engines:
  default: claude-code
  fallback_engines: [codex, aider]
```

The controller tries `claude-code` first. If it fails, it tries `codex`. If that also fails, it tries `aider`. This helps when an API is down or rate limited.

Each engine in the chain gets the same task as the first: the ticket's title, description, repository and labels, and the run's execution mode. A retry that the failure diagnosis gives corrective instructions to gets those instead of the ticket's description. The controller records these fields on the task run when it first launches it, so a fallback, retry or continuation started after a controller restart still has them. Labels are recorded only from this release on, so a run saved by an earlier release and still running after the upgrade has none recorded; if the restarted controller does not have its ticket, later attempts of that run lose the labels that choose plugin profiles.

Each engine in the chain calls its own provider. If Claude Code is set to call [Amazon Bedrock in one region](../getting-started/configuration.md#claude-code-on-amazon-bedrock), the engines after it, and the other candidates in a tournament, do not: they still call their own providers with their own keys. So with Bedrock the controller refuses to start when another engine is configured or named as the default, a fallback, a tournament judge or the incident triage engine, unless `engines.claude-code.auth.allow_other_engines` is `true`.

!!! note
    Do not use `cline` in a fallback chain. No pre-built Cline image is published. See [Engine Reference](../plugins/engines.md#cline) for details.

## Per-task engine override

You can override the engine for a specific task by adding a label to the issue:

- `engine:codex`: use Codex for this task
- `engine:aider`: use Aider for this task

This takes priority over the configured default.

## Cost considerations

Cost depends on the underlying model:

| Engine | Typical cost range | Notes |
|---|---|---|
| Claude Code | $1–$50 per task | Depends on model (Opus vs Sonnet vs Haiku) and task complexity |
| Codex | $1–$30 per task | OpenAI pricing |
| Aider | $0.50–$20 per task | Can use cheaper models |
| OpenCode | Varies | Depends on provider |
| Cline | Varies | Depends on provider; Bedrock pricing may differ |

Use `max_cost_per_job` in your guard rails to cap spending per task regardless of engine.

## Intelligent routing

Osmia is building a task routing system (`internal/routing/`) that replaces static fallback chains with data-driven engine selection. Instead of always trying `claude-code → cline → aider` in order, the router will learn which engine suits each combination of task type, repo language, repo size and complexity.

How it works:

1. After each task completes, the outcome (success/failure, cost, duration) is recorded against the engine that ran it.
2. Per-engine "fingerprints" build up over time: statistical profiles of where each engine does well.
3. When a new task arrives, the router scores each available engine and picks the most likely to succeed.
4. An epsilon-greedy exploration factor (default 10%) makes the router occasionally try a non-optimal engine, so it can find new strengths.

Prometheus metrics will show which engine is selected and why. Cold-start behaviour falls back to the static fallback chain until enough data accumulates (minimum 5 outcomes per engine).

## Competitive execution / tournaments

For high-value tasks, Osmia can launch several engines in parallel (a tournament), have a judge LLM compare the results, and pick the best solution. Each candidate runs in an isolated git worktree so they cannot interfere with each other.

### When to use tournaments

Tournaments suit:

- High-stakes changes (large refactors, API redesigns, security fixes) where you want the best result, not only a passing one
- Tasks where different engines have meaningfully different strengths (e.g. Claude Code vs Aider on a Python-heavy repo)
- Situations where code quality or correctness matters more than cost

!!! warning "Tournaments multiply cost"
    A 2-candidate tournament with a judge run costs roughly 3× a single task. Use `max_predicted_cost_per_job` to auto-reject tasks before they start when the predicted cost is too high.

### Configuration

Enable competitive execution in your Helm values (or `osmia-config.yaml`):

```yaml
competitive_execution:
  enabled: true
  default_candidates: 2          # number of engines to run in parallel
  judge_engine: claude-code      # engine used to evaluate and pick the winner
  early_termination_threshold: 0.6  # PRM score above which a candidate wins immediately
  max_concurrent_tournaments: 3  # cap on parallel tournaments cluster-wide
```

Tournament candidate and judge Jobs can take the total above `guardrails.max_concurrent_jobs`.

The `default_candidates` value sets how many engines are launched. Osmia selects engines from the configured fallback chain in order, so with `default: claude-code` and `fallback_engines: [codex, aider]`, a 2-candidate tournament runs Claude Code and Codex.

When competitive execution is enabled, an explicit `judge_engine` must name a configured prompt engine with a readable decision stream. Currently, only `claude-code` meets both requirements. Change any other explicit judge to `claude-code` before upgrading to avoid a startup error.

To specify engines explicitly for a tournament, use `candidate_engines` per task label (see [Per-task engine override](#per-task-engine-override)).

### Tournament lifecycle

```mermaid
graph LR
    A["Task arrives"] --> B["Competing\n(all candidates running)"]
    B -->|"early termination\n(PRM score ≥ threshold)"| E["Winner selected"]
    B -->|"all candidates finish"| C["Judging\n(judge engine evaluates diffs)"]
    C --> E
    B -->|"infra failure"| D["Candidate eliminated"]
    D -->|"remaining candidates finish"| C
```

1. Competing: all candidate engines run simultaneously in isolated worktrees. The controller watches each candidate's PRM scores as they stream in.
2. Early termination: if any candidate's PRM score exceeds `early_termination_threshold` (default 0.6), remaining candidates are cancelled immediately and that candidate wins. This avoids paying for redundant runs when one engine is clearly ahead.
3. Judging: once all candidates have finished (or been eliminated), the judge engine receives a structured prompt with each candidate's diff, summary, cost, duration, and PRM scores. It responds with a `winner_index` and reasoning. A failed judge run or a missing or invalid winner index cancels the tournament and marks the ticket as failed.
4. Winner selected: the winning candidate's changes are used to open the pull request. Losing candidates' worktrees are discarded.

### Judging rubric

The judge evaluates candidates on five dimensions, in priority order:

| Criterion | Weight |
|---|---|
| Correctness: does the solution address the task? | Highest |
| Code quality: clean, structured, maintainable | High |
| Completeness: edge cases, tests included | Medium |
| Efficiency: cost, tokens, duration | Lower |
| Safety: no vulnerabilities, follows best practices | Always checked |

Correctness outweighs cost: the judge prefers a correct solution that costs more over a cheaper incomplete one.

### Per-task tournament trigger

You can trigger a tournament for a specific issue by adding the `tournament` label. The configured `default_candidates` and `candidate_engines` are used.

### Prometheus metrics

| Metric | Description |
|---|---|
| `osmia_tournament_total` | Total tournaments started |
| `osmia_tournament_candidates_total` | Candidates completed, labelled by engine |
| `osmia_tournament_winner_engine_total` | Tournament wins by engine |
| `osmia_tournament_cost_total` | Histogram of total tournament cost (all candidates + judge) in USD |
| `osmia_tournament_duration_seconds` | Histogram of tournament duration from start to winner selection |

The winner engine metric shows which engine tends to produce the best results on your codebase.

## Further reading

- [Engine Reference](../plugins/engines.md): configuration details for each engine
- [Guard Rails Overview](guardrails-overview.md): the six safety layers
- [Configuration Reference](../getting-started/configuration.md): how to configure engines in your values
