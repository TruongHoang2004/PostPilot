"use client";

import { PlatformOptions, PlatformType } from "@/lib/types";
import { cleanLine, optionLines, syntheticLabel, textBytes, withOptions, youtubeLimits, youtubeOptions, youtubePrivacies } from "@/lib/options";

interface PlatformOptionsFieldsProps {
  idPrefix: string;
  platforms: PlatformType[];                       // whose options are asked for, see optionSections
  options: PlatformOptions;
  onChange: (next: PlatformOptions) => void;
  content: string;                                 // the text of the post, which is YouTube's description
}

/** What only one platform asks for, or does with a post. */
export function PlatformOptionsFields({ platforms, ...form }: PlatformOptionsFieldsProps) {
  return <>
    {platforms.includes("YOUTUBE") && <YouTubeFields {...form} />}
    {platforms.includes("TIKTOK") && <section className="composer-section option-fields" aria-labelledby={`${form.idPrefix}-tiktok`}>
      <h3 id={`${form.idPrefix}-tiktok`}>TikTok</h3>
      <PlatformOptionList platform="TIKTOK" options={form.options} />
    </section>}
  </>;
}

/** Nothing is preset: who may see a video and whom it is made for is for its author to say. */
function YouTubeFields({ idPrefix, options, onChange, content }: Omit<PlatformOptionsFieldsProps, "platforms">) {
  const { title = "", privacy, made_for_kids, synthetic_media } = youtubeOptions(options);
  const set = (change: Record<string, unknown>) => onChange(withOptions(options, "YOUTUBE", change));
  const id = `${idPrefix}-youtube`;
  const characters = cleanLine(title).length, bytes = textBytes(content.trim());
  return <section className="composer-section option-fields" aria-labelledby={id}>
    <h3 id={id}>YouTube</h3>
    <div className="composer-row-head"><label className="composer-label" htmlFor={`${id}-title`}>Tiêu đề YouTube</label><span className={`option-count${characters > youtubeLimits.title ? " over" : ""}`}>{characters}/{youtubeLimits.title}</span></div>
    <input id={`${id}-title`} type="text" value={title} onChange={event => set({ title: event.target.value })} />
    <div className="composer-row-head"><span className="composer-label" id={`${id}-privacy`}>Chế độ hiển thị</span>
      <div className="chip-row" role="group" aria-labelledby={`${id}-privacy`}>{youtubePrivacies.map(p => <button key={p.value} type="button" className="chip" aria-pressed={privacy === p.value} onClick={() => set({ privacy: privacy === p.value ? undefined : p.value })}>{p.label}</button>)}</div></div>
    <div className="composer-row-head"><span className="composer-label" id={`${id}-kids`}>Dành cho trẻ em</span>
      <div className="chip-row" role="group" aria-labelledby={`${id}-kids`}>{[true, false].map(kids => <button key={String(kids)} type="button" className="chip" aria-pressed={made_for_kids === kids} onClick={() => set({ made_for_kids: made_for_kids === kids ? undefined : kids })}>{kids ? "Có" : "Không"}</button>)}</div></div>
    <label className="check-item inline"><input type="checkbox" checked={synthetic_media === true} onChange={event => set({ synthetic_media: event.target.checked || undefined })} /><span>{syntheticLabel}</span></label>
    <div className="composer-row-head"><span className="composer-label">Phần mô tả</span><span className={`option-count${bytes > youtubeLimits.text ? " over" : ""}`}>{bytes}/{youtubeLimits.text} byte</span></div>
  </section>;
}

/** The options of a post, as its approver and its readers see them. */
export function PlatformOptionList({ platform, options }: { platform?: PlatformType; options?: PlatformOptions }) {
  const lines = optionLines(platform, options);
  if (lines.length === 0) return null;
  return <dl className="option-list">{lines.map(line => <div key={line.label}><dt>{line.label}</dt><dd>{line.value}</dd></div>)}</dl>;
}
