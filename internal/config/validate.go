package config

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/api/resource"
	apivalidation "k8s.io/apimachinery/pkg/api/validation"
	metav1validation "k8s.io/apimachinery/pkg/apis/meta/v1/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"

	"github.com/unitaryai/osmia/internal/agentstream/adapters"
	"github.com/unitaryai/osmia/pkg/engine"
	"github.com/unitaryai/osmia/pkg/engine/command"
)

// validateNonNegativeFloat returns an error if v < 0.
func validateNonNegativeFloat(name string, v float64) error {
	if v < 0 {
		return fmt.Errorf("%s must not be negative, got %v", name, v)
	}
	return nil
}

// validateFraction returns an error if v is not in [0.0, 1.0].
func validateFraction(name string, v float64) error {
	if v < 0.0 || v > 1.0 {
		return fmt.Errorf("%s must be between 0.0 and 1.0, got %v", name, v)
	}
	return nil
}

// validateStorePath returns an error if path contains ".." components,
// which could allow directory traversal attacks.
func validateStorePath(name, path string) error {
	// Check with forward slash (always valid on all platforms).
	for _, component := range strings.Split(path, "/") {
		if component == ".." {
			return fmt.Errorf("%s contains directory traversal component %q", name, "..")
		}
	}
	// Also check with the OS path separator if it differs from "/".
	if os.PathSeparator != '/' {
		for _, component := range strings.Split(path, string(os.PathSeparator)) {
			if component == ".." {
				return fmt.Errorf("%s contains directory traversal component %q", name, "..")
			}
		}
	}
	return nil
}

// validateCallbacks refuses negative limits, allowed hosts that are not bare
// host names, which would never match a callback URL's host, and allowed hosts
// without a signing secret, which would never be sent a callback.
func validateCallbacks(cb CallbacksConfig) error {
	limits := []struct {
		name  string
		value int
	}{
		{"callbacks.max_attempts", cb.MaxAttempts},
		{"callbacks.max_findings_bytes", cb.MaxFindingsBytes},
		{"callbacks.request_timeout_seconds", cb.RequestTimeoutSeconds},
	}
	for _, l := range limits {
		if l.value < 0 {
			return fmt.Errorf("%s must not be negative, got %d", l.name, l.value)
		}
	}
	for _, host := range cb.AllowedHosts {
		if strings.TrimSpace(host) == "" || strings.ContainsAny(host, "/:@ ") {
			return fmt.Errorf("callbacks.allowed_hosts entry %q must be a bare host name, without scheme, port or path", host)
		}
	}
	if cb.SigningSecretKey != "" && cb.SigningSecret == "" {
		return fmt.Errorf("callbacks.signing_secret_key is set but callbacks.signing_secret is not")
	}
	return validateCallbacksComplete(cb)
}

// validateCallbacksComplete refuses callbacks that are only half configured.
// A callback needs both a signing secret and an allowed host, so with only
// one of them every callback would be refused, which an operator who asked
// for callbacks would easily miss. Setting neither turns callbacks off.
func validateCallbacksComplete(cb CallbacksConfig) error {
	hasSecret := cb.SigningSecret != ""
	hasHosts := len(cb.AllowedHosts) > 0
	if hasHosts && !hasSecret {
		return fmt.Errorf("callbacks.allowed_hosts is set but callbacks.signing_secret is not")
	}
	if hasSecret && !hasHosts {
		return fmt.Errorf("callbacks.signing_secret is set but callbacks.allowed_hosts is empty")
	}
	return nil
}

// claudeCodeEngine is the name the Claude Code engine is registered under.
const claudeCodeEngine = "claude-code"

