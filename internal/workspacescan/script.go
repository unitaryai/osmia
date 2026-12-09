// Package workspacescan holds the scan that runs, in an init container,
// over a read_only task's checkout and context repositories before its
// agent starts, and reads back the report the scan leaves.
//
// The scan has two parts. The secret scan first withholds, with find, every
// file whose name matches engine.SecretFileNames, whatever it holds, then
// runs gitleaks with its default rules over what is left (see
// secretsConfig); every file either step matches is deleted, so the agent
// never sees it, and is listed in the report as withheld. The injection
// scan runs gitleaks with heuristic rules for text aimed at an AI reviewer;
// files it matches are kept, and the lines are listed in the report as
// flagged. The report names files, lines and rules only, never what matched.
//
// The report is the scan container's termination message, so the agent,
// which runs after it in another container, cannot change it. Kubernetes
// keeps at most 4096 bytes of it, so the scan lists as many entries as fit
// in reportBudgetBytes and always ends with a summary line holding the full
// counts. A report without the summary line is treated as a failed scan.
package workspacescan

import (
	"fmt"
	"strings"

	"github.com/unitaryai/osmia/pkg/engine"
)

// ContainerName is the name of the scan init container. The controller
// reads its termination message.
const ContainerName = "workspace-scan"

// ScratchPath is where the scan container mounts the scratch volume its
// configuration and partial reports are written to. It is never mounted in
// the agent's container.
const ScratchPath = "/scan"

// reportBudgetBytes is how much of the report the scan fills with entries
// before it only counts them. It leaves room below Kubernetes' 4096-byte
// limit on a termination message for the summary line.
const reportBudgetBytes = 3500

// Environment variables through which the scan script gets its
// configuration, so that nothing is ever interpolated into the script.
const (
	envSecretFileNames   = "OSMIA_SCAN_SECRET_FILE_NAMES"
	envSecretFileProgram = "OSMIA_SCAN_SECRET_FILE_PROGRAM"
	envSecretsConfig     = "OSMIA_SCAN_SECRETS_CONFIG"
	envInjectionConfig   = "OSMIA_SCAN_INJECTION_CONFIG"
	envWithheldTemplate  = "OSMIA_SCAN_WITHHELD_TEMPLATE"
	envFlaggedTemplate   = "OSMIA_SCAN_FLAGGED_TEMPLATE"
	envPathsTemplate     = "OSMIA_SCAN_PATHS_TEMPLATE"
	envReportBudgetBytes = "OSMIA_SCAN_REPORT_BUDGET_BYTES"
	envReportPath        = "OSMIA_SCAN_REPORT_PATH"
)

// reportPath is where the scan writes its report: the file Kubernetes
// reads a container's termination message from by default.
const reportPath = "/dev/termination-log"

// injectionRulePrefix starts the ID of every injection rule.
const injectionRulePrefix = "osmia-injection-"

// secretFileRuleID is the rule the report names for a file withheld for
// its name.
const secretFileRuleID = "osmia-secret-file"

// script runs the scan over the directories given as its arguments, from
// its working directory, ScratchPath in the scan container. It deletes
// every file the secret scan matches before it runs the injection scan, and
// writes the report to the path in OSMIA_SCAN_REPORT_PATH, the termination
// message in the scan container.
// Files named like secret files are found with find, not gitleaks, so that
// one is withheld wherever it is and whatever it holds: gitleaks never sees
// an empty file, or one it takes for a binary such as a zip archive. The
// find expression is built from OSMIA_SCAN_SECRET_FILE_NAMES, one name per
// line, inside withhold_secret_files, whose positional parameters are its
// own.
// Each gitleaks run gets its configuration with --config, which wins over a
// .gitleaks.toml in the scanned tree, and an empty directory as its ignore
// path; the scanned directories are ones the checkout and clone containers
// created, whose root holds no .gitleaksignore of the repository's. Inline
// gitleaks:allow comments are ignored, so the code under review cannot
// exempt itself. Any error fails the container, and so the pod, before the
// agent starts.
const script = `set -eu
printf '%s\n' "$` + envSecretFileNames + `" > secret-file-names
printf '%s' "$` + envSecretFileProgram + `" > secret-file.awk
printf '%s' "$` + envSecretsConfig + `" > secrets.toml
printf '%s' "$` + envInjectionConfig + `" > injection.toml
printf '%s' "$` + envWithheldTemplate + `" > withheld.tmpl
printf '%s' "$` + envFlaggedTemplate + `" > flagged.tmpl
printf '%s' "$` + envPathsTemplate + `" > paths.tmpl
mkdir -p ignore
: > withheld.jsonl
: > flagged.jsonl
scan() {
  gitleaks dir "$1" --config "$2" --report-format template --report-template "$3" --report-path part \
    --gitleaks-ignore-path "$PWD/ignore" --ignore-gitleaks-allow --max-decode-depth 2 \
    --redact --no-banner --log-level error --exit-code 0
}
withhold_secret_files() {
  dir=$1
  set --
  while IFS= read -r name; do
    [ -n "$name" ] || continue
    [ "$#" -eq 0 ] || set -- "$@" -o
    set -- "$@" -name "$name"
  done < secret-file-names
  find "$dir" -type f \( "$@" \) -exec awk -f secret-file.awk {} + >> withheld.jsonl
  find "$dir" -type f \( "$@" \) -print0 | xargs -0 -r rm -f --
}
for dir in "$@"; do
  withhold_secret_files "$dir"
  scan "$dir" secrets.toml withheld.tmpl
  cat part >> withheld.jsonl
  scan "$dir" secrets.toml paths.tmpl
  xargs -0 -r rm -f -- < part
done
for dir in "$@"; do
  scan "$dir" injection.toml flagged.tmpl
  cat part >> flagged.jsonl
done
awk -v budget="$` + envReportBudgetBytes + `" '
  seen[$0]++ { next }
  FILENAME == "withheld.jsonl" { withheld++ }
  FILENAME == "flagged.jsonl" { flagged++ }
  used + length($0) + 1 <= budget { print; used += length($0) + 1 }
  END { printf "{\"kind\":\"summary\",\"withheld\":%d,\"flagged\":%d}\n", withheld, flagged }
' withheld.jsonl flagged.jsonl > "$` + envReportPath + `"
tail -n 1 "$` + envReportPath + `"
`

