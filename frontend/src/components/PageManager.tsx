"use client";

import { useEffect, useState } from "react";
import { Activity, AlertTriangle, Check, ChevronDown, Copy, Flag, RefreshCw, Search, Trash2, X } from "lucide-react";
import { Channel, ChannelConnection, VerifyTokenResponse } from "@/lib/types";
import { api } from "@/lib/api";
import { formatDate, matchesSearch } from "@/lib/utils";
import { tokenStatus } from "@/lib/pages";
import { accessLeft, checkResult, hasStatistics, platformName } from "@/lib/platforms";
import { useDialog } from "@/context/DialogContext";
import { useOrg } from "@/context/OrgContext";
import { usePlatformConnect } from "./AddPageDialog";
import { Modal } from "./Modal";

const HIGH_USAGE = 50;
const usage = (ch: Channel) => Math.max(ch.rate_limit_call_count || 0, ch.rate_limit_total_time || 0, ch.rate_limit_total_cputime || 0);
const message = (err: unknown) => err instanceof Error ? err.message : "Không xác định";

interface PageManagerProps {
  channels: Channel[];
  loading: boolean;
  onRefresh: () => void;
  onAdd: () => void;
  /** Opens the Page's statistics and health view. */
  onOpenHealth: (channelId: string) => void;
}