// validateClaudeCodeBedrock requires the bedrock method to name its region and
// every model, since Claude Code's own Bedrock defaults are cross-region, and
// refuses an API key alongside it. Models are refused without Bedrock, where
// they would be ignored, as is a method that is bedrock only once case and
// surrounding whitespace are ignored.
func validateClaudeCodeBedrock(cc *ClaudeCodeEngineConfig) error {
	if cc.Auth.Method != AuthMethodBedrock {
		return validateClaudeCodeNotBedrock(cc)
	}
	required := []struct{ field, value string }{
		{"engines.claude-code.auth.bedrock_region", cc.Auth.BedrockRegion},
		{"engines.claude-code.models.main", cc.Models.Main},
		{"engines.claude-code.models.opus", cc.Models.Opus},
		{"engines.claude-code.models.sonnet", cc.Models.Sonnet},
		{"engines.claude-code.models.haiku", cc.Models.Haiku},
	}
	for _, r := range required {
		if strings.TrimSpace(r.value) == "" {
			return fmt.Errorf("%s is required when engines.claude-code.auth.method is %q", r.field, AuthMethodBedrock)
		}
	}
	forbidden := []struct{ field, value string }{
		{"engines.claude-code.auth.api_key_secret", cc.Auth.APIKeySecret},
		{"engines.claude-code.auth.api_key_key", cc.Auth.APIKeyKey},
	}
	for _, f := range forbidden {
		if f.value != "" {
			return fmt.Errorf("%s must not be set when engines.claude-code.auth.method is %q", f.field, AuthMethodBedrock)
		}
	}
	return validateClaudeCodeFallbackModel(cc)
}

// validateClaudeCodeFallbackModel requires a fallback model, when set, to be
// one of the pinned Bedrock models, so it cannot leave the region.
func validateClaudeCodeFallbackModel(cc *ClaudeCodeEngineConfig) error {
	m := cc.Models
	switch cc.FallbackModel {
	case "", m.Main, m.Opus, m.Sonnet, m.Haiku:
		return nil
	}
	return fmt.Errorf("engines.claude-code.fallback_model must be one of engines.claude-code.models when engines.claude-code.auth.method is %q", AuthMethodBedrock)
}

// validateClaudeCodeNotBedrock refuses a method that differs from bedrock only
// in case or surrounding whitespace, and the settings only bedrock uses.
func validateClaudeCodeNotBedrock(cc *ClaudeCodeEngineConfig) error {
	if strings.EqualFold(strings.TrimSpace(cc.Auth.Method), AuthMethodBedrock) {
		return fmt.Errorf("engines.claude-code.auth.method %q must be written exactly %q", cc.Auth.Method, AuthMethodBedrock)
	}
	if cc.Models != (ClaudeCodeModels{}) {
		return fmt.Errorf("engines.claude-code.models is only used when engines.claude-code.auth.method is %q", AuthMethodBedrock)
	}
	if cc.AllowOtherEngines {
		return fmt.Errorf("engines.claude-code.allow_other_engines is only used when engines.claude-code.auth.method is %q", AuthMethodBedrock)
	}
	return nil
}

// validateOnlyClaudeCodeEngine refuses every setting that could give a task
// to an engine other than Claude Code: the default, the fallback chain, the
// tournament judge, the incident triage engine, the engines review tasks may
// ask for, and any other engine's block, since a registered engine can be
// chosen by a ticket label, by routing or as a tournament candidate.
func validateOnlyClaudeCodeEngine(c *Config) error {
	if d := c.Engines.Default; d != "" && d != claudeCodeEngine {
		return otherEngineError("engines.default")
	}
	for i, name := range c.Engines.FallbackEngines {
		if name != claudeCodeEngine {
			return otherEngineError(fmt.Sprintf("engines.fallback_engines[%d]", i))
		}
	}
	ce := c.CompetitiveExecution
	if ce.Enabled && ce.JudgeEngine != "" && ce.JudgeEngine != claudeCodeEngine {
		return otherEngineError("competitive_execution.judge_engine")
	}
	if e := c.IncidentTriage.Engine; e != "" && e != claudeCodeEngine {
		return otherEngineError("incident_triage.engine")
	}
	for i, name := range c.ReviewTasks.AllowedEngines {
		if c.ReviewTasks.Enabled && name != claudeCodeEngine {
			return otherEngineError(fmt.Sprintf("review_tasks.allowed_engines[%d]", i))
		}
	}
	blocks := []struct {
		field string
		set   bool
	}{
		{"engines.aider", c.Engines.Aider != nil},
		{"engines.cline", c.Engines.Cline != nil},
		{"engines.codex", c.Engines.Codex != nil},
		{"engines.command", c.Engines.Command != nil},
		{"engines.opencode", c.Engines.OpenCode != nil},
	}
	for _, b := range blocks {
		if b.set {
			return otherEngineError(b.field)
		}
	}
	return nil
}

