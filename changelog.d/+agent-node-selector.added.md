**Agent pods can be kept to chosen nodes.** Set `execution.node_selector` and
every agent pod on the `job` and `sandbox` backends gets that node selector, so
agents run only on nodes carrying those labels: one availability zone, for
example, when a private system the agents reach answers only from there. If it
is unset, the scheduler places agent pods as before. An invalid label key or
value is rejected at startup. Agent pods keep tolerating the `osmia.io/agent`
taint, so a dedicated node pool still works if it can provide matching nodes.
Set it in Helm with `config.execution.node_selector`. See
[Configuration](https://github.com/unitaryai/osmia/blob/main/docs/getting-started/configuration.md#choosing-the-nodes-agents-run-on).
