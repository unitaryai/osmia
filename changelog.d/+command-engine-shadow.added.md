The command engine can run in shadow mode: the operator sets `shadow_command`, the controller runs it in place of `command` with `OSMIA_SHADOW=true`, and the run receives exactly the configured `secret_key_refs` unless they name a Secret the controller uses.
The controller waits for the command pod to terminate before collecting its result and preserves the Job's failure reason if the wait expires.
Shadow command runs retain the original final NDJSON result line, including tool-specific fields.
