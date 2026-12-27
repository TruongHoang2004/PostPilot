package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// Tool is one MCP tool backed by a single PostPilot REST endpoint.
type Tool struct {
	Name        string
	Description string
	Write       bool // mutating: hidden in read-only mode

	method   string
	path     string   // may contain {id}
	pathArgs []string // arguments substituted into path (URL-escaped)
	query    []string // arguments sent as query parameters
	body     []string // arguments sent in the JSON body
	bodyAll  bool     // send every non-path, non-query argument as the body
	confirm  bool     // requires "confirm": true

	// handler, when set, runs instead of the method/path request (e.g. a file upload).
	handler func(ctx context.Context, c *Client, args map[string]any) (string, error)

	props    map[string]any
	required []string
}

// destructiveTools change or remove existing data, or have an effect outside PostPilot.
var destructiveTools = map[string]bool{
	"update_post": true, "cancel_post": true, "unschedule_post": true, "review_post": true, "publish_now": true,
}

// title is a human-readable name derived from the tool name ("list_posts" → "List posts").
func (t Tool) title() string {
	s := strings.ReplaceAll(t.Name, "_", " ")
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// annotations are the MCP tool hints clients use to decide when to ask the user for confirmation.
func (t Tool) annotations() map[string]any {
	a := map[string]any{"title": t.title(), "readOnlyHint": !t.Write, "openWorldHint": t.Name == "publish_now"}
	if t.Write {
		a["destructiveHint"] = destructiveTools[t.Name]
		a["idempotentHint"] = false
	}
	return a
}

func (t Tool) schema() map[string]any {
	props := map[string]any{}
	for k, v := range t.props {
		props[k] = v
	}
	required := append([]string{}, t.required...)
	if t.confirm {
		props["confirm"] = boolean("Must be true to proceed. This action has a public, hard-to-undo effect.")
		required = append(required, "confirm")
	}
	s := map[string]any{"type": "object", "properties": props}
	if len(required) > 0 {
		s["required"] = required
	}
	return s
}

func (t Tool) run(ctx context.Context, c *Client, args map[string]any) (string, error) {
	for _, k := range t.required {
		if v, ok := args[k]; !ok || v == nil || v == "" {
			return "", fmt.Errorf("missing required argument %q", k)
		}
	}
	if t.confirm {
		if ok, _ := args["confirm"].(bool); !ok {
			return "", fmt.Errorf("refused: set confirm=true to run %s (this has a public, hard-to-undo effect)", t.Name)
		}
	}
	if t.handler != nil {
		return t.handler(ctx, c, args)
	}
	path := t.path
	used := map[string]bool{"confirm": true}
	for _, k := range t.pathArgs {
		v := argString(args[k])
		if v == "" {
			return "", fmt.Errorf("missing required argument %q", k)
		}
		if v == "." || v == ".." {
			return "", fmt.Errorf("invalid value for %q", k)
		}
		path = strings.ReplaceAll(path, "{"+k+"}", url.PathEscape(v))
		used[k] = true
	}
	q := url.Values{}
	for _, k := range t.query {
		used[k] = true
		if v := argString(args[k]); v != "" {
			q.Set(k, v)
		}
	}
	var body any
	if t.bodyAll || len(t.body) > 0 {
		m := map[string]any{}
		if t.bodyAll {
			for k, v := range args {
				if !used[k] {
					m[k] = v
				}
			}
		} else {
			for _, k := range t.body {
				if v, ok := args[k]; ok {
					m[k] = v
				}
			}
		}
		// Publishing immediately is only possible through the gated publish_now tool.
		delete(m, "publish_now")
		body = m
	}
	status, data, err := c.Do(ctx, t.method, path, q, body)
	if err != nil {
		return "", err
	}
	text := strings.TrimSpace(string(data))
	if status >= http.StatusBadRequest {
		return "", fmt.Errorf("PostPilot API returned HTTP %d: %s", status, text)
	}
	if text == "" {
		text = `{"ok":true}`
	}
	return text, nil
}

func argString(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	case bool:
		return strconv.FormatBool(x)
	default:
		b, _ := json.Marshal(x)
		return string(b)
	}
}

// Schema helpers.
func str(desc string) map[string]any { return map[string]any{"type": "string", "description": desc} }
func integer(desc string) map[string]any {
	return map[string]any{"type": "integer", "description": desc}
}
func boolean(desc string) map[string]any {
	return map[string]any{"type": "boolean", "description": desc}
}
func strList(desc string) map[string]any {
	return map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": desc}
}
func object(desc string) map[string]any { return map[string]any{"type": "object", "description": desc} }

