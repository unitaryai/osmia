The command engine uses `shadow_command` with `OSMIA_SHADOW=true` in shadow mode. Shadow commands reject secret references with SCM or Slack environment names and references to Secrets the controller uses. A literal `GITLAB_URL` can specify a credential-free HTTP(S) origin.
The controller waits for the command pod to terminate before collecting its result and preserves the Job's failure reason if the wait expires.
Shadow command runs retain the original final NDJSON result line, including tool-specific fields.
