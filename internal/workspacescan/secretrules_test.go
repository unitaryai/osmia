package workspacescan

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// maxEnvValueBytes is Linux's limit on one argument or environment string
// passed to a program (MAX_ARG_STRLEN), less the variable's name.
const maxEnvValueBytes = 128*1024 - len(envSecretsConfig) - 1

func TestGitleaksDefaultConfigIsUpstreamUnchanged(t *testing.T) {
	sum := sha256.Sum256([]byte(gitleaksDefaultConfig))

	assert.Equal(t, gitleaksDefaultConfigSHA256, hex.EncodeToString(sum[:]))
}

func TestSecretsConfigKeepsTheDefaultRulesWithoutTheGlobalPathAllowlist(t *testing.T) {
	config := secretsConfig()
	global, _, found := strings.Cut(config, "[[rules]]")
	require.True(t, found)

	assert.NotContains(t, config, "useDefault", "extending the default brings in its path allowlist")
	assert.Contains(t, global, "[allowlist]")
	assert.NotContains(t, global, "paths", "no path is exempt from the scan")
	assert.NotContains(t, config, "node_modules(?:/.*)?$")
	assert.Contains(t, global, "regexes = [", "placeholder values stay allowed")
	assert.Equal(t, strings.Count(gitleaksDefaultConfig, "[[rules]]"), strings.Count(config, "[[rules]]"))
	assert.Contains(t, config, `id = "github-pat"`)
	assert.NotContains(t, config, "\n#")
	assert.Less(t, len(config), maxEnvValueBytes, "the configuration is passed in one environment variable")
}

func TestSecretRulesRefusesAnUnexpectedConfig(t *testing.T) {
	tests := []struct {
		name     string
		upstream string
	}{
		{name: "no global allowlist", upstream: "[[rules]]\nid = \"x\"\n"},
		{name: "a global allowlist without paths", upstream: "[allowlist]\nregexes = [\n]\n[[rules]]\n"},
		{name: "paths outside the global allowlist", upstream: "[[rules]]\npaths = [\n]\n"},
		{name: "an unterminated paths list", upstream: "[allowlist]\npaths = [\n'''a'''\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := secretRules(tt.upstream)

			assert.Error(t, err)
		})
	}
}

func TestSecretRulesDropsOnlyTheGlobalPathsAndNoise(t *testing.T) {
	upstream := strings.Join([]string{
		"# comment",
		"title = \"gitleaks config\"",
		"[allowlist]",
		"description = \"global allow lists\"",
		"paths = [",
		"    '''(?:^|/)node_modules(?:/.*)?$''',",
		"]",
		"regexes = [",
		"    '''^true$''',",
		"]",
		"",
		"[[rules]]",
		"id = \"rule\"",
		"[[rules.allowlists]]",
		"paths = [",
		"    '''README\\.md$''',",
		"]",
		"",
	}, "\n")

	rules, err := secretRules(upstream)

	require.NoError(t, err)
	assert.Equal(t, strings.Join([]string{
		"title = \"gitleaks config\"",
		"[allowlist]",
		"regexes = [",
		"    '''^true$''',",
		"]",
		"[[rules]]",
		"id = \"rule\"",
		"[[rules.allowlists]]",
		"paths = [",
		"    '''README\\.md$''',",
		"]",
		"",
	}, "\n"), rules)
}
