import { Post, PostStatus } from "./types";

export type ScheduleRange = "day" | "week" | "month" | "all";
export const postStatusLabels: Record<PostStatus, string> = {
  DRAFT: "Bản nháp", PENDING_APPROVAL: "Chờ duyệt", SCHEDULED: "Đã lên lịch", QUEUED: "Trong hàng đợi",
  PROCESSING: "Đang đăng", AWAITING_PLATFORM: "Nền tảng đang xử lý", PUBLISHED: "Đã đăng", FAILED: "Đăng thất bại", REJECTED: "Bị từ chối", CANCELLED: "Đã hủy",
};
export const mediaLabels: Record<string, string> = { NONE: "Văn bản", LINK: "Liên kết", IMAGE: "Ảnh", ALBUM: "Album ảnh", VIDEO: "Video", REEL: "Reel" };
export function localDateKey(date: Date): string {
  const pad = (value: number) => String(value).padStart(2, "0");
  return `${date.getFullYear()}-${pad(date.getMonth() + 1)}-${pad(date.getDate())}`;
}
export function dateFromKey(value: string): Date {
  const [year, month, day] = value.split("-").map(Number);
  return new Date(year, month - 1, day);
}
export function postDate(post: Post): Date {
  return new Date(post.status === "PUBLISHED" && post.published_at ? post.published_at : post.scheduled_at || post.created_at);
}
/** Days shown by the month board: six Monday-first weeks. */
export const MONTH_GRID_DAYS = 42;
export function rangeBounds(dateKey: string, range: ScheduleRange): { start: Date; end: Date } {
  const start = dateFromKey(dateKey);
  if (range === "month") {
    // The month board is a 6-week Monday-first grid, so load every day it shows (incl. adjacent months).
    start.setDate(1);
    start.setDate(1 - (start.getDay() + 6) % 7);
    const end = new Date(start);
    end.setDate(start.getDate() + MONTH_GRID_DAYS);
    return { start, end };
  }
  if (range === "week") start.setDate(start.getDate() - (start.getDay() + 6) % 7);
  const end = new Date(start);
  end.setDate(start.getDate() + (range === "week" ? 7 : 1));
  return { start, end };
}
export function selectSchedulePosts(posts: Post[], filters: { date: string; range: ScheduleRange; channel: string; status: string; query: string }): Post[] {
  const { start, end } = rangeBounds(filters.date, filters.range);
  const query = filters.query.trim().toLocaleLowerCase("vi-VN");
  return posts.filter(post => {
    if (filters.channel && post.channel_id !== filters.channel) return false;
    if (filters.status && post.status !== filters.status) return false;
    if (query && !`${post.content} ${post.platform_options?.YOUTUBE?.title || ""} ${post.channel_name || ""} ${post.id}`.toLocaleLowerCase("vi-VN").includes(query)) return false;
    if (filters.range === "all") return true;
    const date = postDate(post);
    return date >= start && date < end;
  }).sort((a, b) => (postDate(a).getTime() || 0) - (postDate(b).getTime() || 0));
}

