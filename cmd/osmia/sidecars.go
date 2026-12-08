package main

import (
	"fmt"

	"k8s.io/apimachinery/pkg/util/version"
	"k8s.io/client-go/discovery"

	"github.com/unitaryai/osmia/internal/config"
)

func checkSidecarAPIServerVersion(engines config.EnginesConfig, client discovery.ServerVersionInterface) error {
	if engines.Command == nil || len(engines.Command.Sidecars) == 0 {
		return nil
	}

	server, err := client.ServerVersion()
	if err != nil {
		return fmt.Errorf("sidecars require kubernetes 1.29 or later: discovering the api server version: %w", err)
	}
	current, err := version.ParseGeneric(server.GitVersion)
	if err != nil {
		return fmt.Errorf("sidecars require kubernetes 1.29 or later: could not parse the api server version")
	}
	if current.LessThan(version.MajorMinor(1, 29)) {
		return fmt.Errorf("sidecars require kubernetes 1.29 or later, api server is %s", server.GitVersion)
	}
	return nil
}
