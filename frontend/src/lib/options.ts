import { mediaLabels } from "./schedule";
import { Channel, ChannelGroup, LibraryItem, MediaType, PlatformOptions, PlatformType } from "./types";
import { isImageUrl } from "./utils";

export type YouTubePrivacy = "public" | "unlisted" | "private";
export interface YouTubeOptions { title?: string; privacy?: YouTubePrivacy; made_for_kids?: boolean; synthetic_media?: boolean }

export const youtubePrivacies: { value: YouTubePrivacy; label: string }[] = [
  { value: "public", label: "Công khai" }, { value: "unlisted", label: "Ai có link" }, { value: "private", label: "Riêng tư" },
];
/** The same limits as on the server: characters of the title, bytes of the text. */
export const youtubeLimits = { title: 100, text: 5000 };
export const syntheticLabel = "Có cảnh giống thật do AI tạo hoặc đã chỉnh sửa";

/** Platforms that ask for more than a text and files, or do something else with them. */
const withForm: PlatformType[] = ["YOUTUBE", "TIKTOK"];

/** A title as the server stores it: one line, no spaces at its ends. */
export const cleanLine = (text: string): string => text.replace(/[\s\u0000-\u001f\u007f-\u009f]+/g, " ").trim();
export const textBytes = (text: string): number => new TextEncoder().encode(text).length;

export const youtubeOptions = (options?: PlatformOptions): YouTubeOptions => (options?.YOUTUBE || {}) as YouTubeOptions;

/** The platforms a post goes to. */
export function platformsOf(channelIds: string[], channels: Channel[], groups: ChannelGroup[] = []): PlatformType[] {
  const known = [...channels, ...groups.flatMap(g => g.channels || [])];
  return Array.from(new Set(channelIds.map(id => known.find(c => c.id === id)?.platform || "FACEBOOK")));
}

/** Whose options a form shows: those of every platform the post goes to, and those it has already. */
export const optionSections = (platforms: PlatformType[], options: PlatformOptions): PlatformType[] =>
  withForm.filter(p => platforms.includes(p) || options[p] !== undefined);

/** Changes options of one platform. What is empty is left out, and what this form does not know stays. */
export function withOptions(options: PlatformOptions, platform: PlatformType, change: Record<string, unknown>): PlatformOptions {
  const own = Object.entries({ ...options[platform], ...change }).filter(([, value]) => value !== undefined && value !== "");
  return { ...options, [platform]: Object.fromEntries(own) };
}

/**
 * Options as they are sent: with the title the server would store, and without platforms that have none. A library item
 * is always saved with them, whatever it had when its form was opened: it may have others by now.
 */
export function tidyOptions(options: PlatformOptions = {}): PlatformOptions {
  const { title } = youtubeOptions(options);
  const all = title === undefined ? options : withOptions(options, "YOUTUBE", { title: cleanLine(title) });
  return Object.fromEntries(Object.entries(all).filter(([, own]) => Object.keys(own).length > 0));
}
/** Text that is equal for equal values, whatever the order of their fields. */
const byValue = (value: unknown): string => JSON.stringify(value, (_, v) =>
  v && typeof v === "object" && !Array.isArray(v) ? Object.fromEntries(Object.entries(v).sort(([a], [b]) => a < b ? -1 : a > b ? 1 : 0)) : v);

/** What the form of a post sends: all options when one of them has changed, also those it does not show; otherwise nothing. */
export function optionsToSend(stored: PlatformOptions | undefined, now: PlatformOptions): PlatformOptions | undefined {
  const next = tidyOptions(now);
  return byValue(tidyOptions(stored)) === byValue(next) ? undefined : next;
}

const wrong = (problems: [boolean, string][]): string[] => problems.filter(([is]) => is).map(([, message]) => message);

/** What cannot even be kept as a draft. */
export function optionProblems(options?: PlatformOptions): string[] {
  const title = cleanLine(youtubeOptions(options).title || "");
  return wrong([
    [title.length > youtubeLimits.title, `Tiêu đề YouTube dài quá ${youtubeLimits.title} ký tự`],
    [/[<>]/.test(title), "Tiêu đề YouTube có ký tự < hoặc >"],
  ]);
}

interface PlatformDraft { content: string; media_type: MediaType; media_urls?: string[] | null; platform_options?: PlatformOptions }

