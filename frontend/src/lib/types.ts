export interface SystemHealth {
  status: string;
  service: string;
  redis_mode: string;
  redis_ok: boolean;
  fast_queue_depth: number;
  heavy_queue_depth: number;
  upload_queue_depth: number;
  timestamp: string;
  storage_provider?: string;       // "s3" (MinIO/S3) or "r2" (Cloudflare R2)
  storage_configured?: boolean;    // false: uploads answer 503 until the storage settings are complete
}

export interface SystemStats {
  total_channels: number;
  active_channels: number;
  scheduled_posts: number;
  queued_posts: number;
  published_posts: number;
  failed_posts: number;
  pending_approval_posts?: number;
  rejected_posts?: number;
  fast_queue_depth?: number;
  heavy_queue_depth?: number;
  upload_queue_depth?: number;
}

export type TokenStatus = 'ACTIVE' | 'EXPIRED' | 'REVOKED' | 'RATE_LIMITED' | 'WARNING';

export type PlatformType = 'FACEBOOK' | 'YOUTUBE' | 'TIKTOK' | 'LINKEDIN' | 'TWITTER';

/** What only one platform knows about a post, by platform, e.g. YouTube's title. A platform without options is left out. */
export type PlatformOptions = Partial<Record<PlatformType, Record<string, unknown>>>;

export interface ChannelConnection {
  id: string;
  platform: PlatformType;
  account_id: string;
  account_name: string;
  connected_by_name?: string;        // PostPilot user who connected it
  page_count: number;
  active_page_count: number;
  expired_page_count: number;
  page_names: string[];
  status: "HEALTHY" | "DEGRADED" | "EXPIRED" | "NO_PAGES";
  updated_at: string;
}

export interface Channel {
  id: string;
  platform: PlatformType;
  external_id: string;
  name: string;
  category?: string;
  masked_token?: string;
  connection_id?: string;
  connected_account_id?: string;     // account that connected the channel
  connected_account_name?: string;
  connected_by_user_id?: string;     // PostPilot user who connected it
  token_status: TokenStatus;
  token_expires_at?: string;
  is_active: boolean;
  rate_limit_call_count?: number;
  rate_limit_total_time?: number;
  rate_limit_total_cputime?: number;
  last_checked_at?: string;
  created_at: string;
  updated_at: string;
}

export type MediaType = 'NONE' | 'LINK' | 'IMAGE' | 'ALBUM' | 'VIDEO' | 'REEL';

/** What a publishing platform is and can do (GET /api/v1/platforms). */
export interface PlatformDescriptor {
  platform: PlatformType;
  display_name: string;
  account_noun: string;              // what one channel is called, e.g. "Page"
  media_types: MediaType[];
  comments: boolean;
  own_media_only?: boolean;          // takes only files uploaded to PostPilot
}

export type PostStatus =
  | 'DRAFT'
  | 'PENDING_APPROVAL'
  | 'SCHEDULED'
  | 'QUEUED'
  | 'PROCESSING'
  | 'AWAITING_PLATFORM'
  | 'PUBLISHED'
  | 'FAILED'
  | 'REJECTED'
  | 'CANCELLED';

export interface CommentAttachment {
  id?: string;
  media_asset_id: string;
  url?: string;        // public URL of the media asset (read only)
  mime_type?: string;
}

/** Author input for one comment: a message plus at most one uploaded image (media asset id). */
export interface CommentInput { content: string; attachments?: { media_asset_id: string }[] }

export interface PostComment {
  id: string;
  position: number;
  content: string;
  attachments?: CommentAttachment[];
  status: 'PENDING' | 'POSTED' | 'FAILED';
  external_comment_id?: string;
  error?: string;
  posted_at?: string;
}

export interface Post {
  id: string;
  organization_id?: string;
  batch_id?: string;
  batch_name?: string;
  library_item_id?: string;         // library item this post was scheduled from
  delete_after_publish?: boolean;   // soft-delete the library item once this post is published
  comments?: PostComment[];         // posted under the post, in order, right after publishing (detail view only)
  channel_group_id?: string;
  channel_id: string;
  channel_name?: string;
  platform?: PlatformType;
  external_channel_id?: string;
  external_post_id?: string;
  content: string;
  link_url?: string;
  media_type: MediaType;
  media_urls?: string[] | null;
  platform_options?: PlatformOptions;
  status: PostStatus;
  publication_unconfirmed?: boolean; // the post may be public although PostPilot could not confirm it
  /** HANDED_OVER: the owner of the account has to post it in the app. The others: waiting does not help any more, so ask the platform again, or send the post again. */
  publication_state?: 'NOT_CONFIRMED' | 'HANDED_OVER' | 'NOT_POSTED';
  waiting_until?: string;           // its platform takes no further post before; PostPilot tries again then
  scheduled_at: string;
  published_at?: string;
  submitted_by?: string;
  reviewed_by?: string;
  reviewed_at?: string;
  rejection_note?: string;
  retry_count: number;
  max_retries: number;
  last_error_code?: number;
  last_error_message?: string;
  next_retry_at?: string;
  queue_tier: 'FAST' | 'HEAVY';
  created_by?: string;
  created_at: string;
  updated_at: string;
}