// ---------------------------------------------------------------------------
// Time pickers, calendar grid and free-slot suggestions (pure, unit-tested)
// ---------------------------------------------------------------------------
export const DEFAULT_TIME_SLOTS = ["09:00", "12:00", "19:30"];
export const MAX_TIME_SLOTS = 12;            // mirrors domain.MaxPlanTimeSlots
export const MAX_POST_QUERY_LIMIT = 500;     // mirrors domain.MaxPostQueryLimit
export const GAP_OPTIONS = [15, 30, 60, 120, 180, 360];
export const TIME_SLOT_PATTERN = /^\d{2}:\d{2}$/;
const EDITABLE_STATUSES: PostStatus[] = ["DRAFT", "SCHEDULED", "PENDING_APPROVAL", "FAILED"];
const CANCELLABLE_STATUSES: PostStatus[] = [...EDITABLE_STATUSES, "QUEUED", "REJECTED"];
export type PostState = Pick<Post, "status" | "publication_unconfirmed" | "publication_state" | "waiting_until" | "platform" | "platform_options">;
/** The video goes into the TikTok inbox, and nothing is public before the owner of the account posts it in the app. */
const ownerPosts = (post: PostState) => post.platform === "TIKTOK" && (post.platform_options?.TIKTOK?.mode ?? "inbox") === "inbox";
/** Content and time may change. Not for a post that may already be public: it would go out a second time. */
export const isEditable = (post: PostState) => EDITABLE_STATUSES.includes(post.status) && !post.publication_unconfirmed;
export const isCancellable = (post: PostState) => CANCELLABLE_STATUSES.includes(post.status) || (post.status === "AWAITING_PLATFORM" && ownerPosts(post));
/** May become a draft again. */
export const canUnschedule = (post: PostState) => CANCELLABLE_STATUSES.includes(post.status) && !post.publication_unconfirmed;
/** What cancelling or deleting a post does not undo; empty when nothing of it can be at its platform. */
export function cancelNote(post: PostState, platform: string, verb: "hủy" | "xoá"): string {
  if (post.publication_state === "HANDED_OVER" || post.publication_state === "NOT_POSTED") return "Video vẫn nằm trong hộp thư TikTok.";
  if (post.status === "AWAITING_PLATFORM") return "Video vẫn có thể vào hộp thư TikTok.";
  return post.publication_unconfirmed ? `Bài có thể đã lên ${platform}, ${verb} ở đây không gỡ bài đó.` : "";
}
/** Its platform takes no further post for now, and PostPilot tries again by itself: it has not failed. */
export const isWaiting = (post: PostState) => Boolean(post.waiting_until);
export function postStateLabel(post: PostState): string {
  if (isWaiting(post)) return "Tạm hoãn";
  if (post.publication_state === "HANDED_OVER") return "Đã gửi sang TikTok";
  if (!post.publication_unconfirmed) return postStatusLabels[post.status] || post.status;
  return post.publication_state === "NOT_POSTED" ? "Chưa đăng trong app TikTok" : "Chưa rõ đã đăng hay chưa";
}
/** Visual tone of a post by its state. */
export const postTone = (post: PostState) => isWaiting(post) ? "info" : post.publication_unconfirmed ? "warning" : statusTone(post.status);

/** question: what the person confirms first. Nothing is asked before a click that only has the platform asked. */
export interface SendAction { label: string; sync: boolean; resend: boolean; question?: "publish" | "retry" | "resend" }
/** What an approver can have done with a post now. The last action is the main one. */
export function sendActions(post: PostState): SendAction[] {
  if (post.status !== "SCHEDULED" && post.status !== "FAILED") return [];
  if (post.publication_state) return [{ label: resendQuestion(post, "").title, sync: true, resend: true, question: "resend" }, { label: "Kiểm tra lại", sync: true, resend: false }];
  const resend = Boolean(post.publication_unconfirmed) && !isWaiting(post); // a waiting post goes on with its publication
  const question = resend ? "resend" : post.status === "FAILED" ? "retry" : "publish";
  const [queued, now] = { resend: ["Đăng lại qua hàng đợi", "Đăng lại"], retry: ["Thử lại qua hàng đợi", "Thử lại ngay"], publish: ["Đưa vào hàng đợi", "Đăng ngay"] }[question];
  return [{ label: queued, sync: false, resend, question }, { label: now, sync: true, resend, question }];
}
/** What a person confirms before a post may be at its platform twice. */
export const resendQuestion = (post: PostState, platform: string): { title: string; message: string } => post.publication_state === "NOT_POSTED"
  ? { title: "Gửi lại", message: "Video có thể đã được đăng trong app TikTok. Gửi lại?" }
  : { title: "Đăng lại", message: `Bài có thể đã lên ${platform}. Đăng lại?` };
const LIMITED = 429; // last_error_code of a post its platform has not taken because of a limit
/** Something went wrong that people should know. A limit does not count once the next try has begun, and a handed-over post is no error. */
export const showsError = (post: Pick<Post, "status" | "last_error_code" | "last_error_message" | "publication_state">) =>
  Boolean(post.last_error_message) && post.publication_state !== "HANDED_OVER" && (post.status === "FAILED" || post.last_error_code !== LIMITED);
/** What a click on a post that nobody could confirm has led to, once the post is back where it was. resent: the click was to send it again. */
export function clickResult(post: PostState, platform: string, resent: boolean): string {
  if (post.status !== "FAILED" || !post.publication_state) return "";
  if (!resent) return `${platform} vẫn chưa xác nhận.`;   // the platform may not have answered at all
  return post.publication_state === "NOT_POSTED" ? "Chưa gửi lại được." : "Chưa đăng lại được.";
}
const notPosted = "the owner of the account has not posted it within 24 hours";   // the end of domain.NotPostedMessage
/** Why the last attempt did not publish the post. */
export function lastError(post: Pick<Post, "last_error_message">, platform: string): string {
  const stored = post.last_error_message || "";
  const unconfirmed = /^outcome unknown: not confirmed(?:: ([\s\S]+))?/.exec(stored);   // domain.NotConfirmed; a cancelled post keeps it, without the state
  if (unconfirmed?.[1] === notPosted) return "Video nằm trong hộp thư TikTok hơn 24 giờ.";
  return unconfirmed ? unconfirmed[1] || `${platform} chưa xác nhận sau 24 giờ.` : stored;
}
export const AUTHOR_ROLES = ["MANAGER", "APPROVER", "EDITOR"];