// otherEngineError refuses field, which could give a task to an engine that
// calls its own provider outside the Bedrock region.
func otherEngineError(field string) error {
	return fmt.Errorf("%s lets an engine other than %q take a task outside the Bedrock region, which is refused when engines.claude-code.auth.method is %q unless engines.claude-code.allow_other_engines is true", field, claudeCodeEngine, AuthMethodBedrock)
}

// trimClaudeCodeModelSettings trims the region and model names in place, so
// the values validated are the values the agent is given.
func trimClaudeCodeModelSettings(cc *ClaudeCodeEngineConfig) {
	cc.AgentTeams.TeammateModel = strings.TrimSpace(cc.AgentTeams.TeammateModel)
	cc.Auth.BedrockRegion = strings.TrimSpace(cc.Auth.BedrockRegion)
	cc.FallbackModel = strings.TrimSpace(cc.FallbackModel)
	cc.Models.Main = strings.TrimSpace(cc.Models.Main)
	cc.Models.Opus = strings.TrimSpace(cc.Models.Opus)
	cc.Models.Sonnet = strings.TrimSpace(cc.Models.Sonnet)
	cc.Models.Haiku = strings.TrimSpace(cc.Models.Haiku)
}

// Validate checks all configuration fields for correctness.
// It is called automatically by Load after unmarshalling.
func (c *Config) Validate() error {
	if source := c.Concurrency.KeyFrom; source != nil {
		source.CustomField = strings.TrimSpace(source.CustomField)
		if source.CustomField == "" || c.Ticketing.Backend != "shortcut" {
			return fmt.Errorf("concurrency.key_from requires a custom_field name and the shortcut ticketing backend")
		}
		if c.TaskRunStore.Backend != "sqlite" {
			return fmt.Errorf("concurrency.key_from requires taskrun_store.backend sqlite")
		}
		if c.CompetitiveExecution.Enabled {
			return fmt.Errorf("concurrency.key_from cannot be combined with competitive_execution")
		}
	}

	if cfg := c.Engines.Command; cfg != nil {
		if err := validateCommandBackend(cfg, c.Execution.Backend); err != nil {
			return err
		}
		if cfg.ServiceAccountToken && c.Execution.ServiceAccountName == "" {
			// The namespace's default account may carry the controller's rights.
			return fmt.Errorf("engines.command.service_account_token requires execution.service_account_name")
		}
		if err := cfg.Validate(); err != nil {
			return fmt.Errorf("engines.command: %w", err)
		}
		if c.CompetitiveExecution.Enabled && cfg.UsesRepositorySecrets() {
			return fmt.Errorf("competitive_execution cannot be enabled with per_repository secret references")
		}
		if err := validateResources("engines.command", cfg.ResourceRequests, cfg.ResourceLimits); err != nil {
			return err
		}
		for _, sidecar := range cfg.Sidecars {
			prefix := fmt.Sprintf("engines.command.sidecars[%s]", sidecar.Name)
			if err := validateResources(prefix, sidecar.ResourceRequests, sidecar.ResourceLimits); err != nil {
				return err
			}
		}
	} else if c.Engines.Default == command.Name ||
		slices.Contains(c.Engines.FallbackEngines, command.Name) ||
		c.IncidentTriage.Engine == command.Name {
		return fmt.Errorf("engines.command is required when the command engine is selected")
	}

	for _, name := range []string{"claude-code", "codex", "aider", "opencode", "cline"} {
		requests, limits := c.Engines.ResourcesFor(name)
		if err := validateResources("engines."+name, requests, limits); err != nil {
			return err
		}
	}

	// Reject malformed agent pod annotations at startup. Otherwise the first
	// sign would be every agent Job failing to create.
	if errs := apivalidation.ValidateAnnotations(c.Execution.PodAnnotations, field.NewPath("execution", "pod_annotations")); len(errs) > 0 {
		return errs.ToAggregate()
	}

	if name := c.Execution.ServiceAccountName; name != "" {
		if msgs := apivalidation.ValidateServiceAccountName(name, false); len(msgs) > 0 {
			return field.Invalid(field.NewPath("execution", "service_account_name"), name, strings.Join(msgs, "; "))
		}
	}

	// Reject a malformed agent node selector at startup, for the same reason.
	if errs := metav1validation.ValidateLabels(c.Execution.NodeSelector, field.NewPath("execution", "node_selector")); len(errs) > 0 {
		return errs.ToAggregate()
	}

	if err := validateNonNegativeFloat("guardrails.max_job_duration_minutes", float64(c.GuardRails.MaxJobDurationMinutes)); err != nil {
		return err
	}

	if err := validateNonNegativeFloat("guardrails.max_cost_per_job", c.GuardRails.MaxCostPerJob); err != nil {
		return err
	}

	if c.Routing.EpsilonGreedy != 0 {
		if err := validateFraction("routing.epsilon_greedy", c.Routing.EpsilonGreedy); err != nil {
			return err
		}
	}

	if c.Memory.PruneThreshold != 0 {
		if err := validateFraction("memory.prune_threshold", c.Memory.PruneThreshold); err != nil {
			return err
		}
	}

	if err := validateCallbacks(c.Callbacks); err != nil {
		return err
	}

	if err := validateReviewTasks(c); err != nil {
		return err
	}

	if c.CompetitiveExecution.DefaultCandidates != 0 && c.CompetitiveExecution.DefaultCandidates < 2 {
		return fmt.Errorf("competitive_execution.default_candidates must be 0 or >= 2")
	}

	if c.PRM.HintFilePath != "" {
		if err := validateStorePath("prm.hint_file_path", c.PRM.HintFilePath); err != nil {
			return err
		}
	}

	if c.Routing.StorePath != "" {
		if err := validateStorePath("routing.store_path", c.Routing.StorePath); err != nil {
			return err
		}
	}

	if c.Memory.StorePath != "" {
		if err := validateStorePath("memory.store_path", c.Memory.StorePath); err != nil {
			return err
		}
	}

	if _, ok := c.Ticketing.Config["task_file"]; ok {
		return fmt.Errorf("ticketing.config.task_file is no longer supported; use ticketing.backend=local with ticketing.config.store_path and optional ticketing.config.seed_file")
	}

	if c.Ticketing.Backend == "local" {
		storePath, ok := c.Ticketing.Config["store_path"].(string)
		if !ok || storePath == "" {
			return fmt.Errorf("ticketing.config.store_path is required when ticketing.backend is %q", c.Ticketing.Backend)
		}
		if err := validateStorePath("ticketing.config.store_path", storePath); err != nil {
			return err
		}
		if rawSeedFile, exists := c.Ticketing.Config["seed_file"]; exists {
			seedFile, ok := rawSeedFile.(string)
			if !ok {
				return fmt.Errorf("ticketing.config.seed_file must be a string")
			}
			if seedFile != "" {
				if err := validateStorePath("ticketing.config.seed_file", seedFile); err != nil {
					return err
				}
			}
		}
	}

	if c.Ticketing.Backend == "shortcut" {
		labels, _ := c.Ticketing.Config["labels"].([]any)
		for _, l := range labels {
			if s, ok := l.(string); ok && strings.TrimSpace(s) == "" {
				return fmt.Errorf("ticketing.config.labels on the shortcut backend must not contain a blank entry, which would match no story")
			}
		}
	}

	if c.Engines.ClaudeCode != nil {
		sp := c.Engines.ClaudeCode.SessionPersistence
		if sp.Enabled {
			switch sp.Backend {
			case "shared-pvc", "per-taskrun-pvc":
				// supported
			case "s3":
				return fmt.Errorf("engines.claude-code.session_persistence.backend %q is not yet supported; use \"shared-pvc\" or \"per-taskrun-pvc\"", sp.Backend)
			case "":
				return fmt.Errorf("engines.claude-code.session_persistence.backend must be set when session persistence is enabled")
			default:
				return fmt.Errorf("engines.claude-code.session_persistence.backend %q is not recognised; use \"shared-pvc\" or \"per-taskrun-pvc\"", sp.Backend)
			}
		}
	}

	if c.ReviewResponse.Enabled && c.ReviewResponse.MinSeverity != "" {
		switch c.ReviewResponse.MinSeverity {
		case "info", "warning", "error":
			// valid
		default:
			return fmt.Errorf("review_response.min_severity must be one of info|warning|error, got %q", c.ReviewResponse.MinSeverity)
		}
	}

	for i, author := range c.ReviewResponse.BotAuthors {
		if strings.TrimSpace(author) == "" {
			return fmt.Errorf("review_response.bot_authors[%d] must not be blank", i)
		}
	}

	for i, pat := range c.ReviewResponse.IgnoreSummaryAuthors {
		if strings.TrimSpace(pat) == "" {
			return fmt.Errorf("review_response.ignore_summary_authors[%d] must not be blank", i)
		}
		if _, err := regexp.Compile(pat); err != nil {
			return fmt.Errorf("review_response.ignore_summary_authors[%d] is not a valid regex: %w", i, err)
		}
	}

	if p := c.SCM.BranchPrefix; p != "" {
		if strings.ContainsAny(p, " \t\n\r~^:?*[\\") {
			return fmt.Errorf("scm.branch_prefix contains invalid git ref characters: %q", p)
		}
	}

	if cc := c.Engines.ClaudeCode; cc != nil {
		trimClaudeCodeModelSettings(cc)
		if err := validateClaudeCodeBedrock(cc); err != nil {
			return err
		}
		if cc.Auth.Method == AuthMethodBedrock && c.ReviewTasks.Enabled {
			if err := validateReviewTasksBedrock(c); err != nil {
				return err
			}
		}
		if cc.Auth.Method == AuthMethodBedrock && !cc.AllowOtherEngines {
			if err := validateOnlyClaudeCodeEngine(c); err != nil {
				return err
			}
		}
	}
	if c.MergeRelease.ActiveDeadlineSeconds < 0 {
		return fmt.Errorf("merge_release.active_deadline_seconds must not be negative")
	}
	if c.MergeRelease.Enabled {
		if c.Engines.Command == nil {
			return fmt.Errorf("merge_release requires engines.command")
		}
		if c.MergeRelease.ActiveDeadlineSeconds == 0 && c.Engines.Command.ActiveDeadlineSeconds <= 0 && c.GuardRails.MaxJobDurationMinutes <= 0 {
			return fmt.Errorf("merge_release requires a positive job deadline in merge_release.active_deadline_seconds, engines.command.active_deadline_seconds or guardrails.max_job_duration_minutes")
		}
		if err := command.ValidateArgv("merge_release.command", c.MergeRelease.Command); err != nil {
			return err
		}
		if len(c.MergeRelease.AllowedAuthors) == 0 {
			return fmt.Errorf("merge_release.allowed_authors must contain at least one scm username")
		}
		for _, author := range c.MergeRelease.AllowedAuthors {
			if strings.TrimSpace(author) == "" || strings.TrimSpace(author) != author {
				return fmt.Errorf("merge_release.allowed_authors must contain non-blank scm usernames without surrounding whitespace")
			}
		}
		if strings.TrimSpace(c.MergeRelease.TargetBranch) == "" || strings.TrimSpace(c.MergeRelease.TargetBranch) != c.MergeRelease.TargetBranch {
			return fmt.Errorf("merge_release.target_branch must be a non-blank branch name without surrounding whitespace")
		}
	}
	if judge := c.CompetitiveExecution.JudgeEngine; c.CompetitiveExecution.Enabled && judge != "" {
		if _, ok := adapters.ForEngine(c.Engines.configuredPromptEngine(judge)); !ok {
			return fmt.Errorf("competitive_execution.judge_engine must name a configured prompt engine with a readable decision stream")
		}
	}

	if g := c.Webhook.Generic; g != nil {
		switch g.AuthMode {
		case "hmac", "bearer", "svix":
			// valid
		case "":
			return fmt.Errorf("webhook.generic.auth_mode is required (must be \"hmac\", \"bearer\", or \"svix\")")
		default:
			return fmt.Errorf("webhook.generic.auth_mode %q is not supported (must be \"hmac\", \"bearer\", or \"svix\")", g.AuthMode)
		}
		if g.Secret == "" {
			return fmt.Errorf("webhook.generic.secret is required")
		}
	}

	if c.Shadow && c.Webhook.Enabled && c.Webhook.IncidentIO != nil {
		return fmt.Errorf("shadow mode cannot be used with incident triage intake")
	}
	if c.Shadow && len(c.Notifications.Channels) > 0 {
		return fmt.Errorf("shadow mode requires notifications.channels to be empty")
	}
	if c.Shadow && c.TaskRunStore.Backend != "sqlite" {
		return fmt.Errorf("shadow mode requires taskrun_store.backend to be sqlite")
	}

	switch c.TaskRunStore.Backend {
	case "", "memory", "sqlite":
		// supported
	case "postgres":
		return fmt.Errorf("taskrun_store.backend %q is not yet supported; use \"memory\" or \"sqlite\"", c.TaskRunStore.Backend)
	default:
		return fmt.Errorf("taskrun_store.backend %q is not recognised; use \"memory\" or \"sqlite\"", c.TaskRunStore.Backend)
	}
	if c.MergeRelease.Enabled && c.TaskRunStore.Backend == "memory" {
		return fmt.Errorf("merge_release requires a durable taskrun store")
	}
	if (c.TaskRunStore.Backend == "sqlite" || c.MergeRelease.Enabled) && c.TaskRunStore.SQLite.Path != "" {
		if !filepath.IsAbs(c.TaskRunStore.SQLite.Path) {
			return fmt.Errorf("taskrun_store.sqlite.path must be an absolute path, got %q", c.TaskRunStore.SQLite.Path)
		}
	}

	if i := c.Webhook.IncidentIO; i != nil {
		switch i.AuthMode {
		case "svix":
			// valid
		case "":
			return fmt.Errorf("webhook.incident_io.auth_mode is required (must be \"svix\")")
		default:
			return fmt.Errorf("webhook.incident_io.auth_mode %q is not supported (must be \"svix\")", i.AuthMode)
		}
		if i.Secret == "" {
			return fmt.Errorf("webhook.incident_io.secret is required")
		}
	}

	return nil
}

