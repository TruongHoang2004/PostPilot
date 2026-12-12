"use client";

import { useEffect, useRef, useState } from "react";
import { Film, FileText, Image as ImageIcon, Layers, Link as LinkIcon, Upload, Video, X } from "lucide-react";
import { MediaType } from "@/lib/types";
import { api } from "@/lib/api";
import { useDialog } from "@/context/DialogContext";

export const mediaTypeOptions: { type: MediaType; label: string; icon: typeof FileText }[] = [
  { type: "NONE", label: "Văn bản", icon: FileText }, { type: "LINK", label: "Liên kết", icon: LinkIcon }, { type: "IMAGE", label: "Ảnh", icon: ImageIcon },
  { type: "ALBUM", label: "Album", icon: Layers }, { type: "VIDEO", label: "Video", icon: Video }, { type: "REEL", label: "Reel", icon: Film },
];

interface MediaUploaderProps {
  mediaType: MediaType; onMediaTypeChange: (type: MediaType) => void;
  urls: string[]; onUrlsChange: (urls: string[]) => void;
  idPrefix: string; compact?: boolean;
  onUploadingChange?: (uploading: boolean) => void;
}

/** Media type chips, drag-and-drop upload with progress, URL entry and previews. Shared by every composer. */
export function MediaUploader({ mediaType, onMediaTypeChange, urls, onUrlsChange, idPrefix, compact, onUploadingChange }: MediaUploaderProps) {
  const { alert, toast } = useDialog();
  const fileInput = useRef<HTMLInputElement>(null);
  const [uploading, setUploading] = useState(false);
  const [progress, setProgress] = useState("");
  const [dragOver, setDragOver] = useState(false);
  const [urlText, setUrlText] = useState("");
  const [active, setActive] = useState(0);
  // Uploads resolve asynchronously; read the latest list instead of the closure captured at drop time.
  const latestUrls = useRef(urls);
  useEffect(() => { latestUrls.current = urls; }, [urls]);

  const setUploadingState = (state: boolean) => { setUploading(state); onUploadingChange?.(state); };
  const handleFile = async (file: File) => {
    const isVideo = file.type.startsWith("video/") || /\.(mp4|mov|webm|m4v)$/i.test(file.name);
    const isImage = file.type.startsWith("image/") || /\.(jpg|jpeg|png|webp|gif)$/i.test(file.name);
    if (!isVideo && !isImage) { if (fileInput.current) fileInput.current.value = ""; alert({ title: "Tệp không hỗ trợ", message: "Chỉ nhận ảnh (PNG, JPG, WebP, GIF) hoặc video (MP4, MOV, WebM).", variant: "warning" }); return; }
    if (uploading) { if (fileInput.current) fileInput.current.value = ""; return; }
    const current = latestUrls.current;
    if (isVideo && mediaType !== "REEL") onMediaTypeChange("VIDEO");
    else if (isImage && mediaType === "VIDEO") {
      if (!(latestUrls.current[0] && !isImageUrl(latestUrls.current[0]))) { if (fileInput.current) fileInput.current.value = ""; alert({ title: "Chưa có video", message: "Hãy thêm video trước, rồi chọn ảnh bìa cho video.", variant: "warning" }); return; }
    }
    else if (isImage && (mediaType === "NONE" || mediaType === "LINK")) onMediaTypeChange(current.length >= 1 ? "ALBUM" : "IMAGE");
    else if (isImage && mediaType === "IMAGE" && current.length >= 1) onMediaTypeChange("ALBUM");
    setUploadingState(true); setProgress("Đang tải lên 0%");
    try {
      const res = await api.uploadMedia(file, (percent, loaded, total) => setProgress(`Đang tải lên ${percent}% (${loaded}/${total} MB)`));
      if (res.public_url) {
        const list = latestUrls.current;
        const hasVideo = mediaType === "VIDEO" && !!list[0] && !isImageUrl(list[0]);
        if (isVideo && mediaType !== "REEL") {
          // A video post holds one video plus an optional cover: a new video replaces the old one and keeps the cover.
          const cover = hasVideo ? list.slice(1).find(isImageUrl) : undefined;
          onUrlsChange(cover ? [res.public_url, cover] : [res.public_url]);
        } else if (isImage && mediaType === "VIDEO") onUrlsChange([list[0], res.public_url]);
        else onUrlsChange([...list, res.public_url]);
        toast(isImage && mediaType === "VIDEO" ? "Đã đặt ảnh bìa cho video." : "Đã tải tệp lên máy chủ.", "success");
      }
    } catch (err) {
      alert({ title: "Tải tệp thất bại", message: err instanceof Error ? err.message : "Không xác định", variant: "danger" });
    } finally { setUploadingState(false); setProgress(""); if (fileInput.current) fileInput.current.value = ""; }
  };
  const addUrls = () => {
    const parts = urlText.split(/[\s,]+/).map(s => s.trim()).filter(Boolean);
    if (parts.length === 0) return;
    if (mediaType === "VIDEO") {
      // One video plus an optional cover image; an image URL sets the cover, anything else is the video.
      const cover = parts.find(isImageUrl), video = parts.find(p => !isImageUrl(p)) ?? urls[0];
      onUrlsChange([video, ...(cover ? [cover] : urls.slice(1))].filter(Boolean) as string[]);
      setUrlText(""); return;
    }
    onUrlsChange(mediaType === "LINK" ? [parts[0]] : [...urls, ...parts]);
    setUrlText("");
  };
  const removeUrl = (index: number) => { onUrlsChange(urls.filter((_, i) => i !== index)); setActive(0); };
  const isImageUrl = (url: string) => /\.(jpe?g|png|webp|gif)(\?|$)/i.test(url);
  const makeCover = (index: number) => { onUrlsChange([urls[index], ...urls.filter((_, i) => i !== index)]); setActive(0); };
  const isVideoUrl = (url: string) => ["VIDEO", "REEL"].includes(mediaType) || /\.(mp4|mov|webm|m4v)(\?|$)/i.test(url);
  const isLink = mediaType === "LINK";
  const isVideoPost = mediaType === "VIDEO";
  const hasFiles = !isLink && urls.length > 0;
  const current = isVideoPost ? urls[0] : urls[Math.min(active, urls.length - 1)];
  const videoCover = isVideoPost ? urls[1] : undefined;
  const needsMedia = ["IMAGE", "ALBUM", "VIDEO", "REEL"].includes(mediaType);

  return <div className={`media-uploader${compact ? " compact" : ""}`}>
    <div className="composer-row-head"><span className="composer-label" id={`${idPrefix}-format-label`}>Định dạng</span>
      <div className="chip-row" role="group" aria-labelledby={`${idPrefix}-format-label`}>{mediaTypeOptions.map(opt => { const Icon = opt.icon; return <button key={opt.type} type="button" className="chip" aria-pressed={mediaType === opt.type} onClick={() => onMediaTypeChange(opt.type)}><Icon size={14} aria-hidden="true" />{opt.label}</button>; })}</div>
    </div>
    {mediaType !== "NONE" && <>
      {hasFiles && <figure className={`media-stage${mediaType === "REEL" ? " portrait" : ""}`}>
        {isVideoUrl(current) ? <video key={current} src={current} controls preload="metadata" playsInline /> : <img key={current} src={current} alt="Tệp đính kèm" onError={e => { e.currentTarget.classList.add("broken"); }} />}
        <button type="button" className="media-remove" aria-label="Bỏ tệp này" onClick={() => removeUrl(Math.min(active, urls.length - 1))}><X size={16} /></button>
      </figure>}
      {!isLink && <div className={`dropzone${hasFiles ? " slim" : ""}${dragOver ? " active" : ""}${uploading ? " busy" : ""}`} role="button" tabIndex={0} aria-label="Tải ảnh hoặc video lên" aria-disabled={uploading} aria-busy={uploading}
        onClick={() => { if (!uploading) fileInput.current?.click(); }} onKeyDown={e => { if (e.key === "Enter" || e.key === " ") { e.preventDefault(); if (!uploading) fileInput.current?.click(); } }}
        onDragEnter={e => { e.preventDefault(); setDragOver(true); }} onDragOver={e => { e.preventDefault(); setDragOver(true); }} onDragLeave={() => setDragOver(false)}
        onDrop={e => { e.preventDefault(); setDragOver(false); const file = e.dataTransfer.files?.[0]; if (file) handleFile(file); }}>
        <input ref={fileInput} type="file" className="hidden" accept="video/*,image/*" onChange={e => { const file = e.target.files?.[0]; if (file) handleFile(file); }} />
        <Upload size={18} aria-hidden="true" />
        <span>{uploading ? progress : hasFiles ? "Thay hoặc thêm tệp khác" : compact ? "Kéo thả hoặc nhấn để chọn tệp" : "Kéo thả ảnh/video vào đây hoặc nhấn để chọn tệp"}</span>
        {!compact && !hasFiles && <small>PNG, JPG, WebP, GIF hoặc MP4, MOV, WebM (video tới 500MB)</small>}
      </div>}
      <div className="url-entry">
        <label className="dispatch-field"><span className="sr-only">{isLink ? "Đường dẫn trang web" : "Đường dẫn ảnh hoặc video"}</span>
          <input id={`${idPrefix}-url`} type="url" inputMode="url" value={urlText} placeholder={isLink ? "https://trang-web.vn/bai-viet" : "https://cdn.example.com/anh.jpg"} onChange={e => setUrlText(e.target.value)} onKeyDown={e => { if (e.key === "Enter") { e.preventDefault(); addUrls(); } }} /></label>
        <button type="button" className="dispatch-button" onClick={addUrls} disabled={!urlText.trim()}>{isLink ? "Dùng liên kết" : "Thêm đường dẫn"}</button>
      </div>
      {isLink && urls.length > 0 && <p className="media-link-row"><LinkIcon size={14} aria-hidden="true" />{urls[0]}<button type="button" className="media-remove inline" aria-label="Bỏ liên kết" onClick={() => removeUrl(0)}><X size={14} /></button></p>}
      {isVideoPost && hasFiles && <div className="media-cover-row">
        <span className="composer-label">Ảnh bìa video</span>
        {videoCover ? <><img src={videoCover} alt="Ảnh bìa" className="media-cover-preview" /><button type="button" className="dispatch-button" onClick={() => onUrlsChange([urls[0]])}>Bỏ ảnh bìa</button></>
          : <small className="dispatch-muted">Chưa chọn: Facebook sẽ tự lấy một khung hình. Tải ảnh lên hoặc dán đường dẫn ảnh (JPG/PNG) ở trên để đặt ảnh bìa.</small>}
      </div>}
      {!isVideoPost && hasFiles && urls.length > 1 && <ul className="media-grid" aria-label="Các tệp đính kèm">{urls.map((url, i) => <li key={`${url}-${i}`} className="media-thumb" aria-current={i === Math.min(active, urls.length - 1) ? "true" : undefined}>
        <button type="button" className="media-thumb-pick" aria-label={`Xem tệp ${i + 1}`} onClick={() => setActive(i)}>{isVideoUrl(url) ? <video src={url} preload="metadata" muted /> : <img src={url} alt="" loading="lazy" />}</button>
        {i === 0 && mediaType === "ALBUM" && <small className="media-cover-badge">Ảnh bìa</small>}
      </li>)}</ul>}
      {mediaType === "ALBUM" && urls.length > 1 && Math.min(active, urls.length - 1) > 0 && <button type="button" className="dispatch-button" onClick={() => makeCover(Math.min(active, urls.length - 1))}>Đặt ảnh này làm ảnh bìa album</button>}
      {needsMedia && urls.length === 0 && !uploading && <p className="dispatch-note warning">Định dạng này cần ít nhất một tệp ảnh/video.</p>}
      {isLink && urls.length === 0 && <p className="dispatch-note warning">Dán đường dẫn trang web cần chia sẻ.</p>}
    </>}
  </div>;
}
