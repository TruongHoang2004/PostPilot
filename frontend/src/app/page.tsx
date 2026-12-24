"use client";

import React, { useState, useEffect, useCallback, useRef } from "react";
import Link from "next/link";
import { Plus } from "lucide-react";
import { AuthGate } from "@/components/AuthGate";
import { Sidebar, NavigationTab } from "@/components/Sidebar";
import { ComposerEdit, PostComposer } from "@/components/PostComposer";
import { ScheduleView } from "@/components/ScheduleView";
import { LibraryManager } from "@/components/LibraryManager";
import { AddPageDialog } from "@/components/AddPageDialog";
import { PageManager } from "@/components/PageManager";
import { PageHealthView } from "@/components/PageHealthView";
import { ApprovalInbox } from "@/components/ApprovalInbox";
import { ActivityLog } from "@/components/ActivityLog";
import { TeamAndGroupsManager } from "@/components/TeamAndGroupsManager";
import { api } from "@/lib/api";
import { Channel, Post, SystemHealth, SystemStats } from "@/lib/types";
import { useDialog } from "@/context/DialogContext";
import { useOrg } from "@/context/OrgContext";

export default function Home() {
  const { currentOrg, currentUser, loading } = useOrg();
  if (loading) return <main className="min-h-screen flex items-center justify-center">Đang xác minh tài khoản…</main>;
  if (!currentOrg || !currentUser) return <AuthGate />;
  return <Studio key={`${currentUser.id}:${currentOrg.id}`} />;
}