const VI = "vi-VN";
/** "T2, 10/11 09:00" style short date-time. */
export const formatDateTimeShort = (d: Date) => d.toLocaleString(VI, { weekday: "short", day: "2-digit", month: "2-digit", hour: "2-digit", minute: "2-digit" });
/** "Thứ Hai, 10/11". */
export const formatDayLong = (d: Date) => d.toLocaleDateString(VI, { weekday: "long", day: "2-digit", month: "2-digit" });
/** "09:00". */
export const formatTime = (d: Date) => d.toLocaleTimeString(VI, { hour: "2-digit", minute: "2-digit" });
/** "15:01, 26/12". Browsers do not agree on how Vietnamese writes a day and a month. */
export const formatTimeAndDay = (d: Date) => `${formatTime(d)}, ${pad2(d.getDate())}/${pad2(d.getMonth() + 1)}`;
export const nextTryText = (post: PostState) => post.waiting_until ? `Thử lại lúc ${formatTimeAndDay(new Date(post.waiting_until))}` : "";
/** The state in one line, with the time a waiting post is tried again. */
export const postStateLine = (post: PostState) => [postStateLabel(post), nextTryText(post)].filter(Boolean).join(" · ");

/** Maps server note codes (ScheduleSlot.note_code, warning_codes) to UI text; falls back to the server string. */
export function describeNote(code: string | undefined, value: number | undefined, fallback?: string): string {
  switch (code) {
    case "CONFLICTS_SKIPPED": return `Đã bỏ qua ${value ?? 0} khung giờ trùng lịch trước bài này.`;
    case "PAST_TIME": return "Giờ riêng đã qua: bài sẽ được đăng ngay ở lượt quét tiếp theo.";
    case "OCCUPANCY_TRUNCATED": return `Chỉ ${value ?? 0} bài sắp tới được dùng để phát hiện trùng lịch.`;
    default: return fallback || "";
  }
}

/** Toggles a weekday in a plan weekday set where [] means "every day". */
export function toggleWeekday(weekdays: number[], day: number): number[] {
  const base = weekdays.length === 0 ? [1, 2, 3, 4, 5, 6, 0] : weekdays;
  const next = base.includes(day) ? base.filter(d => d !== day) : [...base, day];
  return next.length === 7 || next.length === 0 ? [] : next;
}

/** Shared media/content rule mirrored from the backend (domain.NormalizeDraft); returns a message or null. */
export function validateMedia(mediaType: string, urls: string[], content: string): string | null {
  if (["IMAGE", "ALBUM", "VIDEO", "REEL"].includes(mediaType) && urls.length === 0) return `Định dạng ${mediaType} cần ít nhất một tệp.`;
  if (mediaType === "LINK" && urls.length === 0) return "Định dạng liên kết cần đường dẫn trang web.";
  if (urls.length > 10) return "Tối đa 10 tệp đính kèm cho một bài.";
  if (!content.trim() && urls.length === 0) return "Bài viết cần nội dung hoặc tệp đính kèm.";
  return null;
}
export const weekdayShort = ["CN", "T2", "T3", "T4", "T5", "T6", "T7"]; // index = Date.getDay()
export const ACTIVE_STATUSES: PostStatus[] = ["DRAFT", "PENDING_APPROVAL", "SCHEDULED", "QUEUED", "PROCESSING", "AWAITING_PLATFORM", "FAILED"];
const pad2 = (value: number) => String(value).padStart(2, "0");

export function isActiveStatus(status: string): boolean {
  return (ACTIVE_STATUSES as string[]).includes(status);
}

/** Formats a Date as the value of an <input type="datetime-local"> in the browser timezone. */
export function toLocalInputValue(date: Date): string {
  if (Number.isNaN(date.getTime())) return "";
  return `${localDateKey(date)}T${pad2(date.getHours())}:${pad2(date.getMinutes())}`;
}

