"use client";

import { useRef, useState } from "react";
import { ImagePlus, X } from "lucide-react";
import { api } from "@/lib/api";
import { useDialog } from "@/context/DialogContext";
import { CommentInput, PostComment } from "@/lib/types";

/** One comment being written: a message plus at most one uploaded image (a media asset). */
export interface CommentDraftInput { content: string; asset?: { id: string; url: string; name: string } }

export const MAX_COMMENTS = 10;

/** Editor state from stored comments (editing a library item); an attachment whose asset was deleted is dropped. */
export const fromStoredComments = (stored: PostComment[] | undefined): CommentDraftInput[] =>
  (stored || []).map(c => {
    const a = c.attachments?.find(x => x.media_asset_id && x.url);
    return { content: c.content, asset: a ? { id: a.media_asset_id, url: a.url!, name: a.url!.split("/").pop() || "Ảnh" } : undefined };
  });

/** Payload shape the API expects; empty comments are dropped. */
export const toCommentPayload = (drafts: CommentDraftInput[]): CommentInput[] =>
  drafts.map(d => ({ content: d.content.trim(), attachments: d.asset ? [{ media_asset_id: d.asset.id }] : [] }))
    .filter(c => c.content || c.attachments.length);

interface Props { value: CommentDraftInput[]; onChange: (next: CommentDraftInput[]) => void; onUploadingChange?: (uploading: boolean) => void }

/** Comments posted under the post right after it is published. Links go in the message; an image is the one allowed attachment. */
export function CommentsEditor({ value, onChange, onUploadingChange }: Props) {
  const { alert } = useDialog();
  const fileInput = useRef<HTMLInputElement>(null);
  const [uploadingIndex, setUploadingIndex] = useState<number | null>(null);

  const update = (i: number, patch: Partial<CommentDraftInput>) => onChange(value.map((c, j) => j === i ? { ...c, ...patch } : c));

  const upload = async (i: number, file: File) => {
    if (!file.type.startsWith("image/")) { alert({ title: "Chỉ nhận ảnh", message: "Facebook chỉ cho đính kèm một ảnh vào bình luận.", variant: "warning" }); return; }
    setUploadingIndex(i); onUploadingChange?.(true);
    try {
      const res = await api.uploadMedia(file);
      const asset = res.media_asset;
      if (!asset?.id) throw new Error("Máy chủ không trả về mã tệp");
      update(i, { asset: { id: asset.id, url: asset.public_url, name: asset.file_name } });
    } catch (err) {
      alert({ title: "Tải ảnh thất bại", message: err instanceof Error ? err.message : "Không xác định", variant: "danger" });
    } finally { setUploadingIndex(null); onUploadingChange?.(false); if (fileInput.current) fileInput.current.value = ""; }
  };

  return (
    <div className="dispatch-field">
      <span>Bình luận tự động sau khi đăng (tuỳ chọn, tối đa {MAX_COMMENTS})</span>
      {value.map((c, i) => (
        <div key={i} className="mt-1">
          <div className="flex gap-2">
            <textarea value={c.content} rows={2} maxLength={8000} aria-label={`Bình luận ${i + 1}`} onChange={e => update(i, { content: e.target.value })} placeholder="Nội dung bình luận, có thể dán nhiều link" />
            <button type="button" className="dispatch-button" aria-label={`Xoá bình luận ${i + 1}`} onClick={() => onChange(value.filter((_, j) => j !== i))}><X size={16} /></button>
          </div>
          <div className="flex gap-2 items-center mt-1">
            {c.asset
              ? <><img src={c.asset.url} alt={c.asset.name} className="h-12 w-12 object-cover rounded" /><span className="dispatch-muted text-xs">{c.asset.name}</span><button type="button" className="dispatch-button" onClick={() => update(i, { asset: undefined })}>Bỏ ảnh</button></>
              : <label className="dispatch-button"><ImagePlus size={15} />{uploadingIndex === i ? "Đang tải…" : "Đính kèm ảnh"}<input ref={fileInput} type="file" accept="image/*" hidden disabled={uploadingIndex !== null} onChange={e => { const f = e.target.files?.[0]; if (f) void upload(i, f); }} /></label>}
          </div>
        </div>
      ))}
      {value.length < MAX_COMMENTS && <button type="button" className="dispatch-button mt-1" onClick={() => onChange([...value, { content: "" }])}>+ Thêm bình luận</button>}
    </div>
  );
}
