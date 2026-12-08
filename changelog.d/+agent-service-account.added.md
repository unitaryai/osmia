**Agent pods can run under a named service account.** Set
`execution.service_account_name` and every agent pod on the `job` and
`sandbox` backends runs as that account, so a cloud role can be attached to
agents alone. If the name is unset, agent pods use the namespace's `default`
service account. Both backends disable Kubernetes API token automount in
either case. An invalid name is rejected at startup. Osmia does not create the
account. It must exist in the namespace where agent jobs run, and the controller
refuses to start if the account is missing or unreadable. When
`serviceAccount.create` is `true`, the Helm chart creates a `Role` and
`RoleBinding` granting the controller `get` on `serviceaccounts` in the
release namespace. If this grant does not cover the agent jobs' namespace,
operators must grant the controller that permission there. With the Helm
chart, the controller also refuses a named account that matches its own
account in the same namespace. Set the name in Helm with
`config.execution.service_account_name`. See
[Configuration](https://github.com/unitaryai/osmia/blob/main/docs/getting-started/configuration.md#giving-agents-a-cloud-identity).
