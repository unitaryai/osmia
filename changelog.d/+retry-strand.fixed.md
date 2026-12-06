Osmia recovers retry, fallback and continuation Jobs after a restart or a lost Kubernetes create response. An unconfirmed create keeps the story claimed for two minutes after the request deadline. Osmia also holds the claim while a replacement Job is being deleted and resumes watchdog failure handling if the controller restarts after deletion.

Job recovery continues when the ticket backend cannot mark a story in progress. Osmia retries the update while the run is active and stops if the backend reports that the story is missing.
