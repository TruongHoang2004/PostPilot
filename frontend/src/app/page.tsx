"use client";

import React, { useState, useEffect, useCallback, useRef } from "react";
import Link from "next/link";
import { AuthGate } from "@/components/AuthGate";
import { Sidebar, NavigationTab } from "@/components/Sidebar";
import { LibraryDraft, PostComposer } from "@/components/PostComposer";
import { ScheduleView } from "@/components/ScheduleView";
import { LibraryManager } from "@/components/LibraryManager";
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
  const { currentOrg } = useOrg();
  const [activeTab, setActiveTabRaw] = useState<NavigationTab>("history");
  const [libraryDraft, setLibraryDraft] = useState<LibraryDraft | null>(null);   // set while the composer writes a library post
  // Page health view: one per Page, linkable as ?page=<channel id> inside the Fanpage tab.
  const [healthPageId, setHealthPageIdRaw] = useState<string | null>(null);
  const setHealthPageId = useCallback((id: string | null) => {
    setHealthPageIdRaw(id);
    if (typeof window === "undefined") return;
    const url = new URL(window.location.href);
    if (id) url.searchParams.set("page", id); else url.searchParams.delete("page");
    window.history.replaceState({}, "", url.pathname + url.search);
  }, []);
  useEffect(() => {
    const id = new URLSearchParams(window.location.search).get("page");
    if (id) { setHealthPageIdRaw(id); setActiveTabRaw("pages"); }
  }, []);
  const setActiveTab = (tab: NavigationTab) => { setLibraryDraft(null); setActiveTabRaw(tab); if (tab !== "pages") setHealthPageId(null); };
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
    studio: { title: "Tạo bài viết." },
    approvals: { title: "Sẵn sàng để duyệt." },
    pages: { title: healthPageId ? "Sức khoẻ Page." : "Kết nối với độc giả." },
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
        </div>
        {dataError && <div className="dispatch-error" role="alert">{dataError}<button onClick={fetchAllData}>Thử lại</button></div>}
        {activeTab === "history" && <><ScheduleView channels={channels} refreshToken={refreshToken} onRefresh={fetchAllData} onCompose={() => setActiveTab("studio")} onOpenLibrary={() => setActiveTab("library")} /></>}
        {activeTab === "library" && <LibraryManager channels={channels} posts={upcoming} refreshToken={refreshToken} onChanged={fetchAllData} onEdit={item => { setLibraryDraft({ item }); setActiveTabRaw("studio"); }} />}
        {libraryDraft && activeTab === "studio" && <section aria-label="Soạn bài cho kho"><PostComposer key={libraryDraft.item?.id ?? "new"} channels={channels} posts={upcoming} onSuccess={fetchAllData} libraryDraft={libraryDraft} onLibraryClose={saved => { setLibraryDraft(null); setActiveTabRaw("library"); if (saved) fetchAllData(); }} /></section>}
        <section hidden={activeTab !== "studio" || !!libraryDraft} aria-label="Soạn bài viết"><PostComposer channels={channels} posts={upcoming} onSuccess={fetchAllData} /></section>
        {activeTab === "pages" && healthPageId && <PageHealthView channelId={healthPageId} channels={channels} onSelect={setHealthPageId} onBack={() => setHealthPageId(null)} />}
        <div className="dispatch-legacy">
          {activeTab === "approvals" && <ApprovalInbox />}
          {activeTab === "pages" && !healthPageId && <PageManager channels={channels} loading={loading} onRefresh={fetchAllData} onOpenHealth={setHealthPageId} />}
          {activeTab === "team" && <TeamAndGroupsManager />}
          {activeTab === "activity" && <ActivityLog />}
        </div>
      </main>
      <footer className="dispatch-footer"><span>PostPilot</span><nav aria-label="Thông tin pháp lý"><Link href="/privacy">Quyền riêng tư</Link><Link href="/terms">Điều khoản</Link><Link href="/data-deletion">Xóa dữ liệu</Link></nav></footer>
      </div>
    </div>
  );
}