func validateCommandBackend(cfg *command.Config, backend string) error {
	if len(cfg.Sidecars) > 0 && backend != "" && backend != "job" {
		return fmt.Errorf("engines.command.sidecars require execution.backend: job, got %q", backend)
	}
	if cfg.ServiceAccountToken && backend != "" && backend != "job" {
		return fmt.Errorf("engines.command.service_account_token requires execution.backend: job, got %q", backend)
	}
	if backend == "sandbox" {
		for _, volume := range cfg.Volumes {
			if volume.ConfigMapName != "" || volume.MountPath == "" {
				return fmt.Errorf("execution.backend: sandbox requires mounted emptyDir command volumes")
			}
		}
	}
	return nil
}

func validateResources(prefix string, requests, limits engine.Resources) error {
	for _, setting := range []struct{ field, value string }{
		{"resource_requests.cpu", requests.CPU},
		{"resource_requests.memory", requests.Memory},
		{"resource_limits.cpu", limits.CPU},
		{"resource_limits.memory", limits.Memory},
	} {
		if setting.value == "" {
			continue
		}
		quantity, err := resource.ParseQuantity(setting.value)
		if err != nil || quantity.Sign() < 0 {
			return fmt.Errorf("%s.%s must be a non-negative resource quantity", prefix, setting.field)
		}
	}

	// Kubernetes rejects a pod whose request is above its limit.
	for _, pair := range []struct{ field, request, limit string }{
		{"cpu", requests.CPU, limits.CPU},
		{"memory", requests.Memory, limits.Memory},
	} {
		if pair.request == "" || pair.limit == "" {
			continue
		}
		request, limit := resource.MustParse(pair.request), resource.MustParse(pair.limit)
		if request.Cmp(limit) > 0 {
			return fmt.Errorf("%s.resource_requests.%s must not exceed resource_limits.%s", prefix, pair.field, pair.field)
		}
	}
	return nil
}
