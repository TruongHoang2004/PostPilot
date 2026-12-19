# PostPilot MCP Server

`cmd/mcp` is a [Model Context Protocol](https://modelcontextprotocol.io) server (JSON-RPC 2.0 over **stdio**) that lets AI clients such as Claude Code or Claude Desktop manage PostPilot. It is a thin client of the REST API (`docs/API_SPEC.md`): it has no database access, so tenant isolation and RBAC are still enforced by the API for the logged-in user. Standard library only (see `AGENTS.md`).

## Configuration (environment)

| Variable | Required | Meaning |
|---|---|---|
| `POSTPILOT_EMAIL` / `POSTPILOT_PASSWORD` | yes | Account to log in with (`POST /api/v1/auth/login`). The JWT is cached and renewed on `401`. |
| `POSTPILOT_API_URL` | no | API base URL, default `http://localhost:8080`. |
| `POSTPILOT_ORG_ID` | no | Workspace to act in. Default: the first organization returned by login. Set it for multi-workspace users. |
| `POSTPILOT_MCP_READONLY` | no | `1`/`true`: register only read tools (plus `bulk_preview`). |

Use a dedicated low-privilege user (e.g. EDITOR on the channel groups it needs) rather than an OWNER account.

## Running

```bash
make build                      # bin/fb-mcp
POSTPILOT_EMAIL=bot@example.com POSTPILOT_PASSWORD=... bin/fb-mcp
```

`.mcp.json` / Claude Desktop entry:

```json
{
  "mcpServers": {
    "postpilot": {
      "command": "/path/to/PostPilot/bin/fb-mcp",
      "env": {
        "POSTPILOT_API_URL": "http://localhost:8080",
        "POSTPILOT_EMAIL": "bot@example.com",
        "POSTPILOT_PASSWORD": "..."
      }
    }
  }
}
```

stdout carries protocol messages only; logs go to stderr and never include credentials or tokens.

## Tools

Read-only: `list_channels`, `list_channel_groups`, `get_stats`, `list_posts`, `get_post` (with `publish_logs`), `get_batch`, `list_library`, `bulk_preview` (dry run).

Write: `create_post`, `update_post`, `cancel_post`, `unschedule_post`, `submit_for_approval`, `review_post`, `bulk_create`, `schedule_library_item`.

Gated: `publish_now` publishes to Facebook immediately and requires `confirm: true`. `create_post`, bulk and library scheduling never publish immediately (`publish_now` in their arguments is dropped).

API errors (`4xx/5xx`) are returned as tool errors with the status and body so the model can correct itself. Responses over 256 KiB are truncated; use filters and `limit`.

Not exposed in v1: media upload, AI generation, connecting/deleting channels, organization and user admin, Facebook OAuth.

## Testing

- `go test ./internal/mcp` : protocol, read-only mode, confirm gate, re-login, error mapping.
- `go test ./internal/api -run TestMCPServerAgainstRealAPI` : drives the stdio loop against the real handlers and checks that another organization sees none of the data.
- Publishing to a real Facebook Page through MCP is not covered by automated tests (NOT_RUN).