/** Parses a datetime-local value ("YYYY-MM-DDTHH:MM") in the browser timezone; null when invalid. */
export function fromLocalInputValue(value: string): Date | null {
  const match = /^(\d{4})-(\d{2})-(\d{2})T(\d{2}):(\d{2})/.exec(value || "");
  if (!match) return null;
  const [, y, m, d, hh, mm] = match.map(Number);
  const date = new Date(y, m - 1, d, hh, mm, 0, 0);
  return Number.isNaN(date.getTime()) ? null : date;
}

/** Combines a local date key with an HH:MM slot into a local Date. */
export function combineDateAndTime(dateKey: string, slot: string): Date {
  const date = dateFromKey(dateKey);
  const [hh, mm] = slot.split(":").map(Number);
  date.setHours(hh || 0, mm || 0, 0, 0);
  return date;
}

/** The seven local date keys (Monday → Sunday) of the week containing dateKey. */
export function weekDays(dateKey: string): string[] {
  const { start } = rangeBounds(dateKey, "week");
  return Array.from({ length: 7 }, (_, i) => {
    const day = new Date(start);
    day.setDate(start.getDate() + i);
    return localDateKey(day);
  });
}

/** Groups posts by local day key, each group sorted by time. byScheduled groups on scheduled_at (calendar cells) instead of the display date. */
export function groupPostsByDay(posts: Post[], byScheduled = false): Map<string, Post[]> {
  const when = (post: Post) => byScheduled ? new Date(post.scheduled_at || post.created_at) : postDate(post);
  const groups = new Map<string, Post[]>();
  [...posts].sort((a, b) => when(a).getTime() - when(b).getTime()).forEach(post => {
    const at = when(post);
    const key = Number.isNaN(at.getTime()) ? "unknown" : localDateKey(at);
    groups.set(key, [...(groups.get(key) || []), post]);
  });
  return groups;
}

/** True when any active post on one of the channels is scheduled within gapMinutes of `at`. */
export function hasConflict(posts: Post[], channelIds: string[], at: Date, gapMinutes: number): Post | null {
  const gap = gapMinutes * 60000;
  for (const post of posts) {
    if (!isActiveStatus(post.status) || (channelIds.length > 0 && !channelIds.includes(post.channel_id))) continue;
    const when = new Date(post.scheduled_at).getTime();
    if (!Number.isNaN(when) && Math.abs(when - at.getTime()) < gap) return post;
  }
  return null;
}

/**
 * Suggests the next free publication instants for the selected channels: walks days from `now`
 * over the preferred HH:MM slots, skipping past instants and slots that collide with loaded active posts.
 */
export function suggestSlots(posts: Post[], channelIds: string[], slots: string[], now: Date, count = 3, gapMinutes = 30, horizonDays = 60): Date[] {
  const result: Date[] = [];
  const preferred = (slots.length ? slots : DEFAULT_TIME_SLOTS).slice().sort();
  const earliest = now.getTime() + 60000;
  for (let day = 0; day < horizonDays && result.length < count; day++) {
    const base = new Date(now);
    base.setDate(now.getDate() + day);
    const key = localDateKey(base);
    for (const slot of preferred) {
      if (result.length >= count) break;
      const at = combineDateAndTime(key, slot);
      if (at.getTime() < earliest) continue;
      if (hasConflict(posts, channelIds, at, gapMinutes)) continue;
      if (result.some(taken => Math.abs(taken.getTime() - at.getTime()) < gapMinutes * 60000)) continue;
      result.push(at);
    }
  }
  return result;
}

// ---------------------------------------------------------------------------
// Month calendar + click-to-schedule helpers (pure, unit-tested)
// ---------------------------------------------------------------------------
/** The 42 local date keys (Monday first) of the month board that contains dateKey. */
export function monthGrid(dateKey: string): string[] {
  const { start } = rangeBounds(dateKey, "month");
  return Array.from({ length: MONTH_GRID_DAYS }, (_, i) => {
    const day = new Date(start);
    day.setDate(start.getDate() + i);
    return localDateKey(day);
  });
}

/** True when dateKey is in the same calendar month as the anchor key. */
export function sameMonth(dateKey: string, anchorKey: string): boolean {
  return dateKey.slice(0, 7) === anchorKey.slice(0, 7);
}

/** The first day of the month `delta` months away from dateKey. */
export function shiftMonth(dateKey: string, delta: number): string {
  const d = dateFromKey(dateKey);
  return localDateKey(new Date(d.getFullYear(), d.getMonth() + delta, 1));
}

/** A day before today cannot receive a new schedule (publication time would already have passed). */
export function isPastDay(dateKey: string, now: Date): boolean {
  return dateKey < localDateKey(now);
}