export interface PublishLog {
  id: string;
  post_id: string;
  channel_id?: string;
  attempt_number: number;
  action?: string;
  http_status: number;
  error_code?: number;
  error_subcode?: number;
  request_summary?: string;
  response_body?: string;
  duration_ms: number;
  created_at: string;
}

export interface MediaUploadResponse {
  message: string;
  public_url: string;
  storage_key: string;
  file_name: string;
  file_size: number;
  mime_type: string;
  media_asset?: { id: string; public_url: string; mime_type: string; file_name: string };
}

export interface AIGenerateResponse {
  topic: string;
  tone: string;
  model_used: string;
  generated_content: string;
}

export interface TokenDebugInfo {
  app_id: string;
  type?: string;
  application?: string;
  data_access_expires_at?: number;
  expires_at?: number;
  is_valid: boolean;
  issued_at?: number;
  scopes?: string[];
  user_id?: string;
}

export interface VerifyTokenResponse {
  channel_id: string;
  token_status: TokenStatus;
  is_valid: boolean;
  debug_info?: TokenDebugInfo;
  error?: string;
  account_changed?: boolean; // the account acts on another channel than the connected one
  last_checked_at?: string;  // the platform was not asked now: this is when it was
}

// Multi-Tenant, RBAC & Approval Types
export type OrgRole = 'OWNER' | 'ADMIN' | 'MEMBER';
export type GroupRole = 'MANAGER' | 'APPROVER' | 'EDITOR' | 'VIEWER';
export type ApprovalAction = 'APPROVED' | 'REJECTED';

export interface User {
  id: string;
  email: string;
  full_name: string;
  avatar_url?: string;
  is_active: boolean;
  created_at?: string;
  updated_at?: string;
}

export interface Organization {
  id: string;
  name: string;
  slug: string;
  created_at: string;
  updated_at: string;
}

export interface OrganizationMember {
  id: string;
  organization_id: string;
  user_id: string;
  org_role: OrgRole;
  user_email?: string;
  user_full_name?: string;
  created_at: string;
  updated_at?: string;
}

export interface OrganizationInvitation {
  id: string;
  organization_id: string;
  email: string;
  org_role: OrgRole;
  invited_by: string;
  expires_at: string;
  accepted_at?: string;
  created_at: string;
}

export interface ChannelGroup {
  id: string;
  organization_id: string;
  name: string;
  description?: string;
  color_code?: string;
  require_approval: boolean;
  channel_count?: number;
  member_count?: number;
  channels?: Channel[];
  created_at: string;
  updated_at: string;
}

export interface ChannelGroupPermission {
  id: string;
  channel_group_id: string;
  user_id: string;
  group_role: GroupRole;
  user_email?: string;
  user_full_name?: string;
  created_at: string;
  updated_at?: string;
}

export interface PostApproval {
  id: string;
  post_id: string;
  reviewer_id: string;
  reviewer_name?: string;
  action: ApprovalAction;
  note?: string;
  created_at: string;
}

export interface AuditLog {
  id: string;
  organization_id: string;
  user_id?: string;
  action: string;
  entity_type: string;
  entity_id: string;
  details?: any;
  ip_address?: string;
  created_at: string;
}

// Bulk composition & scheduling
export interface SchedulePlan {
  start_date: string;        // YYYY-MM-DD in timezone
  timezone: string;          // IANA name
  time_slots: string[];      // HH:MM local
  weekdays: number[];        // 0 = Sunday … 6 = Saturday; empty = every day
  min_gap_minutes: number;
  avoid_conflicts: boolean;
}

export interface BulkItemInput {
  content: string;
  link_url?: string;
  media_type: MediaType;
  media_urls?: string[];
  scheduled_at?: string;     // RFC3339; omitted = assigned from schedule_plan
}

export interface BulkRequest {
  name?: string;
  channel_id?: string;
  channel_ids?: string[];
  channel_group_id?: string;
  items: BulkItemInput[];
  schedule_plan?: SchedulePlan;
  submit_for_approval?: boolean;
  max_retries?: number;
}

export interface ScheduleSlot {
  index: number;
  scheduled_at: string;
  explicit: boolean;
  note_code?: 'CONFLICTS_SKIPPED' | 'PAST_TIME' | string;
  note_value?: number;
  note?: string;             // human-readable fallback
}

export interface NoteCode { code: string; value: number }

export interface BulkPreviewChannel {
  id: string;
  name: string;
  platform?: PlatformType;
  require_approval: boolean;
  role: GroupRole;
}

