# PostPilot MCP Server

PostPilot can be used from AI clients in two ways:

- **Remote connector (recommended for end users):** the API serves MCP at `https://<api host>/mcp` with its own OAuth sign-in. Nothing to install. See [Remote connector](#remote-connector-claude-custom-connector).
- **Local stdio server (`cmd/mcp`):** for developers and for uploading local media files. Described below.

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

Gated: `publish_now` publishes to the platform of the post immediately and requires `confirm: true`. A post with `publication_unconfirmed: true` may already be public: the tool refuses it (HTTP 409) unless `resend: true` is given after a person has checked the channel. While its platform still holds that publication, `publish_now` goes on with it instead, also without `resend`, and the post may become public. If its `publication_state` is `NOT_CONFIRMED`, `publish_now` without `resend` only asks the platform again, and with `resend` it asks first and sends the post again only if the platform still does not confirm it. With `sync: true` the call waits up to 50 s; a publication that takes longer goes on and the answer says so. A post in `AWAITING_PLATFORM` is still being processed by its platform; PostPilot asks for up to 24 hours, and until then the post cannot be edited, cancelled or published again (HTTP 409); only a TikTok post can be cancelled. `publication_state: HANDED_OVER` means that the video lies in the TikTok inbox of the account and its owner has to open the notification in the TikTok app and post it; `NOT_POSTED` means that nobody did within 24 hours, and is handled like `NOT_CONFIRMED`. A `FAILED` post with `waiting_until` has not failed: its platform takes no further post for now, and PostPilot tries again by itself at that time. `publish_now` answers HTTP 409 with `waiting_until` and `reason` while the whole platform takes none or the workspace has used up its share. `create_post`, bulk and library scheduling never publish immediately (`publish_now` in their arguments is dropped).

Options of single platforms: `create_post`, `update_post`, `submit_for_approval`, `bulk_preview` and `bulk_create` (per item) take `platform_options`, an object with one entry per platform. A YouTube post needs `{"YOUTUBE": {"title": "…", "privacy": "unlisted", "made_for_kids": false}}`; its `content` is the description of the video. A TikTok post needs no options: PostPilot sends the video into the TikTok inbox of the account, and the text is written in the TikTok app. The tools tell the model to ask the person for these values instead of choosing them. In `update_post` and `submit_for_approval` the given object replaces all options of the post; without it they stay. `get_post`, `list_posts` and `list_library` return the options, and `schedule_library_item` uses those of the library item. Fields and limits: [API_SPEC.md](API_SPEC.md#platform_options-tuỳ-chọn-riêng-của-nền-tảng).

API errors (`4xx/5xx`) are returned as tool errors with the status and body so the model can correct itself. Responses over 128 KiB are truncated; use filters and `limit`.

Not exposed: presigned uploads, listing existing media assets, uploading from a remote URL, AI generation, connecting/deleting channels, organization and user admin, Facebook OAuth.

## Testing

- `go test ./internal/mcp` : protocol, read-only mode, confirm gate, re-login, error mapping, `upload_media` registration and refusals (outside root, symlink escape, wrong type, renamed file, empty, directory).
- `go test ./internal/api -run TestMCPServerAgainstRealAPI` : drives the stdio loop against the real handlers and checks that another organization sees none of the data. `TestMCPUploadMediaAgainstRealAPI` uploads through the real handler to a fake S3 endpoint and creates an IMAGE post with the returned URL.
- Uploading to real MinIO/R2 storage and publishing to a real Facebook Page, YouTube channel or TikTok account through MCP are not covered by automated tests (NOT_RUN).

## Remote connector (Claude custom connector)

Enabled in the API process when `PUBLIC_API_URL` is set to the API's public https origin (production:
`https://api-postpilot.hexta.org`).

### For users

In Claude (web, Desktop or mobile, any plan): **Settings → Connectors → Add custom connector**, name it
`PostPilot`, URL `https://api-postpilot.hexta.org/mcp`, then **Connect**. A PostPilot page opens: sign in
with your PostPilot email and password (pick a workspace if you have several) and allow. Claude can then list
channels, draft, schedule, edit and cancel posts. Publishing immediately still requires `confirm: true`, and
Claude asks before tools marked destructive. On Team/Enterprise an owner adds the connector under
Organization settings → Connectors and each member clicks Connect.

Media: custom connectors receive no files attached in chat, and `upload_media` is not offered remotely.
Clients with a shell on the user's machine (Claude Code) upload local files with `request_upload`, see
[Ticket uploads](#ticket-uploads). Elsewhere, use public image/video URLs in `media_urls`, or upload in the
PostPilot studio first.

### Ticket uploads

1. `request_upload` (`POST /api/v1/media/upload-tickets`, author role) takes `file_name` and `file_size_bytes` and
   returns a ticket, its `expires_at` and a ready `curl` command.
2. The client runs the command: `PUT /api/v1/media/ticket-upload` with the raw file as the body.
3. The API streams the file to object storage while it arrives, then creates the media asset and returns
   `public_url` and `media_asset_id`.

The ticket is visible in the chat, so it only allows one upload of the declared type and exact size into one
workspace. It lasts 10 minutes, is stored as a hash (`upload_tickets`, migration `000018`) and is spent as soon as
the API starts handling the upload, even if the upload then fails. The user must still be an active author.
Accepted types are those of `upload_media`; the limit is 99,000,000 bytes because Cloudflare refuses bodies over
100 MB. An upload may take 15 minutes.

Errors are JSON `{"code", "error"}`: `ticket_expired`, `ticket_used`, `ticket_invalid` (401), `size_mismatch`,
`upload_interrupted` (400), `type_mismatch` (415), `storage_failed` (502; also when storage accepts no data for 30 s
or does not confirm within 60 s), `metadata_failed` (500). After any of them, request a new ticket. Nothing is
registered on failure, and an object that storage may have kept is deleted on a best-effort basis.

The ingress must not buffer `PUT /api/v1/media/ticket-upload`: with request buffering the API sees the upload only
after the whole file has arrived, so transfer time counts against the 10 minutes.

### Endpoints

| Path | Purpose |
|---|---|
| `POST /mcp` | Streamable HTTP, revisions 2025-11-25 / 2025-06-18 / 2025-03-26, stateless, JSON responses. GET/DELETE → 405. Unsupported `MCP-Protocol-Version` → bare 400 (newer clients fall back to `initialize`). Foreign `Origin` → 403. |
| `GET /.well-known/oauth-protected-resource[/mcp]` | RFC 9728 metadata; `resource` = `<PUBLIC_API_URL>/mcp`. |
| `GET /.well-known/oauth-authorization-server` | RFC 8414 metadata. |
| `POST /oauth/register` | RFC 7591 registration, public clients only. Redirect URIs limited to `https://claude.ai/api/mcp/auth_callback`, `https://claude.com/api/mcp/auth_callback` and loopback `http://localhost|127.0.0.1:<port>/callback`. Stateless: the `client_id` is the signed registration metadata, nothing is stored. |
| `GET/POST /oauth/authorize` | Server-rendered sign-in (Vietnamese). PKCE S256 required. 10 failed sign-ins per email per 15 min (per replica). |
| `POST /oauth/token` | `authorization_code` (PKCE, single-use code, 5 min) and `refresh_token` (rotating). Access token 1 h, refresh 30 days. |
| `PUT /api/v1/media/ticket-upload` | Raw file upload authenticated by an upload ticket. |
| `DELETE /api/v1/auth/connector-tokens` | REST (signed-in user): revoke every connector token of the current user. |

Tokens are opaque and stored as SHA-256 hashes (`oauth_tokens`, migration `000010`), bound to client, user,
workspace and resource. Each tool call re-enters the REST API in-process with a 5-minute token for that user
and workspace, so the usual membership, active-user and RBAC checks apply on every call.

### Limits

- No "connected apps" page in the studio yet: disconnecting in Claude leaves tokens to expire (1 h access,
  30 days refresh, renewed on each refresh). `DELETE /api/v1/auth/connector-tokens` revokes them; deactivating
  the user or removing them from the workspace also blocks every call.
- Refresh rotation has no reuse grace period: two parallel refreshes make the second fail and the user reconnects.
- The sign-in throttle (10 failures per email per 15 min) is in memory per API replica; there is no per-IP limit.
- Protocol revision 2026-07-28 (sessionless) is not implemented.
