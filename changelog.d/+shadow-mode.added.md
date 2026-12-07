Add shadow mode for running agents on real tickets while leaving the ticketing system untouched. It pauses live Job recovery and review follow-ups, including monitoring of existing PRs and MRs. SQLite prevents duplicate shadow runs after restarts while letting tickets rejected at intake run once corrected. Shadow sandbox jobs receive only the filtered model secret references.

The controller refuses to start in shadow mode when `notifications.channels` contains any entries.