const mediaTypes = "media_type: NONE (text), LINK (needs link_url), IMAGE (1 url), ALBUM (several image urls), VIDEO, REEL (video url)."

// commentList is the schema of a post's comments; desc says what sending them does.
func commentList(desc string) map[string]any {
	return map[string]any{"type": "array", "description": desc + " Each is a message plus at most one image attachment (a media_asset_id from an upload). Put any number of links directly in the message text.", "items": map[string]any{"type": "object", "properties": map[string]any{"content": str("Comment text (may be empty when an attachment is given)."), "attachments": map[string]any{"type": "array", "items": map[string]any{"type": "object", "properties": map[string]any{"media_asset_id": str("Id of an uploaded image (media_assets).")}}}}}}
}

// platformOptions describes what only one platform knows about a post. The fields are named in one place for every tool.
func platformOptions(desc string) map[string]any {
	return object(desc + " An object per platform id (list_channels shows the platform of a channel). YOUTUBE needs title (one line, max 100 characters), privacy (public, unlisted or private) and made_for_kids (true or false, a legal statement of the author); synthetic_media (true if realistic scenes were made or altered with AI) is optional. TIKTOK needs none (its only field, mode, is always inbox). FACEBOOK takes none. ASK THE USER for these values; never choose them yourself.")
}

func postFields() map[string]any {
	return map[string]any{
		"channel_id":          str("Target channel id. Use list_channels to find ids."),
		"channel_ids":         strList("Several target channels; creates one post per channel (fan-out batch)."),
		"channel_group_id":    str("Target a whole channel group (fan-out)."),
		"content":             str("Post text (max 63206 characters)."),
		"link_url":            str("Link to attach when media_type is LINK."),
		"media_type":          str("One of NONE, LINK, IMAGE, ALBUM, VIDEO, REEL."),
		"media_urls":          strList("Public media URLs matching media_type (max 10)."),
		"comments":            commentList("Optional comments (max 10) the system posts under the post, in order, right after it is published, to boost engagement."),
		"scheduled_at":        str("RFC3339 time, e.g. 2026-12-24T09:00:00+07:00. Omit to save a draft."),
		"max_retries":         integer("Publish retry budget (default server-side)."),
		"submit_for_approval": boolean("Send into the approval queue instead of scheduling directly."),
		"platform_options":    platformOptions("What single platforms need."),
	}
}