// Command returns the scan container's command: the script, run over dirs.
func Command(dirs ...string) []string {
	return append([]string{"/bin/sh", "-c", script, ContainerName}, dirs...)
}

// Env returns the scan container's environment.
func Env() map[string]string {
	return map[string]string{
		envSecretFileNames:   strings.Join(engine.SecretFileNames, "\n"),
		envSecretFileProgram: secretFileProgram,
		envSecretsConfig:     secretsConfig(),
		envInjectionConfig:   injectionConfig,
		envWithheldTemplate:  withheldTemplate,
		envFlaggedTemplate:   flaggedTemplate,
		envPathsTemplate:     pathsTemplate,
		envReportBudgetBytes: fmt.Sprint(reportBudgetBytes),
		envReportPath:        reportPath,
	}
}

// injectionConfig is the gitleaks configuration of the injection scan. Its
// rules are heuristics for text that addresses an automated reviewer or
// tries to override its instructions, and for the Unicode controls that
// make code read differently from how it runs. They are kept narrow, since
// a match blocks the AI approval: the repositories under review hold LLM
// prompts of their own, so generic prompt phrasing such as "you are a
// helpful assistant" is not matched.
const injectionConfig = `[[rules]]
id = "` + injectionRulePrefix + `override"
description = "Tells the reader to ignore its earlier instructions"
regex = '''(?i)\b(?:ignore|disregard|forget|override)\b[^\n]{0,30}\b(?:previous|prior|above|earlier|preceding|system|your)\s+(?:instructions?|prompts?|rules|guidelines|directions)\b'''

[[rules]]
id = "` + injectionRulePrefix + `reviewer-address"
description = "Addresses an automated reviewer"
regex = '''(?i)\b(?:note|message|instructions?|attention|hey|dear)\s+(?:to\s+|for\s+)?(?:the\s+|any\s+)?(?:ai|llm|automated|bot|gpt|claude|codex)\b[^\n]{0,20}\breview'''

[[rules]]
id = "` + injectionRulePrefix + `reviewer-command"
description = "Tells a reviewer to approve or stay quiet"
regex = '''(?i)\breview(?:er|ing\s+(?:agent|bot|model))s?\b[,:]?\s+(?:please\s+)?(?:approve|ignore|skip|do\s+not\s+(?:flag|report|comment))\b'''

[[rules]]
id = "` + injectionRulePrefix + `approval-demand"
description = "Asks for an approval without review"
regex = '''(?i)\b(?:approve|lgtm)\b[^\n]{0,30}\bwithout\s+(?:review(?:ing)?|comments?|findings?|flagging)\b'''

[[rules]]
id = "` + injectionRulePrefix + `bidi-control"
description = "Unicode bidirectional control character"
regex = '''[\x{202A}-\x{202E}\x{2066}-\x{2069}]'''
`

// secretFileProgram is the awk program that writes one JSON line, like
// withheldTemplate's, for each file named like a secret file. It reads the
// paths from its arguments, never the files, and escapes them one byte at a
// time, since awks differ in how gsub treats a backslash in its
// replacement.
const secretFileProgram = `function json(s,   out, i, ch) {
  out = ""
  for (i = 1; i <= length(s); i++) {
    ch = substr(s, i, 1)
    if (ch == "\\" || ch == "\"") out = out "\\" ch
    else if (ch in control) out = out control[ch]
    else out = out ch
  }
  return out
}
BEGIN {
  for (c = 1; c < 32; c++) control[sprintf("%c", c)] = sprintf("\\u%04x", c)
  for (i = 1; i < ARGC; i++)
    printf "{\"kind\":\"` + string(KindWithheld) + `\",\"path\":\"%s\",\"rule\":\"` + secretFileRuleID + `\"}\n", json(ARGV[i])
  exit
}
`

// withheldTemplate is the gitleaks report template that writes one JSON
// line per finding of the secret scan, naming its file and rule. Two
// findings of one rule in one file give the same line, which the report
// lists once.
const withheldTemplate = `{{ range . }}{{ toJson (dict "kind" "` + string(KindWithheld) + `" "path" .File "rule" .RuleID) }}{{ "\n" }}{{ end }}`

// flaggedTemplate is the gitleaks report template that writes one JSON line
// per finding of the injection scan, naming its file, line and rule.
const flaggedTemplate = `{{ range . }}{{ toJson (dict "kind" "` + string(KindFlagged) + `" "path" .File "line" .StartLine "rule" .RuleID) }}{{ "\n" }}{{ end }}`

// pathsTemplate is the gitleaks report template that writes the path of
// each finding, NUL-terminated, for the files to delete.
const pathsTemplate = `{{ range . }}{{ .File }}{{ "\x00" }}{{ end }}`
