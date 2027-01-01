"use client";

import { useCallback, useEffect, useState } from "react";
import { RefreshCw } from "lucide-react";
import { AuditLog } from "@/lib/types";
import { api } from "@/lib/api";

const actionLabels: Record<string, string> = {
  POST_CREATE: "Tạo bài đăng", POST_BULK_CREATE: "Tạo hàng loạt", POST_UPDATE: "Sửa bài đăng", POST_UNSCHEDULE: "Gỡ lịch bài đăng",
  POST_CANCEL: "Huỷ bài đăng", POST_RESEND: "Đăng lại bài chưa rõ kết quả",
  POST_SUBMIT_APPROVAL: "Gửi duyệt", POST_REVIEW_APPROVED: "Duyệt bài", POST_REVIEW_REJECTED: "Từ chối bài",
  LIBRARY_CREATE: "Thêm vào kho", LIBRARY_UPDATE: "Sửa nội dung kho", LIBRARY_DELETE: "Xoá khỏi kho", LIBRARY_RESTORE: "Khôi phục vào kho", LIBRARY_SCHEDULE: "Lên lịch từ kho",
  CHANNEL_CREATED: "Kết nối kênh", CHANNEL_DELETE: "Xoá kênh",
};
const entityLabels: Record<string, string> = { POST: "Bài đăng", POST_BATCH: "Lô bài", LIBRARY_ITEM: "Nội dung trong kho", CHANNEL: "Kênh" };
const humanize = (value: string) => { const t = value.toLowerCase().replace(/_/g, " "); return t.charAt(0).toUpperCase() + t.slice(1); };
const actionLabel = (value: string) => actionLabels[value] ?? humanize(value);
const entityLabel = (value: string) => entityLabels[value] ?? humanize(value);

/** Workspace audit trail: who did what, newest first. */
export function ActivityLog() {
  const [logs, setLogs] = useState<AuditLog[]>([]);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);

  const load = useCallback(async () => {
    setLoading(true);
    try { setLogs(await api.getAuditLogs(100)); setError(null); }
    catch (err) { setError(err instanceof Error ? err.message : "Không tải được nhật ký"); }
    finally { setLoading(false); }
  }, []);
  useEffect(() => { void load(); }, [load]);

  return <section aria-label="Nhật ký hoạt động">
    <div className="schedule-toolbar">
      <button className="dispatch-button" onClick={load} disabled={loading}><RefreshCw size={15} className={loading ? "animate-spin" : ""} aria-hidden="true" />Làm mới</button>
      <span className="dispatch-muted text-xs" role="status">{loading ? "Đang tải…" : `${logs.length} bản ghi`}</span>
    </div>
    {error && <div className="dispatch-error" role="alert">{error}<button onClick={load}>Thử lại</button></div>}
    {!loading && !error && logs.length === 0 && <div className="schedule-empty"><h3>Chưa có hoạt động nào.</h3></div>}
    {logs.length > 0 && <ul className="activity-list">{logs.map(log => <li key={log.id}>
      <time dateTime={log.created_at} title={log.created_at ? new Date(log.created_at).toLocaleString("vi-VN", { dateStyle: "full", timeStyle: "long" }) : undefined}>{log.created_at ? new Date(log.created_at).toLocaleString("vi-VN", { day: "2-digit", month: "2-digit", hour: "2-digit", minute: "2-digit" }) : "—"}</time>
      <strong>{actionLabel(log.action)}</strong>
      <span>{entityLabel(log.entity_type)}{log.entity_id ? ` · #${log.entity_id.slice(0, 8)}` : ""}</span>
    </li>)}</ul>}
  </section>;
}
