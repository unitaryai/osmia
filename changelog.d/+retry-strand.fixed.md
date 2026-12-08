After a controller restart, resume monitoring existing retry and fallback Jobs or mark the TaskRun and ticket as failed if the pending Job is missing.
Start the webhook receiver after Job recovery completes so an incoming delivery cannot launch work for a ticket that recovery is still settling.