/**
 * Publication time pre-filled when a calendar day is clicked: the first preferred slot of that day that is
 * still in the future and free of conflicts; otherwise the first future preferred slot; otherwise the next
 * full hour (today) or the first slot (future days).
 */
export function defaultSlotForDay(dateKey: string, slots: string[], now: Date, posts: Post[], channelIds: string[], gapMinutes = 30): Date {
  const preferred = (slots.length ? slots : DEFAULT_TIME_SLOTS).slice().sort();
  const earliest = now.getTime() + 60000;
  const future = preferred.map(slot => combineDateAndTime(dateKey, slot)).filter(at => at.getTime() >= earliest);
  const free = future.find(at => !hasConflict(posts, channelIds, at, gapMinutes));
  if (free) return free;
  if (future.length) return future[0];
  if (dateKey === localDateKey(now)) {
    // Every preferred slot has passed: next full hour, but never leave the clicked day.
    const next = new Date(now);
    next.setMinutes(0, 0, 0);
    next.setHours(next.getHours() + 1);
    if (localDateKey(next) === dateKey) return next;
    const soon = new Date(Math.ceil((now.getTime() + 5 * 60000) / (5 * 60000)) * 5 * 60000);
    if (localDateKey(soon) === dateKey) return soon;
    const tomorrow = dateFromKey(dateKey);
    tomorrow.setDate(tomorrow.getDate() + 1);
    return combineDateAndTime(localDateKey(tomorrow), preferred[0] || "09:00");
  }
  return combineDateAndTime(dateKey, preferred[0] || "09:00");
}

/** Statuses in which a post can still publish (so a delete-after-publish promise is still open). */
const PENDING_STATUSES: PostStatus[] = ["SCHEDULED", "PENDING_APPROVAL", "QUEUED", "PROCESSING", "AWAITING_PLATFORM", "FAILED"];

/** True while the post will still soft-delete its library item after publishing (flag set, item still linked, not finished). */
export function willDeleteAfterPublish(post: Post): boolean {
  return Boolean(post.delete_after_publish && post.library_item_id && (PENDING_STATUSES as string[]).includes(post.status));
}

/** Quick status filters shown above the calendar ("" = every status). */
export const STATUS_QUICK_FILTERS: { value: string; label: string }[] = [
  { value: "", label: "Tất cả" }, { value: "SCHEDULED", label: "Đã lên lịch" }, { value: "PUBLISHED", label: "Đã đăng" },
];

/** Visual tone by lifecycle status alone; see postTone. */
export function statusTone(status: string): "danger" | "success" | "warning" | "info" | "neutral" {
  if (status === "FAILED" || status === "REJECTED") return "danger";
  if (status === "PUBLISHED") return "success";
  if (status === "PENDING_APPROVAL") return "warning";
  if (["SCHEDULED", "QUEUED", "PROCESSING", "AWAITING_PLATFORM"].includes(status)) return "info";
  return "neutral";
}

/** Hour rows of the day and week boards: the preferred slots plus every hour that already has a post. */
export function boardHours(posts: Post[], slots: string[]): number[] {
  const hours = new Set(slots.map(slot => Number(slot.slice(0, 2))));
  for (const post of posts) {
    const at = postDate(post);
    if (!Number.isNaN(at.getTime())) hours.add(at.getHours());
  }
  return Array.from(hours).sort((a, b) => a - b);
}

/**
 * Publication time for a card dropped on a board cell. hour is null on the month board, where the card keeps its
 * own time of day. Returns null when the result would not be in the future.
 */
export function boardTime(dateKey: string, hour: number | null, source: Date | null, slots: string[], now: Date, posts: Post[], channelIds: string[]): Date | null {
  const pad = (value: number) => String(value).padStart(2, "0");
  const own = source && !Number.isNaN(source.getTime()) ? `${pad(source.getHours())}:${pad(source.getMinutes())}` : "";
  let at: Date;
  if (hour === null) {
    at = own ? combineDateAndTime(dateKey, own) : defaultSlotForDay(dateKey, slots, now, posts, channelIds);
    if (!own && localDateKey(at) !== dateKey) return null;
  } else {
    const matching = own && Number(own.slice(0, 2)) === hour ? own : slots.find(slot => Number(slot.slice(0, 2)) === hour);
    at = combineDateAndTime(dateKey, matching || `${pad(hour)}:00`);
  }
  return at.getTime() > now.getTime() ? at : null;
}
