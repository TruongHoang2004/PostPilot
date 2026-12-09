"use client";

import { useState } from "react";
import { Sparkles } from "lucide-react";
import { MediaType } from "@/lib/types";
import { api } from "@/lib/api";
import { useDialog } from "@/context/DialogContext";
import { MediaUploader } from "./MediaUploader";
import { Select } from "./Select";

const toneOptions = [
  { label: "Chuyên nghiệp", value: "chuyên nghiệp, lôi cuốn, tạo tương tác cao" },
  { label: "Bắt trend / Hài hước", value: "hài hước, dí dỏm, bắt trend giới trẻ" },
  { label: "Bán hàng / Giảm giá", value: "bán hàng hấp dẫn, kêu gọi mua ngay, khan hiếm" },
  { label: "Truyền cảm hứng", value: "truyền cảm hứng sâu sắc, triết lý kinh doanh" },
];

interface PostContentFieldsProps {
  idPrefix: string;
  content: string;
  onContentChange: (value: string) => void;
  mediaType: MediaType;
  onMediaTypeChange: (value: MediaType) => void;
  urls: string[];
  onUrlsChange: (value: string[]) => void;
  onUploadingChange: (value: boolean) => void;
  rows?: number;
}

/** The one writing UI for a post's content (text, AI draft, media), used by the composer and the library editor. */
export function PostContentFields({ idPrefix, content, onContentChange, mediaType, onMediaTypeChange, urls, onUrlsChange, onUploadingChange, rows = 8 }: PostContentFieldsProps) {
  const { alert, toast } = useDialog();
  const [aiTopic, setAiTopic] = useState("");
  const [aiTone, setAiTone] = useState(toneOptions[0].value);
  const [generating, setGenerating] = useState(false);

  const handleGenerateAI = async () => {
    if (!aiTopic.trim()) { alert({ title: "Thiếu chủ đề", message: "Nhập chủ đề để AI gợi ý nội dung.", variant: "warning" }); return; }
    setGenerating(true);
    try { const res = await api.generateAI(aiTopic.trim(), aiTone); if (res.generated_content) { onContentChange(res.generated_content); toast("AI đã viết xong nội dung.", "success"); } }
    catch (err) { alert({ title: "Lỗi AI", message: err instanceof Error ? err.message : "Không thể kết nối AI", variant: "danger" }); }
    finally { setGenerating(false); }
  };

  return <>
    <MediaUploader idPrefix={idPrefix} mediaType={mediaType} onMediaTypeChange={onMediaTypeChange} urls={urls} onUrlsChange={onUrlsChange} onUploadingChange={onUploadingChange} />
    <section className="composer-section" aria-label="Soạn nội dung">
      <div className="composer-row-head"><label className="composer-label" htmlFor={`${idPrefix}-content`}>Nội dung</label><span className="dispatch-muted text-xs">{content.length} ký tự</span></div>
      <textarea id={`${idPrefix}-content`} rows={rows} value={content} onChange={e => onContentChange(e.target.value)} placeholder="Viết nội dung, thêm link, lời kêu gọi hành động và hashtag…" />
      <div className="ai-row">
        <input type="text" aria-label="Chủ đề để AI gợi ý" placeholder="Chủ đề để AI viết nháp, ví dụ: ra mắt bộ sưu tập thu đông" value={aiTopic} onChange={e => setAiTopic(e.target.value)} onKeyDown={e => { if (e.key === "Enter") { e.preventDefault(); handleGenerateAI(); } }} />
        <Select aria-label="Giọng văn" value={aiTone} onChange={setAiTone}>{toneOptions.map(t => <option key={t.value} value={t.value}>{t.label}</option>)}</Select>
        <button type="button" className="dispatch-button" onClick={handleGenerateAI} disabled={generating}><Sparkles size={15} className={generating ? "animate-spin" : ""} />{generating ? "Đang viết…" : "AI viết nháp"}</button>
      </div>
    </section>
  </>;
}
