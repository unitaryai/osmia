Tickets delivered by webhook now respect `guardrails.max_concurrent_jobs`.
Before, only polled tickets were checked against the limit, so webhook
tickets could start any number of jobs. At the limit a webhook is answered
with `429` and a `Retry-After` header, and while the controller is still
adopting the jobs left running by a previous process, with `503`. A ticket
whose run is already in progress is still accepted. Review follow-ups are
also checked one by one, and those over the limit are kept for a later poll
instead of all being launched. Polled tickets, webhook tickets, review
follow-ups and review tasks now share one admission check, so they cannot
together exceed the limit.
