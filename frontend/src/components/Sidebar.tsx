"use client";

import { useEffect, useState } from "react";
import { SystemHealth } from "@/lib/types";
import { api } from "@/lib/api";
import { noteConnecting } from "@/lib/platforms";
import { FACEBOOK_SIGNIN_ENABLED } from "@/lib/features";
import { ArrowUpRight, CalendarDays, Check, CheckCircle2, ChevronUp, FileText, Flag, History, LogOut, Menu, Moon, Plus, RefreshCw, Sun, Users, X, type LucideIcon } from "lucide-react";
import { useTheme } from "@/context/ThemeContext";
import { useOrg } from "@/context/OrgContext";
import { Modal } from "./Modal";
import { useDialog } from "@/context/DialogContext";
import { Select } from "./Select";

export type NavigationTab = "studio" | "library" | "approvals" | "pages" | "team" | "history" | "activity";
interface SidebarProps {
  health: SystemHealth | null;
  pendingApprovalsCount?: number;
  loading: boolean;
  autoRefresh: boolean;
  onToggleAutoRefresh: () => void;
  onManualRefresh: () => void;
  activeTab: NavigationTab;
  onTabChange: (tab: NavigationTab) => void;
}

export function Sidebar({ health, pendingApprovalsCount = 0, loading, autoRefresh, onToggleAutoRefresh, onManualRefresh, activeTab, onTabChange }: SidebarProps) {
  const { theme, toggleTheme } = useTheme();
  const { currentOrg, currentUser, organizations, switchOrg, createOrg, currentRole, logout, facebookLinked, setFacebookLinked } = useOrg();
  const { toast } = useDialog();
  const [creating, setCreating] = useState(false);
  const [newName, setNewName] = useState("");
  const [busy, setBusy] = useState(false);
  const [createError, setCreateError] = useState("");
  const [open, setOpen] = useState(false);
  useEffect(() => {
    if (!open) return;
    const close = (event: KeyboardEvent) => { if (event.key === "Escape") setOpen(false); };
    window.addEventListener("keydown", close);
    return () => window.removeEventListener("keydown", close);
  }, [open]);
  const go = (tab: NavigationTab) => { setOpen(false); onTabChange(tab); };
  const tabs: { id: NavigationTab; name: string; icon: LucideIcon }[] = [
    { id: "history", name: "Lịch đăng", icon: CalendarDays }, { id: "library", name: "Kho nội dung", icon: FileText },
    { id: "approvals", name: "Phê duyệt", icon: CheckCircle2 }, { id: "pages", name: "Kênh", icon: Flag }, { id: "team", name: "Đội nhóm", icon: Users }, { id: "activity", name: "Nhật ký hoạt động", icon: History },
  ];
  const composing = activeTab === "studio";
  const createButton = <button className="dispatch-button primary dispatch-create" aria-current={composing ? "page" : undefined} onClick={() => go("studio")}><Plus size={16} aria-hidden="true" />Tạo bài</button>;
  const roleLabel: Record<string, string> = { OWNER: "Chủ sở hữu", ADMIN: "Quản trị viên", MEMBER: "Thành viên" };
  return <>
    <div className="dispatch-topbar">
      <button className="dispatch-icon-button" onClick={() => setOpen(true)} aria-label="Mở menu" aria-expanded={open} aria-controls="app-sidebar"><Menu size={20} /></button>
      <button className="dispatch-brand" onClick={() => go("history")} aria-label="PostPilot — về lịch đăng">POSTPILOT<span>↗</span></button>
      {createButton}
    </div>
    {open && <div className="dispatch-sidebar-backdrop" onClick={() => setOpen(false)} aria-hidden="true" />}
    <aside id="app-sidebar" className={`dispatch-sidebar ${open ? "open" : ""}`}>
      <div className="dispatch-sidebar-head">
        <button className="dispatch-brand" onClick={() => go("history")} aria-label="PostPilot — về lịch đăng">POSTPILOT<span>↗</span></button>
        <button className="dispatch-icon-button dispatch-sidebar-close" onClick={() => setOpen(false)} aria-label="Đóng menu"><X size={20} /></button>
      </div>
      <div className="dispatch-workspace">
        <label htmlFor="workspace-select">Workspace</label>
        <Select id="workspace-select" value={currentOrg?.id || ""} onChange={id => {
          const org = organizations.find(item => item.id === id);
          if (org) switchOrg(org);
        }}>{organizations.map(org => <option key={org.id} value={org.id}>{org.name}</option>)}</Select>
      </div>
      {createButton}
      <nav className="dispatch-navigation" aria-label="Điều hướng chính">{tabs.map(({ id, name, icon: Icon }) => <button key={id} aria-current={activeTab === id ? "page" : undefined} onClick={() => go(id)}><Icon size={17} aria-hidden="true" />{name}{id === "approvals" && pendingApprovalsCount > 0 && <span className="dispatch-count">{pendingApprovalsCount}</span>}</button>)}</nav>
      <div className="dispatch-sidebar-foot">
        <div className="dispatch-sidebar-status">
          <span className={`dispatch-connection ${health?.status === "healthy" ? "connected" : ""}`}><span aria-hidden="true" />{health?.status === "healthy" ? "Đã kết nối" : "Chưa xác nhận kết nối"}</span>
          <button className="dispatch-icon-button" onClick={onManualRefresh} disabled={loading} aria-label="Làm mới dữ liệu"><RefreshCw size={17} className={loading ? "animate-spin" : ""} /></button>
        </div>
        <details className="dispatch-account">
          <summary aria-label={`Tài khoản: ${currentUser?.full_name || currentUser?.email || "người dùng"}`}><span className="dispatch-avatar">{(currentUser?.full_name || currentUser?.email || "?").slice(0, 1).toUpperCase()}</span><span className="dispatch-account-name">{currentUser?.full_name || currentUser?.email}</span><ChevronUp size={14} aria-hidden="true" /></summary>
          <div className="dispatch-account-menu">
            <p className="font-medium break-words">{currentUser?.full_name || currentUser?.email}</p><p className="dispatch-muted text-sm mb-3">{roleLabel[currentRole] || currentRole}</p>
            <button onClick={toggleTheme}>{theme === "light" ? <Moon size={16} /> : <Sun size={16} />}Giao diện {theme === "light" ? "tối" : "sáng"}</button>
            <button onClick={onToggleAutoRefresh} aria-pressed={autoRefresh}><Check aria-hidden="true" size={16} style={{ opacity: autoRefresh ? 1 : 0 }} />Tự cập nhật mỗi 5 giây</button>
            <button onClick={() => { setCreateError(""); setCreating(true); }}><Plus size={16} />Tạo workspace mới</button>
            {FACEBOOK_SIGNIN_ENABLED && (facebookLinked ? <button onClick={async () => { try { await api.unlinkFacebook(); setFacebookLinked(false); toast("Đã hủy liên kết Facebook.", "success"); } catch (e) { toast(e instanceof Error ? e.message : "Không thể hủy liên kết", "danger"); } }}><Check aria-hidden="true" size={16} />Đã liên kết Facebook · Hủy liên kết</button> : <button onClick={async () => { try { const page = await api.getFBLinkUrl(); noteConnecting("FACEBOOK"); window.location.href = page; } catch (e) { toast(e instanceof Error ? e.message : "Không thể liên kết Facebook", "danger"); } }}>Liên kết Facebook để đăng nhập nhanh</button>)}
            <button onClick={logout}><LogOut size={16} />Đăng xuất</button>
          </div>
        </details>
      </div>
    </aside>
    {creating && <Modal labelledBy="create-workspace-heading" onClose={() => setCreating(false)}><section className="dispatch-panel dispatch-create-org">
      <div className="dispatch-section-heading"><h2 id="create-workspace-heading">Workspace mới</h2><button className="dispatch-icon-button" onClick={() => setCreating(false)} aria-label="Đóng"><X size={20} /></button></div>
      <form onSubmit={async event => {
        event.preventDefault(); setBusy(true); setCreateError("");
        try { await createOrg(newName.trim()); setCreating(false); setNewName(""); toast("Đã tạo workspace.", "success"); }
        catch (error) { setCreateError(error instanceof Error ? error.message : "Không thể tạo workspace"); }
        finally { setBusy(false); }
      }}>{createError && <p role="alert" className="dispatch-error">{createError}</p>}<label className="dispatch-field">Tên workspace<input autoFocus required value={newName} onChange={event => setNewName(event.target.value)} placeholder="Tên doanh nghiệp hoặc đội nhóm" /></label><button disabled={busy || !newName.trim()} className="dispatch-button primary mt-5">{busy ? "Đang tạo…" : "Tạo workspace"}<ArrowUpRight size={16} /></button></form>
    </section></Modal>}
  </>;
}
