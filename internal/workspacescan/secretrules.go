package workspacescan

import (
	_ "embed"
	"fmt"
	"strings"
)

// gitleaksDefaultConfig is gitleaks' default configuration, config/gitleaks.toml
// at the v8.30.0 tag, unchanged. Its SHA-256 is gitleaksDefaultConfigSHA256.
// To move to a later gitleaks release, replace the file with that release's
// config/gitleaks.toml, rename it, update the checksum and the default scan
// image (config.DefaultWorkspaceScanImage) together.
//
//go:embed gitleaks-v8.30.0.toml
var gitleaksDefaultConfig string

// gitleaksDefaultConfigSHA256 is the SHA-256 of gitleaksDefaultConfig, so a
// test catches an edit to the copy of upstream's file.
const gitleaksDefaultConfigSHA256 = "e163e53b9e7e8a8511e77271e2b323ed057759542a6d988258afe3a1fa329caf"

// secretsConfigText is the secret scan's gitleaks configuration, built once
// from gitleaksDefaultConfig.
var secretsConfigText = mustSecretRules(gitleaksDefaultConfig)

// secretsConfig is the gitleaks configuration of the secret scan: gitleaks'
// default rules without the paths of its global allowlist.
//
// Extending the default configuration with [extend] useDefault would also
// bring in that allowlist, under which gitleaks skips node_modules/, most of
// vendor/, lib/python3.x/, lockfiles, go.mod and go.sum, many binary file
// extensions and any path containing gitleaks.toml, without saying so. A
// secret there would then be neither withheld nor counted. The global
// allowlist's regexes and stopwords, which match placeholder values such as
// ${VAR} rather than paths, are kept, as are the narrow allowlists of single
// rules. Files named like secret files are not matched here: the scan
// script withholds them by name before gitleaks runs.
func secretsConfig() string {
	return secretsConfigText
}

// mustSecretRules returns secretRules(upstream), and panics if upstream is
// not shaped as expected: it is the embedded file, which a test checks.
func mustSecretRules(upstream string) string {
	rules, err := secretRules(upstream)
	if err != nil {
		panic(err)
	}
	return rules
}

// secretRules turns gitleaks' default configuration into the secret scan's:
// it drops the paths list of the global [allowlist], which comes before the
// first rule, and, to keep the configuration well inside the 128 KiB limit
// on one environment variable, comments, blank lines and descriptions.
func secretRules(upstream string) (string, error) {
	var out strings.Builder
	inGlobalAllowlist, inGlobalPaths, droppedPaths := false, false, false
	for _, line := range strings.Split(upstream, "\n") {
		switch {
		case inGlobalPaths:
			inGlobalPaths = line != "]"
			continue
		case line == "[allowlist]":
			inGlobalAllowlist = true
		case strings.HasPrefix(line, "["):
			inGlobalAllowlist = false
		case inGlobalAllowlist && strings.HasPrefix(line, "paths = ["):
			inGlobalPaths, droppedPaths = true, true
			continue
		}
		if isNoise(line) {
			continue
		}
		out.WriteString(line)
		out.WriteString("\n")
	}
	if !droppedPaths || inGlobalPaths {
		return "", fmt.Errorf("gitleaks default configuration has no complete global allowlist paths list")
	}
	return out.String(), nil
}

// isNoise reports whether a line of gitleaks' default configuration can be
// dropped without changing what it matches.
func isNoise(line string) bool {
	trimmed := strings.TrimSpace(line)
	return trimmed == "" || strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, "description = ")
}
