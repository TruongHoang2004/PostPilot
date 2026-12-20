# PostPilot MCP Server

`cmd/mcp` is a [Model Context Protocol](https://modelcontextprotocol.io) server (JSON-RPC 2.0 over **stdio**) that lets AI clients such as Claude Code or Claude Desktop manage PostPilot. It is a thin client of the REST API (`docs/API_SPEC.md`): it has no database access, so tenant isolation and RBAC are still enforced by the API for the logged-in user. Standard library only (see `AGENTS.md`).

## Configuration (environment)

| Variable | Required | Meaning |
|---|---|---|
| `POSTPILOT_EMAIL` / `POSTPILOT_PASSWORD` | yes | Account to log in with (`POST /api/v1/auth/login`). The JWT is cached and renewed on `401`. |
| `POSTPILOT_API_URL` | no | API base URL, default `http://localhost:8080`. |
| `POSTPILOT_ORG_ID` | no | Workspace to act in. Default: the first organization returned by login. Set it for multi-workspace users. |
| `POSTPILOT_MCP_READONLY` | no | `1`/`true`: register only read tools (plus `bulk_preview`). |
| `POSTPILOT_MCP_MEDIA_DIRS` | no | Directories `upload_media` may read files from, separated by `:` (`;` on Windows). Unset: `upload_media` is not registered. Every entry must exist at startup. |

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
        "POSTPILOT_PASSWORD": "...",
        "POSTPILOT_MCP_MEDIA_DIRS": "/Users/me/PostPilotMedia"
      }
    }
  }
}
```

stdout carries protocol messages only; logs go to stderr and never include credentials or tokens.

## Tools

Read-only: `list_channels`, `list_channel_groups`, `get_stats`, `list_posts`, `get_post` (with `publish_logs`), `get_batch`, `list_library`, `bulk_preview` (dry run).

Write: `create_post`, `update_post`, `cancel_post`, `unschedule_post`, `submit_for_approval`, `review_post`, `bulk_create`, `schedule_library_item`.

Media: `upload_media` uploads a local image or video to object storage through `POST /api/v1/media/upload` and returns `public_url` (plus `media_asset_id`) to use in `media_urls`. Registered only when `POSTPILOT_MCP_MEDIA_DIRS` is set and the server is not read-only. Safeguards: the file (after resolving symlinks) must be a regular file inside one of the allowed directories; relative paths resolve against the first one; only `.jpg .jpeg .png .gif .webp .mp4 .m4v .mov .webm` up to 512 MiB; the content is sniffed so a renamed text or key file is refused; only the base name is sent, never the local directory. The file is streamed, not loaded into memory, and re-sent after a re-login. Uploading never publishes. The API answers `503` when object storage is not configured.

Gated: `publish_now` publishes to Facebook immediately and requires `confirm: true`. `create_post`, bulk and library scheduling never publish immediately (`publish_now` in their arguments is dropped).

API errors (`4xx/5xx`) are returned as tool errors with the status and body so the model can correct itself. Responses over 256 KiB are truncated; use filters and `limit`.

Not exposed: presigned uploads, listing existing media assets, uploading from a remote URL, AI generation, connecting/deleting channels, organization and user admin, Facebook OAuth.

## Testing

- `go test ./internal/mcp` : protocol, read-only mode, confirm gate, re-login, error mapping, `upload_media` registration and refusals (outside root, symlink escape, wrong type, renamed file, empty, directory).
- `go test ./internal/api -run TestMCPServerAgainstRealAPI` : drives the stdio loop against the real handlers and checks that another organization sees none of the data. `TestMCPUploadMediaAgainstRealAPI` uploads through the real handler to a fake S3 endpoint and creates an IMAGE post with the returned URL.
- Uploading to real MinIO/R2 storage and publishing to a real Facebook Page through MCP are not covered by automated tests (NOT_RUN).
