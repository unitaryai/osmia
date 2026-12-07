# API reference

Osmia has three API surfaces:

| API | Description | Reference |
|---|---|---|
| Webhook HTTP API | An HTTP server that receives events from GitHub, GitLab, Shortcut, Slack, incident.io and generic sources and passes them to the controller as tickets. | [Webhook API](webhooks.md) |
| Callback HTTP API | Signed requests Osmia sends, when a run ends, to the callback URL its task carried. | [Callback API](callbacks.md) |
| Plugin gRPC API | Protobuf services that plugins implement to connect ticketing systems, notification channels, secrets vaults, SCM providers, review tools and execution engines. | [Plugin gRPC API](plugins.md) |

## Webhook HTTP API

The webhook server is optional. When enabled, it listens for
inbound events and converts them into `Ticket` records that the controller
reconciles. Each source has its own endpoint under `/webhooks/`:

```
POST /webhooks/github
POST /webhooks/gitlab
POST /webhooks/slack
POST /webhooks/shortcut
POST /webhooks/generic
POST /webhooks/incident-io
```

Every endpoint validates a signature or token before processing the request
body. The generic endpoint is the exception: its check depends on its
`auth_mode`. See [Webhook API](webhooks.md) for the
full reference.

## Callback HTTP API

When a run whose task carried a callback URL ends, Osmia sends one `POST`
there with the run's status, the agent's structured output and its usage,
signed with HMAC-SHA256 under a shared secret. See
[Callback API](callbacks.md) for the payload and how to verify it.

## Plugin gRPC API

All plugin interfaces are defined as protobuf services in `proto/`, which is
the source of truth. The generated Go stubs and client/server wrappers live in
`pkg/plugin/`. SDKs for Go, Python and TypeScript are in `sdk/` and can be
regenerated with:

```bash
make sdk-gen
```

See [Plugin gRPC API](plugins.md) for the full service reference, including
all RPCs and message types.