/** Everything the platforms of a post would refuse, all at once. The server checks it again. */
export function platformProblems(platforms: PlatformType[], draft: PlatformDraft, withComments = false): string[] {
  return [...(platforms.includes("YOUTUBE") ? youtubeProblems(draft, withComments) : []), ...(platforms.includes("TIKTOK") ? tiktokProblems(draft, withComments) : [])];
}
const oneVideo = (draft: PlatformDraft): boolean => ["VIDEO", "REEL"].includes(draft.media_type) && draft.media_urls?.length === 1 && !isImageUrl(draft.media_urls[0]);

function tiktokProblems(draft: PlatformDraft, withComments: boolean): string[] {
  return wrong([
    [!oneVideo(draft), "TikTok cần đúng một video"],
    [draft.media_type === "LINK", "TikTok không nhận link"],
    [withComments, "TikTok không nhận bình luận tự động"],
  ]);
}

function youtubeProblems(draft: PlatformDraft, withComments: boolean): string[] {
  const own = youtubeOptions(draft.platform_options);
  const text = draft.content.trim();
  return [...wrong([[!cleanLine(own.title || ""), "Chưa có tiêu đề YouTube"]]), ...optionProblems(draft.platform_options), ...wrong([
    [!own.privacy, "Chưa chọn chế độ hiển thị YouTube"],
    [own.made_for_kids === undefined, "Chưa chọn video có dành cho trẻ em không"],
    [textBytes(text) > youtubeLimits.text, `Phần mô tả YouTube dài quá ${youtubeLimits.text} byte`],
    [/[<>]/.test(text), "Phần mô tả YouTube có ký tự < hoặc >"],
    [!oneVideo(draft), "YouTube cần đúng một video"],
    [draft.media_type === "LINK", "YouTube không nhận link riêng, hãy để link trong nội dung"],
    [withComments, "YouTube không nhận bình luận tự động"],
  ])];
}

/**
 * A draft as it is now, with what its platforms would refuse: a list is older, and does not tell the comments. null: they
 * have no rules of their own, so nothing was read.
 */
export async function readDraft(platforms: PlatformType[], id: string, read: (id: string) => Promise<LibraryItem>): Promise<{ draft: LibraryItem; missing: string[] } | null> {
  if (!platforms.some(platform => withForm.includes(platform))) return null;
  const draft = await read(id);
  return { draft, missing: platformProblems(platforms, draft, Boolean(draft.comments?.length)) };
}

export interface OptionLine { label: string; value: string }
const yesNo = (value: unknown): string => value === true ? "Có" : value === false ? "Không" : "—";
const raw = (fields: Record<string, unknown>): OptionLine[] => Object.entries(fields).filter(([, value]) => value !== undefined)
  .map(([label, value]) => ({ label, value: typeof value === "string" ? value : JSON.stringify(value) }));
/** Options as an approver reads them, and what becomes of the text. What this studio does not know is shown as it is. */
export function optionLines(platform: PlatformType | undefined, options?: PlatformOptions): OptionLine[] {
  const own = (options?.[platform || "FACEBOOK"] || {}) as Record<string, unknown>;
  if (platform === "TIKTOK") {
    const { mode = "inbox", ...rest } = own;
    return mode === "inbox" ? [{ label: "Cách đăng", value: "Gửi vào hộp thư TikTok, mở thông báo trong app TikTok để đăng" }, { label: "Nội dung", value: "Không gửi sang TikTok" }, ...raw(rest)] : raw({ mode, ...rest });
  }
  if (platform !== "YOUTUBE") return raw(own);
  const { title, privacy, made_for_kids, synthetic_media, ...rest } = own;
  return [
    { label: "Tiêu đề YouTube", value: String(title || "—") },
    { label: "Chế độ hiển thị", value: youtubePrivacies.find(p => p.value === privacy)?.label || String(privacy || "—") },
    { label: "Dành cho trẻ em", value: yesNo(made_for_kids) },
    { label: syntheticLabel, value: yesNo(synthetic_media ?? false) },
    ...raw(rest),
  ];
}

/** What a post or a draft is called in calendar, lists and questions. */
export function postName(item: { title?: string; content?: string; media_type: string; platform_options?: PlatformOptions }): string {
  return [item.title, item.content, youtubeOptions(item.platform_options).title, mediaLabels[item.media_type]].map(name => (name || "").trim()).find(Boolean) || "Bài viết";
}
