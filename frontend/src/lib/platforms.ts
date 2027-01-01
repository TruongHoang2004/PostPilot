import { Channel, PlatformType, PublishLog, VerifyTokenResponse } from "./types";

const names: Record<PlatformType, string> = { FACEBOOK: "Facebook", YOUTUBE: "YouTube", TIKTOK: "TikTok", LINKEDIN: "LinkedIn", TWITTER: "X" };
/** The platform as people know it. */
export const platformName = (platform?: PlatformType): string => names[platform || "FACEBOOK"] || String(platform);

/** What a channel is called: with its platform once the workspace has several, because a brand has the same name everywhere. */
export function channelLabel(channel: Pick<Channel, "name" | "platform">, channels: Pick<Channel, "platform">[]): string {
  return channels.some(c => platformName(c.platform) !== platformName(channels[0].platform)) ? `${channel.name} · ${platformName(channel.platform)}` : channel.name;
}

/** Only Facebook has numbers about its Pages. */
export const hasStatistics = (platform?: PlatformType): boolean => (platform || "FACEBOOK") === "FACEBOOK";

/** Where people see a published post; empty when its platform has no such address. */
export function publicLink(platform: PlatformType | undefined, externalId?: string): string {
  if (!externalId) return "";
  switch (platform || "FACEBOOK") {
    case "FACEBOOK": return `https://facebook.com/${externalId}`;
    case "YOUTUBE": return `https://www.youtube.com/watch?v=${encodeURIComponent(externalId)}`;
  }
  return "";
}

/**
 * A file as it is now, not as the browser or a cache has kept it: the worker publishes what is stored, so an approver has
 * to see that. Only for platforms that take nothing but uploads to PostPilot; a post for Facebook may show a signed address
 * of another site.
 */
export const freshFile = (platform: PlatformType | undefined, url: string, visit: string): string =>
  (platform || "FACEBOOK") === "FACEBOOK" ? url : `${url}${url.includes("?") ? "&" : "?"}x-visit=${visit}`;

/** A step of the log went wrong: no answer, or a refusal. Other numbers are normal, e.g. YouTube's 308 during an upload. */
export const stepFailed = (log: Pick<PublishLog, "http_status" | "error_code">): boolean => !log.http_status || log.http_status >= 400 || Boolean(log.error_code);

const CONNECTING = "postpilot_connecting";
/** Remembers where the browser is sent to: the address it comes back to does not say it. */
export function noteConnecting(platform: PlatformType) {
  try { sessionStorage.setItem(CONNECTING, platform); } catch { /* the result is told without a name then */ }
}
export function takeConnecting(): PlatformType | null {
  try {
    const platform = sessionStorage.getItem(CONNECTING);
    sessionStorage.removeItem(CONNECTING);
    return platform && platform in names ? platform as PlatformType : null;
  } catch { return null; }
}

export interface ConnectResult { done?: string; problem?: { title: string; message: string; variant: "warning" | "danger" } }
/** What people read when a platform has sent them back. */
export function connectResult(platform: PlatformType | null, params: { get(name: string): string | null }): ConnectResult {
  const name = platform ? platformName(platform) : "";
  if (params.get("oauth") === "error") {
    const message = params.get("message");
    return { problem: platform === "FACEBOOK" ? { title: "Đăng nhập Facebook thất bại", message: message || "Không thể xác thực Facebook", variant: "danger" }
      : { title: `Chưa kết nối được ${name}`.trim(), message: message || "Thử lại.", variant: "danger" } };
  }
  const skipped = params.get("skipped");
  return {
    done: platform === "FACEBOOK" ? `🎉 Đăng nhập Facebook thành công! Đã tự động kết nối và đồng bộ ${params.get("count") || "các"} Fanpage vào hệ thống.` : `Đã kết nối ${name}`.trim() + ".",
    problem: skipped ? { title: "Một số Fanpage chưa được kết nối", message: `Các Fanpage sau đã được liên kết với một workspace khác nên bị bỏ qua: ${skipped}`, variant: "warning" } : undefined,
  };
}

/** What the check of a channel's connection has found out. */
export function checkResult(result: VerifyTokenResponse, platform?: PlatformType): { tone: "success" | "warning" | "danger"; label: string; detail?: string } {
  if (result.is_valid) return { tone: "success", label: "Kết nối tốt" };
  if (result.token_status === "ACTIVE") return { tone: "warning", label: "Chưa kiểm tra được", detail: "Thử lại sau." };
  return {
    tone: "danger", label: "Kết nối không còn dùng được",
    detail: result.account_changed ? "Tài khoản đang dùng một kênh khác." : result.error && result.error !== "token invalid" ? `${platformName(platform)} không trả lời. Thử lại sau.` : undefined,
  };
}

/** Removes a channel. If posts are on their way it asks once more before they are given up; null: the channel stays. */
export async function removeChannel<T>(remove: (abandon: boolean) => Promise<T>, ask: (question: string) => Promise<boolean>): Promise<T | null> {
  try { return await remove(false); }
  catch (err) {
    const open = (err as { openPosts?: number }).openPosts;
    if (!open) throw err;
    return await ask(`Kênh còn ${open} bài đang đăng. Xoá luôn?`) ? remove(true) : null;
  }
}

/** What deleting a channel does not reach. YouTube wants it said before the deletion. */
export function stays(platform?: PlatformType): string {
  if (platform === "YOUTUBE") return " Video đã đăng vẫn còn trên YouTube; muốn xoá thì vào YouTube Studio.";
  return platform === "TIKTOK" ? " Video đã gửi vẫn còn trên TikTok." : "";
}

/** Where a person takes back the access that PostPilot could not take back itself. */
export function accessLeft(platform?: PlatformType): string {
  const where = platform === "YOUTUBE" ? "tài khoản Google" : `app ${platformName(platform)}`;
  return `Đã xoá kênh, nhưng chưa thu hồi được quyền ở ${platformName(platform)}. Gỡ PostPilot trong ${where}.`;
}