function Studio() {
  const { alert, toast } = useDialog();
  const { currentOrg, canManageOrg } = useOrg();
  const [addingPage, setAddingPage] = useState(false);
  const [activeTab, setActiveTabRaw] = useState<NavigationTab>("history");
  // Everything that exists is edited in the composer too. The tab it was opened from stays mounted (hidden), so
  // closing the editor returns to the same filters and position.
  const [editing, setEditing] = useState<{ target: ComposerEdit; from: NavigationTab } | null>(null);
  const [savedCount, setSavedCount] = useState(0);
  // Page health view: one per Page, linkable as ?page=<channel id> inside the Fanpage tab.
  const [healthPageId, setHealthPageIdRaw] = useState<string | null>(null);
  const setHealthPageId = useCallback((id: string | null) => {
    setHealthPageIdRaw(id);
    if (typeof window === "undefined") return;
    const url = new URL(window.location.href);
    if (id) url.searchParams.set("page", id); else { url.searchParams.delete("page"); url.searchParams.delete("org"); }
    window.history.replaceState({}, "", url.pathname + url.search);
  }, []);
  useEffect(() => {
    const id = new URLSearchParams(window.location.search).get("page");
    if (id) { setHealthPageIdRaw(id); setActiveTabRaw("pages"); }
  }, []);
  const setActiveTab = (tab: NavigationTab) => { setEditing(null); setActiveTabRaw(tab); if (tab !== "pages") setHealthPageId(null); };
  const openEditor = (target: ComposerEdit) => { setEditing({ target, from: activeTab }); setActiveTabRaw("studio"); window.scrollTo(0, 0); };
  const closeEditor = (saved: boolean) => { setActiveTabRaw(editing?.from ?? "history"); setEditing(null); if (saved) { setSavedCount(n => n + 1); void fetchAllData(); } };
  const mounted = (tab: NavigationTab) => activeTab === tab || editing?.from === tab;
  const [health, setHealth] = useState<SystemHealth | null>(null);
  const [stats, setStats] = useState<SystemStats | null>(null);
  const [channels, setChannels] = useState<Channel[]>([]);
  const [upcoming, setUpcoming] = useState<Post[]>([]);
  const [refreshToken, setRefreshToken] = useState(0);
  const [loading, setLoading] = useState<boolean>(true);
  const [dataError, setDataError] = useState<string | null>(null);
  const [autoRefresh, setAutoRefresh] = useState<boolean>(true);

  const requestEpoch = useRef(0);
  useEffect(() => () => { requestEpoch.current++; }, []);

  const fetchAllData = useCallback(async () => {
    if (!currentOrg) { setChannels([]); setUpcoming([]); setStats(null); return; }
    const epoch = ++requestEpoch.current;
    const since = new Date(Date.now() - 24 * 60 * 60 * 1000).toISOString();
    try {
      const [healthData, statsData, channelsData, postsData] = await Promise.allSettled([
        api.getHealth(),
        api.getStats(),
        api.getChannels(),
        api.queryPosts({ from: since, limit: 500 }),
      ]);

      if (epoch !== requestEpoch.current) return;
      const failed = [statsData, channelsData, postsData].some(result => result.status === "rejected");
      setDataError(failed ? "Không tải được một phần dữ liệu. Thông tin đang hiển thị có thể chưa được cập nhật." : null);
      if (healthData.status === "fulfilled") setHealth(healthData.value); else setHealth(null);
      if (statsData.status === "fulfilled") setStats(statsData.value);
      if (channelsData.status === "fulfilled") setChannels(channelsData.value);
      if (postsData.status === "fulfilled") setUpcoming(postsData.value);
      setRefreshToken(token => token + 1);
    } catch (err) {
      if (epoch === requestEpoch.current) setDataError("Không tải được dữ liệu. Vui lòng thử lại.");
    } finally {
      if (epoch === requestEpoch.current) setLoading(false);
    }
  }, [currentOrg]);

  // Fetch when workspace/org changes
  useEffect(() => {
    fetchAllData();
  }, [fetchAllData, currentOrg]);

  // Handle OAuth callback URL status
  useEffect(() => {
    if (typeof window === "undefined") return;
    const params = new URLSearchParams(window.location.search);
    const oauthStatus = params.get("oauth");
    if (oauthStatus === "success") {
      const count = params.get("count") || "các";
      const skipped = params.get("skipped");
      toast(`🎉 Đăng nhập Facebook thành công! Đã tự động kết nối và đồng bộ ${count} Fanpage vào hệ thống.`, "success");
      if (skipped) alert({ title: "Một số Fanpage chưa được kết nối", message: `Các Fanpage sau đã được liên kết với một workspace khác nên bị bỏ qua: ${skipped}`, variant: "warning" });
      fetchAllData();
      window.history.replaceState({}, "", window.location.pathname);
    } else if (oauthStatus === "linked") {
      toast("Đã liên kết Facebook. Từ nay bạn có thể đăng nhập bằng Facebook.", "success");
      window.history.replaceState({}, "", window.location.pathname);
    } else if (oauthStatus === "error") {
      const msg = params.get("message") || "Không thể xác thực Facebook";
      alert({
        title: "Đăng nhập Facebook thất bại",
        message: msg,
        variant: "danger",
      });
      window.history.replaceState({}, "", window.location.pathname);
    }
  }, [fetchAllData, toast, alert]);

  // Auto-refresh timer every 5s
  useEffect(() => {
    if (!autoRefresh) return;
    const interval = setInterval(() => {
      fetchAllData();
    }, 5000);
    return () => clearInterval(interval);
  }, [autoRefresh, fetchAllData]);


  const headings: Record<NavigationTab, { title: string }> = {
    history: { title: "Lịch đăng của bạn." },
    library: { title: "Kho nội dung." },
    studio: { title: editing ? "Sửa bài viết." : "Tạo bài viết." },
    approvals: { title: "Sẵn sàng để duyệt." },
    pages: { title: healthPageId ? "Sức khoẻ Page." : "Fanpage." },
    team: { title: "Cùng nhau làm nội dung." },
    activity: { title: "Nhật ký hoạt động." },
  };
  return (
    <div className="dispatch-app">
      <Sidebar health={health} pendingApprovalsCount={stats?.pending_approval_posts || 0} loading={loading}
        autoRefresh={autoRefresh} onToggleAutoRefresh={() => setAutoRefresh(!autoRefresh)} onManualRefresh={fetchAllData}
        activeTab={activeTab} onTabChange={setActiveTab} />
      <div className="dispatch-content">
      <main className="dispatch-main">
        <div className="dispatch-page-heading"><div><h1>{headings[activeTab].title}</h1></div>
          {activeTab === "pages" && !healthPageId && canManageOrg && <button type="button" className="dispatch-button primary" onClick={() => setAddingPage(true)}><Plus size={16} aria-hidden="true" />Thêm Page</button>}
        </div>
        {dataError && <div className="dispatch-error" role="alert">{dataError}<button onClick={fetchAllData}>Thử lại</button></div>}
        {mounted("history") && <div hidden={activeTab !== "history"}><ScheduleView channels={channels} refreshToken={refreshToken} onRefresh={fetchAllData} onCompose={() => setActiveTab("studio")} onOpenLibrary={() => setActiveTab("library")} onEditPost={post => openEditor({ kind: "post", post })} onEditDraft={item => openEditor({ kind: "library", item })} /></div>}
        {mounted("library") && <div hidden={activeTab !== "library"}><LibraryManager channels={channels} posts={upcoming} refreshToken={refreshToken} onChanged={fetchAllData} onCreate={() => setActiveTab("studio")} onEdit={item => openEditor({ kind: "library", item })} /></div>}
        {editing && activeTab === "studio" && <section aria-label="Sửa bài viết"><PostComposer channels={channels} posts={upcoming} onSuccess={fetchAllData} edit={editing.target} onClose={closeEditor} /></section>}
        <section hidden={activeTab !== "studio" || !!editing} aria-label="Soạn bài viết"><PostComposer channels={channels} posts={upcoming} onSuccess={fetchAllData} /></section>
        {activeTab === "pages" && healthPageId && <PageHealthView channelId={healthPageId} channels={channels} onSelect={setHealthPageId} onBack={() => setHealthPageId(null)} />}
        {activeTab === "pages" && !healthPageId && <PageManager channels={channels} loading={loading} onRefresh={fetchAllData} onAdd={() => setAddingPage(true)} onOpenHealth={setHealthPageId} />}
        {addingPage && <AddPageDialog onClose={() => setAddingPage(false)} onAdded={fetchAllData} />}
        <div className="dispatch-legacy">
          {mounted("approvals") && <div hidden={activeTab !== "approvals"}><ApprovalInbox onEditPost={post => openEditor({ kind: "post", post })} reloadKey={savedCount} /></div>}
          {activeTab === "team" && <TeamAndGroupsManager />}
          {activeTab === "activity" && <ActivityLog />}
        </div>
      </main>
      <footer className="dispatch-footer"><span>PostPilot</span><nav aria-label="Thông tin pháp lý"><Link href="/privacy">Quyền riêng tư</Link><Link href="/terms">Điều khoản</Link><Link href="/data-deletion">Xóa dữ liệu</Link></nav></footer>
      </div>
    </div>
  );
}