export interface BulkPreview {
  schedule: ScheduleSlot[];
  warnings: string[] | null;
  warning_codes?: NoteCode[] | null;
  channels: BulkPreviewChannel[];
  schedule_plan?: SchedulePlan | null;
  post_count: number;
}

export interface PostBatch {
  id: string;
  organization_id: string;
  name: string;
  kind: 'BULK' | 'FANOUT';
  schedule_plan?: SchedulePlan;
  item_count: number;
  created_by: string;
  created_at: string;
}

export interface BulkCreateResponse {
  batch_id: string;
  batch: PostBatch;
  name: string;
  count: number;
  posts: Post[];
  schedule: ScheduleSlot[] | null;
}

export interface PostPage { posts: Post[]; limit: number; offset: number; has_more: boolean }

export interface PostQuery {
  status?: string;
  channel_id?: string;
  batch_id?: string;
  from?: string;             // RFC3339 inclusive
  to?: string;               // RFC3339 exclusive
  limit?: number;            // ≤ 500
  offset?: number;
}

export interface PostPatch {
  scheduled_at?: string;
  content?: string;
  link_url?: string;
  media_type?: MediaType;
  media_urls?: string[];
  comments?: CommentInput[];  // replaces every comment of the post when present
  platform_options?: PlatformOptions; // replaces all options of the post when present
}

// Content library ("Kho nội dung") — reusable ready-made posts; archived_at = soft delete ("Đã đăng" section)
export interface LibraryItem {
  id: string;
  organization_id?: string;
  channel_id?: string;
  channel_name?: string;
  title: string;
  content: string;
  link_url?: string;
  media_type: MediaType;
  media_urls: string[];
  platform_options?: PlatformOptions;
  publish_count: number;
  last_published_at?: string;
  archived_at?: string;
  comments?: PostComment[];   // single-item reads only; copied onto the post when scheduled
  created_by?: string;
  created_at: string;
  updated_at: string;
}

export interface LibraryPage { items: LibraryItem[]; limit: number; offset: number; has_more: boolean }

export interface LibraryQuery {
  unscheduled?: boolean; // only drafts that are not on the calendar
  archived?: boolean;
  channel_id?: string;
  q?: string;
  limit?: number;            // ≤ 100
  offset?: number;
}

export interface LibraryInput {
  title?: string;
  channel_id?: string;       // "" clears the preferred channel on update
  content?: string;
  link_url?: string;
  media_type?: MediaType;
  media_urls?: string[];
  comments?: CommentInput[];  // replaces every comment of the item when present
  platform_options?: PlatformOptions; // replaces all options of the item when present
}

export interface LibraryScheduleRequest {
  channel_id?: string;
  channel_ids?: string[];
  channel_group_id?: string;
  scheduled_at: string;      // RFC3339
  delete_after_publish?: boolean;
  submit_for_approval?: boolean;
  max_retries?: number;
}

export interface LibraryScheduleResponse { batch_id?: string; count: number; posts: Post[] }

// Page health (GET /api/v1/channels/{id}/health)
export type HealthLevel = "ok" | "info" | "warn" | "danger";

export interface HealthSignal {
  level: HealthLevel;
  code: string;
  title: string;
  detail: string;
}

export interface HealthDay {
  date: string; // YYYY-MM-DD in the report's time zone
  published: number;
  failed: number;
  planned: number;
  upcoming: boolean;
}

export interface PostHealth {
  post_id: string;
  snippet: string;
  media_type: MediaType;
  external_post_id: string;
  published_at: string;
  checked: boolean;
  checked_at?: string;
  reactions: number;
  comments: number;
  shares: number;
  interactions: number;
  missing: boolean;
  missing_since?: string;
}

export interface SharedContent {
  post_id: string;
  date: string;
  reason: "media" | "text";
  other_post_id: string;
  other_channel_id: string;
  other_channel_name: string;
}

export interface PageHealthReport {
  channel_id: string;
  status: Exclude<HealthLevel, "info">;
  generated_at: string;
  timezone: string;
  last_collected_at?: string;
  signals: HealthSignal[];
  days: HealthDay[];
  published_7d: number;
  published_prev_7d: number;
  avg_per_day_7d: number;
  max_per_day: number;
  max_per_day_date?: string;
  short_gaps: number;
  min_gap_minutes?: number;
  last_published_at?: string;
  followers: { date: string; followers: number; fans: number }[];
  followers_change_7d?: number;
  posts: PostHealth[];
  avg_interactions_7d?: number;
  avg_interactions_prev_7d?: number;
  removed_posts: number;
  spam_blocks: number;
  shared_content: SharedContent[];
}

export interface ChannelHealthResponse {
  channel: Channel;
  report: PageHealthReport;
  skipped?: string;
  collect?: { snapshot: boolean; posts_checked: number; newly_missing: number; errors?: string[] };
}
