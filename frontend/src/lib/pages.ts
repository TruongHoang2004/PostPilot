import { TokenStatus } from "@/lib/types";

interface StatusView { label: string; tone: "success" | "warning" | "danger" }

const STATUS: Record<TokenStatus, StatusView> = {
  ACTIVE: { label: "Hoạt động", tone: "success" },
  WARNING: { label: "Cần chú ý", tone: "warning" },
  RATE_LIMITED: { label: "Bị giới hạn", tone: "warning" },
  EXPIRED: { label: "Hết hạn", tone: "danger" },
  REVOKED: { label: "Mất quyền", tone: "danger" },
};

/** How a Page's connection status is shown everywhere. */
export const tokenStatus = (status: TokenStatus): StatusView => STATUS[status] || { label: status, tone: "warning" };
