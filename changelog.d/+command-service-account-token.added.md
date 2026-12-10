**The command engine can give its container a Kubernetes API token.** Set
`engines.command.service_account_token: true` and command-engine Jobs, shadow
Jobs included, mount a projected service account token read-only in the
command container, with the cluster CA certificate and the pod's namespace.
With the setting enabled, configuration validation rejects volumes named
`osmia-service-account-token` and agent mounts at
`/var/run/secrets/kubernetes.io/serviceaccount`.
The token expires after one hour. Sidecars, init containers and merge release
Jobs receive no token, and pod-level token automount stays off. The setting
requires `execution.backend: job` and a named `execution.service_account_name`,
and the controller refuses to start if that account is its own or if
`OSMIA_CONTROLLER_SERVICE_ACCOUNT` and `OSMIA_CONTROLLER_NAMESPACE` are unset. See
[Configuration](https://github.com/unitaryai/osmia/blob/main/docs/getting-started/configuration.md#command-engine-kubernetes-api-token).
