package command

import (
	"regexp"
	"strings"
)

const (
	registryLabel  = `[a-zA-Z0-9](?:[a-zA-Z0-9-]*[a-zA-Z0-9])?`
	registryHost   = `(?:` + registryLabel + `(?:\.` + registryLabel + `)*|\[[a-fA-F0-9:]+\])`
	repositoryPart = `[a-z0-9]+(?:(?:[._]|__|-+)[a-z0-9]+)*`
)

var (
	imageNamePattern = regexp.MustCompile(`^(?:` + registryHost + `(?::[0-9]+)?/)?(` +
		repositoryPart + `(?:/` + repositoryPart + `)*)(?::[\w][\w.-]{0,127})?$`)
	imageDigestPattern = regexp.MustCompile(`^[a-f0-9]+$`)
)

func validImageReference(image string) bool {
	name, digest, hasDigest := strings.Cut(image, "@")
	matches := imageNamePattern.FindStringSubmatch(name)
	if matches == nil || len(matches[1]) > 255 {
		return false
	}
	if !hasDigest {
		return true
	}

	algorithm, encoded, _ := strings.Cut(digest, ":")
	var size int
	switch algorithm {
	case "sha256":
		size = 64
	case "sha384":
		size = 96
	case "sha512":
		size = 128
	default:
		return false
	}
	return len(encoded) == size && imageDigestPattern.MatchString(encoded)
}
