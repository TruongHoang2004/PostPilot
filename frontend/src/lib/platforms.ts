import { PlatformType } from "./types";

const names: Record<PlatformType, string> = { FACEBOOK: "Facebook", LINKEDIN: "LinkedIn", TWITTER: "X", TIKTOK: "TikTok" };
/** The platform as people know it. */
export const platformName = (platform?: PlatformType): string => names[platform || "FACEBOOK"] || String(platform);
