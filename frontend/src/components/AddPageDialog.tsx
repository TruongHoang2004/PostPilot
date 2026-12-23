"use client";

import { FormEvent, useState } from "react";
import { ChevronDown, X } from "lucide-react";
import { api } from "@/lib/api";
import { useDialog } from "@/context/DialogContext";
import { Modal } from "./Modal";

const message = (err: unknown) => err instanceof Error ? err.message : "Không xác định";

/** Sends the browser to Facebook login; every Page the account manages is connected on return. */
export function useFacebookConnect() {
  const { alert } = useDialog();
  const [connecting, setConnecting] = useState(false);
  const connect = async () => {
    setConnecting(true);
    try { window.location.href = await api.getFBOAuthLoginUrl(); }
    catch (err) { setConnecting(false); alert({ title: "Không mở được đăng nhập Facebook", message: message(err), variant: "danger" }); }
  };
  return { connect, connecting };
}

/** Every way to connect a Page: Facebook login first, tokens folded away for the rare manual case. */
export function AddPageDialog({ onClose, onAdded }: { onClose: () => void; onAdded: () => void }) {
  const { alert, toast } = useDialog();
  const { connect, connecting } = useFacebookConnect();
  const [userToken, setUserToken] = useState("");
  const [page, setPage] = useState({ externalId: "", name: "", category: "", token: "" });
  const [busy, setBusy] = useState(false);

  const run = async (title: string, action: () => Promise<string>) => {
    setBusy(true);
    try { toast(await action(), "success"); onAdded(); onClose(); }
    catch (err) { alert({ title, message: message(err), variant: "danger" }); }
    finally { setBusy(false); }
  };
  const exchange = (event: FormEvent) => {
    event.preventDefault();
    void run("Không lấy được danh sách Page", async () => `Đã kết nối ${(await api.exchangeUserToken(userToken.trim())).imported_count} Page.`);
  };
  const addManually = (event: FormEvent) => {
    event.preventDefault();
    void run("Không thêm được Page", async () => {
      await api.createChannel({ platform: "FACEBOOK", external_id: page.externalId.trim(), name: page.name.trim(), category: page.category.trim() || "Social Media", access_token: page.token.trim() });
      return `Đã thêm Page “${page.name.trim()}”.`;
    });
  };

  return <Modal labelledBy="add-page-heading" onClose={onClose} dismissOnBackdrop={false}>
    <section className="dispatch-panel add-page">
      <div className="dispatch-section-heading"><h2 id="add-page-heading">Thêm Page</h2><button type="button" className="dispatch-icon-button" onClick={onClose} aria-label="Đóng"><X size={20} /></button></div>
      <p className="dispatch-muted text-sm">Đăng nhập Facebook và chọn các Page bạn quản lý. Page sẽ tự xuất hiện trong danh sách.</p>
      <button type="button" className="dispatch-button primary add-page-facebook" onClick={connect} disabled={connecting || busy}>{connecting ? "Đang mở Facebook…" : "Đăng nhập bằng Facebook"}</button>

      <details className="detail-tech">
        <summary>Kết nối bằng User Token<ChevronDown size={16} aria-hidden="true" /></summary>
        <form className="add-page-form" onSubmit={exchange}>
          <p className="dispatch-muted text-xs">Tạo token trong Graph API Explorer với các quyền pages_show_list, pages_manage_posts, pages_read_engagement, pages_manage_engagement và pages_read_user_content.</p>
          <label className="dispatch-field">User Token<textarea required rows={3} value={userToken} onChange={e => setUserToken(e.target.value)} placeholder="EAAB…" autoComplete="off" spellCheck={false} /></label>
          <button type="submit" className="dispatch-button" disabled={busy || !userToken.trim()}>{busy ? "Đang kết nối…" : "Kết nối các Page"}</button>
        </form>
      </details>
      <details className="detail-tech">
        <summary>Nhập Page thủ công<ChevronDown size={16} aria-hidden="true" /></summary>
        <form className="add-page-form" onSubmit={addManually}>
          <label className="dispatch-field">Page ID<input required value={page.externalId} onChange={e => setPage({ ...page, externalId: e.target.value })} placeholder="102938475612345" /></label>
          <label className="dispatch-field">Tên Page<input required value={page.name} onChange={e => setPage({ ...page, name: e.target.value })} /></label>
          <label className="dispatch-field">Danh mục (tuỳ chọn)<input value={page.category} onChange={e => setPage({ ...page, category: e.target.value })} /></label>
          <label className="dispatch-field">Page Access Token<textarea required rows={3} value={page.token} onChange={e => setPage({ ...page, token: e.target.value })} placeholder="EAAB…" autoComplete="off" spellCheck={false} /></label>
          <button type="submit" className="dispatch-button" disabled={busy || !page.externalId.trim() || !page.name.trim() || !page.token.trim()}>{busy ? "Đang lưu…" : "Thêm Page"}</button>
        </form>
      </details>
    </section>
  </Modal>;
}