/** The connected channels. Ones that need attention come first; ids, token and quota are folded away on each card. */
export function PageManager({ channels, loading, onRefresh, onAdd, onOpenHealth }: PageManagerProps) {
  const { confirm, alert, toast } = useDialog();
  const { canManageOrg } = useOrg();
  const { connect, connecting } = usePlatformConnect();
  const [connections, setConnections] = useState<ChannelConnection[]>([]);
  const [search, setSearch] = useState("");
  const [busy, setBusy] = useState<{ id: string; action: "verify" | "delete" } | null>(null);
  const [verified, setVerified] = useState<{ page: string; result: VerifyTokenResponse } | null>(null);
  const [copiedId, setCopiedId] = useState<string | null>(null);

  // Per-account health; reloaded whenever the list of channels changes (connect, verify, delete).
  useEffect(() => {
    let cancelled = false;
    api.getConnections().then(list => { if (!cancelled) setConnections(list); }).catch(() => { if (!cancelled) setConnections([]); });
    return () => { cancelled = true; };
  }, [channels]);

  const copy = async (ch: Channel) => {
    try { await navigator.clipboard.writeText(ch.external_id); setCopiedId(ch.id); setTimeout(() => setCopiedId(null), 2000); }
    catch { toast("Trình duyệt không cho sao chép.", "warning"); }
  };
  const verify = async (ch: Channel) => {
    setBusy({ id: ch.id, action: "verify" });
    try { setVerified({ page: ch.name, result: await api.verifyChannelToken(ch.id) }); onRefresh(); }
    catch (err) { alert({ title: "Không kiểm tra được kết nối", message: message(err), variant: "danger" }); }
    finally { setBusy(null); }
  };
  const remove = async (ch: Channel) => {
    const ok = await confirm({ title: "Xoá kênh", message: `Ngắt kết nối và xoá “${ch.name}” khỏi PostPilot? Tất cả bài viết và lịch hẹn của kênh này trong PostPilot sẽ bị xoá theo.`, confirmText: "Xoá kênh", variant: "danger" });
    if (!ok) return;
    setBusy({ id: ch.id, action: "delete" });
    try {
      let done = await api.deleteChannel(ch.id).catch(err => err.openPosts ? Number(err.openPosts) : Promise.reject(err));
      if (typeof done === "number") {   // refused: so many posts are on their way
        if (!await confirm({ title: "Xoá kênh", message: `Kênh còn ${done} bài đang đăng. Xoá luôn?`, confirmText: "Xoá luôn", variant: "danger" })) return;
        done = await api.deleteChannel(ch.id, true);
      }
      if (done.access_revoked === false) alert({ title: "Đã xoá kênh", message: accessLeft(ch.platform), variant: "warning" });
      else toast(`Đã xoá kênh “${ch.name}”.`, "success");
      onRefresh();
    } catch (err) { alert({ title: "Không xoá được kênh", message: message(err), variant: "danger" }); }
    finally { setBusy(null); }
  };

  const broken = connections.filter(c => c.status === "EXPIRED" || c.status === "DEGRADED");
  const outcome = verified && checkResult(verified.result);
  const visible = channels.filter(c => matchesSearch(c.name, search) || c.external_id === search.trim())
    .sort((a, b) => Number(a.token_status === "ACTIVE") - Number(b.token_status === "ACTIVE"));

  if (channels.length === 0) return loading ? <div className="schedule-empty" role="status">Đang tải kênh…</div>
    : <div className="schedule-empty"><Flag size={27} aria-hidden="true" /><h3>Chưa có kênh nào.</h3>{canManageOrg ? <button type="button" className="dispatch-button" onClick={onAdd}>Thêm kênh đầu tiên</button> : <p>Quản trị viên của workspace có thể kết nối kênh.</p>}</div>;

  return <section aria-label="Danh sách kênh">
    {broken.map(c => <div key={c.id} className="page-alert" role="alert">
      <AlertTriangle size={17} aria-hidden="true" />
      <p><strong>Tài khoản {c.platform === "FACEBOOK" ? "" : `${platformName(c.platform)} `}{c.account_name || c.account_id} {c.status === "EXPIRED" ? "đã hết hạn kết nối" : `có ${c.expired_page_count} Page mất kết nối`}.</strong> Đăng nhập lại bằng tài khoản này{c.platform === "FACEBOOK" ? ", hoặc bằng một quản trị viên khác của Page" : ""}.</p>
      {canManageOrg && <button type="button" className="dispatch-button" onClick={() => connect(c.platform)} disabled={Boolean(connecting)}>Kết nối lại</button>}
    </div>)}
    <div className="page-list-head">
      <div className="schedule-search"><Search size={15} aria-hidden="true" /><input type="search" value={search} onChange={e => setSearch(e.target.value)} placeholder="Tìm kênh theo tên hoặc số điện thoại…" aria-label="Tìm kênh" /></div>
      <span className="dispatch-muted" aria-live="polite">{search.trim() ? `${visible.length}/${channels.length}` : channels.length} kênh</span>
    </div>
    {visible.length === 0 ? <div className="schedule-empty"><h3>Không có kênh nào khớp.</h3></div> : <ul className="page-grid" role="list">{visible.map(ch => {
      const status = tokenStatus(ch.token_status);
      const used = usage(ch);
      const working = busy?.id === ch.id ? busy.action : null;
      return <li key={ch.id}><article className="page-card">
        <header>
          <span className="dispatch-avatar" aria-hidden="true">{ch.name.charAt(0).toUpperCase()}</span>
          <div><h2>{ch.name}</h2><p>{ch.category || (ch.platform === "FACEBOOK" ? "Fanpage" : platformName(ch.platform))}{ch.connected_account_name && ch.connected_account_name !== ch.name ? ` · qua ${ch.connected_account_name}` : ""}</p></div>
          <span className={`dispatch-status ${status.tone}`}><span aria-hidden="true" />{status.label}</span>
        </header>
        {used > HIGH_USAGE && <p className="dispatch-note warning"><AlertTriangle size={14} aria-hidden="true" />Đã dùng {used}% giới hạn gọi API của Facebook.</p>}
        <div className="page-card-actions">
          {hasStatistics(ch.platform) && <button type="button" className="dispatch-button" onClick={() => onOpenHealth(ch.id)}><Activity size={15} aria-hidden="true" />Sức khoẻ</button>}
          <button type="button" className="dispatch-button" onClick={() => verify(ch)} disabled={working !== null}><RefreshCw size={15} aria-hidden="true" className={working === "verify" ? "animate-spin" : ""} />{working === "verify" ? "Đang kiểm tra…" : "Kiểm tra"}</button>
          <button type="button" className="dispatch-icon-button" onClick={() => remove(ch)} disabled={working !== null} aria-label={`Xoá kênh ${ch.name}`} title="Xoá kênh"><Trash2 size={16} aria-hidden="true" /></button>
        </div>
        <details>
          <summary>Thông tin kỹ thuật<ChevronDown size={15} aria-hidden="true" /></summary>
          <dl>
            <div><dt>ID kênh</dt><dd>{ch.external_id}<button type="button" onClick={() => copy(ch)} aria-label={`Sao chép ID của ${ch.name}`}>{copiedId === ch.id ? <Check size={13} /> : <Copy size={13} />}</button></dd></div>
            {ch.connected_account_id && <div><dt>Tài khoản kết nối</dt><dd>{ch.connected_account_id}</dd></div>}
            <div><dt>Token</dt><dd>{ch.masked_token || "Chưa có"}</dd></div>
            {hasStatistics(ch.platform) && <div><dt>Giới hạn API</dt><dd>{ch.rate_limit_call_count || 0}% lượt gọi · {ch.rate_limit_total_cputime || 0}% CPU · {ch.rate_limit_total_time || 0}% thời gian</dd></div>}
            <div><dt>Cập nhật</dt><dd>{formatDate(ch.updated_at)}</dd></div>
          </dl>
        </details>
      </article></li>;
    })}</ul>}

    {verified && outcome && <Modal labelledBy="verify-heading" onClose={() => setVerified(null)}><section className="dispatch-panel add-page">
      <div className="dispatch-section-heading"><h2 id="verify-heading">Kết nối của {verified.page}</h2><button type="button" className="dispatch-icon-button" onClick={() => setVerified(null)} aria-label="Đóng"><X size={20} /></button></div>
      <p><span className={`dispatch-status ${outcome.tone}`}>{outcome.label}</span></p>
      {outcome.detail && <p className="dispatch-error" role="alert">{outcome.detail}</p>}
      {verified.result.last_checked_at && <dl className="page-verify"><div><dt>Kiểm tra lúc</dt><dd>{formatDate(verified.result.last_checked_at)}</dd></div></dl>}
      {verified.result.debug_info && <dl className="page-verify">
        {(verified.result.debug_info.application || verified.result.debug_info.app_id) && <div><dt>Ứng dụng</dt><dd>{verified.result.debug_info.application || verified.result.debug_info.app_id}</dd></div>}
        <div><dt>Hạn dùng</dt><dd>{verified.result.debug_info.expires_at === 0 ? "Không có ngày hết hạn (vẫn có thể bị thu hồi)" : verified.result.debug_info.expires_at ? new Date(verified.result.debug_info.expires_at * 1000).toLocaleString("vi-VN") : "Không xác định"}</dd></div>
        <div><dt>Quyền đã cấp</dt><dd>{verified.result.debug_info.scopes?.join(", ") || "Không có"}</dd></div>
      </dl>}
    </section></Modal>}
  </section>;
}