func allTools() []Tool {
	idProp := func(what string) map[string]any { return map[string]any{"id": str(what)} }
	return []Tool{
		// ---- read-only ----
		{Name: "list_channels", Description: "List the channels connected to the current workspace, such as Facebook Pages, with platform and token status. Channel ids are needed to create posts.",
			method: http.MethodGet, path: "/api/v1/channels"},
		{Name: "list_channel_groups", Description: "List channel groups (named sets of channels) in the workspace.",
			method: http.MethodGet, path: "/api/v1/channel-groups"},
		{Name: "get_stats", Description: "Workspace publishing statistics (counts by status).",
			method: http.MethodGet, path: "/api/v1/stats"},
		{Name: "list_posts", Description: "List posts. Filter by status (DRAFT, SCHEDULED, PENDING_APPROVAL, REJECTED, QUEUED, PROCESSING, AWAITING_PLATFORM, FAILED, PUBLISHED, CANCELLED or ALL), channel, batch and a [from, to) window on scheduled_at (RFC3339). Limit default 50, max 500. AWAITING_PLATFORM means the platform has the post and is still processing it; PostPilot keeps asking for up to 24 hours. publication_state=HANDED_OVER means the video is in the TikTok inbox of the account and its owner has to open the notification in the TikTok app and post it: tell the user. publication_unconfirmed=true means the post may already be public although it is not PUBLISHED: check the channel before anything else. publication_state=NOT_CONFIRMED means the platform never confirmed it: a person decides whether to ask it again or to send the post again (publish_now). NOT_POSTED means the video still lies in the TikTok inbox after 24 hours; the same choices apply. waiting_until on a FAILED post means its platform takes no further post for now: it has not failed, and PostPilot tries again by itself at that time.",
			method: http.MethodGet, path: "/api/v1/posts",
			query: []string{"status", "channel_id", "batch_id", "from", "to", "limit", "offset"},
			props: map[string]any{
				"status": str("Post status filter, or ALL."), "channel_id": str("Only this channel."),
				"batch_id": str("Only this batch."), "from": str("RFC3339 inclusive lower bound on scheduled_at."),
				"to": str("RFC3339 exclusive upper bound on scheduled_at."), "limit": integer("Page size (max 500)."),
				"offset": integer("Page offset."),
			}},
		{Name: "get_post", Description: "Get one post with its full publish_logs history (HTTP status, error codes, durations).",
			method: http.MethodGet, path: "/api/v1/posts/{id}", pathArgs: []string{"id"},
			props: idProp("Post id."), required: []string{"id"}},
		{Name: "get_batch", Description: "Get a bulk/fan-out batch and the posts that belong to it.",
			method: http.MethodGet, path: "/api/v1/posts/batches/{id}", pathArgs: []string{"id"},
			props: idProp("Batch id."), required: []string{"id"}},
		{Name: "list_library", Description: "List reusable ready-made posts in the content library (archived=true shows already-published items).",
			method: http.MethodGet, path: "/api/v1/library",
			query: []string{"archived", "unscheduled", "channel_id", "q", "limit", "offset"},
			props: map[string]any{
				"archived": boolean("Show the published archive instead."), "unscheduled": boolean("Only items not yet scheduled."),
				"channel_id": str("Only this channel."), "q": str("Search text."), "limit": integer("Page size (max 100)."),
				"offset": integer("Page offset."),
			}},

		// ---- write ----
		{Name: "create_post", Write: true,
			Description: "Create a post on one or more channels. With scheduled_at it is scheduled; without it a draft is saved. It cannot publish immediately (use publish_now on the created post). " + mediaTypes + " On a YOUTUBE channel a post is one VIDEO or REEL uploaded to PostPilot; content is its description (max 5000 bytes), and link_url and comments are refused. On a TIKTOK channel a post is one VIDEO or REEL uploaded to PostPilot; it goes into the TikTok inbox of the account, where its owner writes the text and posts it, so content is not sent. Editors on approval-required groups land in PENDING_APPROVAL automatically. A post with waiting_until is waiting for its platform: do not create it again.",
			method:      http.MethodPost, path: "/api/v1/posts", body: []string{"channel_id", "channel_ids", "channel_group_id", "content", "link_url", "media_type", "media_urls", "comments", "scheduled_at", "max_retries", "submit_for_approval", "platform_options"},
			props: postFields()},
		{Name: "update_post", Write: true,
			Description: "Edit a DRAFT, SCHEDULED, PENDING_APPROVAL or FAILED post (content, link, media, comments, platform options, schedule). A FAILED post returns to SCHEDULED only when a new scheduled_at is given; one with waiting_until goes out at that time without any change. A post in PROCESSING or AWAITING_PLATFORM and a post with publication_unconfirmed=true are refused.",
			method:      http.MethodPatch, path: "/api/v1/posts/{id}", pathArgs: []string{"id"},
			body: []string{"scheduled_at", "content", "link_url", "media_type", "media_urls", "comments", "platform_options"},
			props: map[string]any{
				"id": str("Post id."), "scheduled_at": str("New RFC3339 time."), "content": str("New text."),
				"link_url": str("New link."), "media_type": str("New media type."), "media_urls": strList("New media URLs."),
				"comments":         commentList("New comments (max 10); the list replaces every existing comment, [] removes them all."),
				"platform_options": platformOptions("New options; they replace all options of the post, leave them out to keep them."),
			}, required: []string{"id"}},
		{Name: "cancel_post", Write: true,
			Description: "Cancel a DRAFT, SCHEDULED, QUEUED or FAILED post so it will not be published. A post in PROCESSING or AWAITING_PLATFORM is refused, except a TikTok post in AWAITING_PLATFORM. It does not remove anything from the platform: a post with publication_unconfirmed=true may stay public there, and a video stays in the TikTok inbox.",
			method:      http.MethodPost, path: "/api/v1/posts/{id}/cancel", pathArgs: []string{"id"},
			props: idProp("Post id."), required: []string{"id"}},
		{Name: "unschedule_post", Write: true,
			Description: "Take a scheduled post off the calendar and keep its content as a draft. A post with publication_unconfirmed=true is refused.",
			method:      http.MethodPost, path: "/api/v1/posts/{id}/unschedule", pathArgs: []string{"id"},
			props: idProp("Post id."), required: []string{"id"}},
		{Name: "submit_for_approval", Write: true,
			Description: "Submit a DRAFT or REJECTED post for editorial approval; optionally update its content, link, media, comments, platform options or scheduled_at first.",
			method:      http.MethodPost, path: "/api/v1/posts/{id}/submit-approval", pathArgs: []string{"id"},
			body: []string{"content", "link_url", "media_type", "media_urls", "comments", "scheduled_at", "platform_options"},
			props: map[string]any{
				"id": str("Post id."), "content": str("Optional replacement text."), "link_url": str("New link."),
				"media_type": str("New media type."), "media_urls": strList("New media URLs."),
				"comments":         commentList("New comments (max 10); the list replaces every existing comment."),
				"scheduled_at":     str("Optional RFC3339 time."),
				"platform_options": platformOptions("New options; they replace all options of the post, leave them out to keep them."),
			},
			required: []string{"id"}},
		{Name: "review_post", Write: true,
			Description: "Approve or reject a PENDING_APPROVAL post (needs APPROVER/MANAGER or org admin rights). Approving lets it be published on schedule.",
			method:      http.MethodPost, path: "/api/v1/posts/{id}/review", pathArgs: []string{"id"},
			body: []string{"action", "note", "apply_to_batch"},
			props: map[string]any{
				"id": str("Post id."), "action": map[string]any{"type": "string", "enum": []string{"APPROVED", "REJECTED"}, "description": "Decision."},
				"note": str("Reviewer note."), "apply_to_batch": boolean("Apply the decision to every pending post in the batch."),
			}, required: []string{"id", "action"}},
		{Name: "bulk_preview", Write: false,
			Description: "Dry run for bulk_create: computes the schedule for many posts (writes nothing). Body: items[] (content, media_type, media_urls, optional scheduled_at and platform_options), targets (channel_id | channel_ids | channel_group_id), schedule_plan {start_date YYYY-MM-DD, timezone, time_slots[\"09:00\"], weekdays[1-7], min_gap_minutes, avoid_conflicts}. Limits: 100 items, 500 posts.",
			method:      http.MethodPost, path: "/api/v1/posts/bulk/preview", bodyAll: true, props: bulkFields()},
		{Name: "bulk_create", Write: true,
			Description: "Create and schedule many posts in one transaction (all or nothing). Same arguments as bulk_preview, plus name and submit_for_approval. Run bulk_preview first. publish_now is not allowed in bulk.",
			method:      http.MethodPost, path: "/api/v1/posts/bulk", bodyAll: true, props: bulkFields()},
		{Name: "schedule_library_item", Write: true,
			Description: "Schedule a content-library item onto channels at a given time (scheduled_at is required).",
			method:      http.MethodPost, path: "/api/v1/library/{id}/schedule", pathArgs: []string{"id"},
			body: []string{"channel_id", "channel_ids", "channel_group_id", "scheduled_at", "delete_after_publish", "submit_for_approval", "max_retries"},
			props: map[string]any{
				"id": str("Library item id."), "channel_id": str("Target channel."), "channel_ids": strList("Target channels."),
				"channel_group_id": str("Target group."), "scheduled_at": str("RFC3339 time (required)."),
				"delete_after_publish": boolean("Archive the library item after the first successful publish."),
				"submit_for_approval":  boolean("Send into the approval queue."), "max_retries": integer("Retry budget."),
			}, required: []string{"id", "scheduled_at"}},
		{Name: "publish_now", Write: true, confirm: true,
			Description: "PUBLISH A POST TO ITS PLATFORM RIGHT NOW. This is public and cannot be undone by this server. Only use when the user explicitly asked to publish immediately. With sync=true waits up to 50 seconds for the result; without a result yet, read the post again later instead of publishing again. A post in PROCESSING or AWAITING_PLATFORM is refused: it is already on its way. A post with publication_unconfirmed=true may already be public: it is sent again only with resend=true, after the user has checked the channel and asked for it. While its platform still holds that publication, publishing goes on with it, also without resend. With publication_state=NOT_CONFIRMED or NOT_POSTED, publishing without resend only asks the platform again and sends nothing. An answer with waiting_until means the platform takes no post before that time: tell the user, do not try again before.",
			method:      http.MethodPost, path: "/api/v1/posts/{id}/publish-now", pathArgs: []string{"id"},
			query: []string{"sync", "resend"},
			props: map[string]any{"id": str("Post id."), "sync": boolean("Wait for the publish result."), "resend": boolean("Send again a post that may already be public.")}, required: []string{"id"}},
	}
}

func bulkFields() map[string]any {
	return map[string]any{
		"name":                str("Batch name (max 255 chars)."),
		"channel_id":          str("Target channel."),
		"channel_ids":         strList("Target channels (each item is fanned out to all)."),
		"channel_group_id":    str("Target group."),
		"items":               map[string]any{"type": "array", "items": map[string]any{"type": "object", "description": "{content, media_type, media_urls, link_url, scheduled_at?, platform_options?}", "properties": map[string]any{"platform_options": platformOptions("What single platforms need for this item.")}}, "description": "Posts to create (max 100)."},
		"schedule_plan":       object("{start_date, timezone, time_slots[], weekdays[], min_gap_minutes, avoid_conflicts} used to place items without scheduled_at."),
		"submit_for_approval": boolean("Send all posts into the approval queue."),
		"max_retries":         integer("Retry budget."),
	}
}
