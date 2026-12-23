"use client";

import { useState } from "react";
import { Channel, ChannelGroup } from "@/lib/types";
import { tokenStatus } from "@/lib/pages";
import { matchesSearch } from "@/lib/utils";
import { Layers, Search, Users } from "lucide-react";
import { Select } from "./Select";

export type TargetMode = "MULTI" | "GROUP";
export interface TargetSelection { mode: TargetMode; channelIds: string[]; groupId: string }

export function defaultTarget(channels: Channel[], groups: ChannelGroup[]): TargetSelection {
  return { mode: "MULTI", channelIds: channels[0] ? [channels[0].id] : [], groupId: groups[0]?.id || "" };
}

/** Channel ids the selection resolves to (used for suggestions and role checks). */
export function targetChannelIds(sel: TargetSelection, channels: Channel[], groups: ChannelGroup[]): string[] {
  if (sel.mode === "GROUP") return (groups.find(g => g.id === sel.groupId)?.channels || []).map(c => c.id);
  return sel.channelIds.filter(id => channels.some(c => c.id === id));
}

/** Request fields for the selection. */
export function targetPayload(sel: TargetSelection): { channel_id?: string; channel_ids?: string[]; channel_group_id?: string } {
  if (sel.mode === "GROUP") return { channel_group_id: sel.groupId || undefined };
  return { channel_ids: sel.channelIds };
}

/**
 * Re-validates a selection against freshly loaded channels/groups. Returns the SAME object when nothing
 * changed so effects keyed on the selection do not re-run. With preselect, the first Fanpage is chosen when
 * nothing is (the composer passes false: no Fanpage means "only save to the library").
 */
export function reconcileTarget(prev: TargetSelection, channels: Channel[], groups: ChannelGroup[], preselect = true): TargetSelection {
  const groupId = groups.some(g => g.id === prev.groupId) ? prev.groupId : groups[0]?.id || "";
  let channelIds = prev.channelIds.filter(id => channels.some(c => c.id === id));
  if (preselect && prev.channelIds.length === 0 && channels.length > 0) channelIds = [channels[0].id];
  const same = groupId === prev.groupId && channelIds.length === prev.channelIds.length && channelIds.every((id, i) => id === prev.channelIds[i]);
  return same ? prev : { ...prev, groupId, channelIds };
}

export function targetIsComplete(sel: TargetSelection): boolean {
  if (sel.mode === "GROUP") return Boolean(sel.groupId);
  return sel.channelIds.length > 0;
}

export function targetLabel(sel: TargetSelection, channels: Channel[], groups: ChannelGroup[]): string {
  if (sel.mode === "GROUP") return groups.find(g => g.id === sel.groupId)?.name || "Nhóm Fanpage";
  const names = channels.filter(c => sel.channelIds.includes(c.id)).map(c => c.name);
  return names.length ? (names.length > 2 ? `${names.slice(0, 2).join(", ")} +${names.length - 2}` : names.join(", ")) : "Chọn Fanpage";
}

interface TargetPickerProps { channels: Channel[]; channelGroups: ChannelGroup[]; value: TargetSelection; onChange: (next: TargetSelection) => void; idPrefix: string }

export function TargetPicker({ channels, channelGroups, value, onChange, idPrefix }: TargetPickerProps) {
  const [search, setSearch] = useState("");
  const visible = channels.filter(c => matchesSearch(c.name, search) || c.external_id === search.trim());
  const visibleIds = visible.map(c => c.id);
  const filtering = search.trim() !== "";
  const hiddenSelected = channels.filter(c => value.channelIds.includes(c.id) && !visibleIds.includes(c.id)).length;
  // Both bulk actions apply to the pages on screen only; a selection hidden by the search is kept.
  const selectVisible = () => onChange({ ...value, channelIds: [...value.channelIds, ...visibleIds.filter(id => !value.channelIds.includes(id))] });
  const clearVisible = () => onChange({ ...value, channelIds: value.channelIds.filter(id => !visibleIds.includes(id)) });
  const modes: { id: TargetMode; label: string }[] = [{ id: "MULTI", label: "Fanpage" }, { id: "GROUP", label: `Nhóm (${channelGroups.length})` }];
  const group = channelGroups.find(g => g.id === value.groupId);
  const toggleChannel = (id: string) => {
    const ids = value.channelIds.includes(id) ? value.channelIds.filter(x => x !== id) : [...value.channelIds, id];
    onChange({ ...value, channelIds: ids });
  };
  return <div className="target-picker">
    <div className="composer-row-head"><span className="composer-label" id={`${idPrefix}-target-label`}>Đăng lên</span>
      <div className="chip-row" role="group" aria-labelledby={`${idPrefix}-target-label`}>{modes.map(mode => <button key={mode.id} type="button" className="chip" aria-pressed={value.mode === mode.id} onClick={() => onChange({ ...value, mode: mode.id })}>{mode.label}</button>)}</div>
    </div>
    {value.mode === "MULTI" && (channels.length === 0 ? <p className="dispatch-note warning">Chưa có Fanpage nào được kết nối.</p> : <>
      <div className="target-search"><Search size={15} aria-hidden="true" /><input type="search" value={search} onChange={event => setSearch(event.target.value)}
        onKeyDown={event => { if (event.key === "Enter") event.preventDefault(); }} placeholder="Tìm Fanpage theo tên hoặc số điện thoại…" aria-label="Tìm Fanpage" autoComplete="off" /></div>
      <div className="check-list" role="group" aria-label="Chọn nhiều Fanpage">
        {visible.map(c => <label key={c.id} className="check-item"><input type="checkbox" checked={value.channelIds.includes(c.id)} onChange={() => toggleChannel(c.id)} /><span>{c.name}</span><small>{c.token_status === "ACTIVE" ? "sẵn sàng" : tokenStatus(c.token_status).label.toLowerCase()}</small></label>)}
        {visible.length === 0 ? <p className="check-empty" role="status">Không tìm thấy Fanpage phù hợp.</p> :
          <div className="check-actions"><button type="button" onClick={selectVisible}>{filtering ? `Chọn ${visible.length} kết quả` : "Chọn tất cả"}</button><button type="button" onClick={clearVisible}>{filtering ? "Bỏ chọn kết quả" : "Bỏ chọn"}</button></div>}
      </div>
      {hiddenSelected > 0 && <p className="dispatch-note" role="status">Còn {hiddenSelected} Fanpage đã chọn không nằm trong kết quả tìm.</p>}
    </>)}
    {value.mode === "GROUP" && (channelGroups.length === 0 ? <p className="dispatch-note warning">Chưa có nhóm Fanpage. Tạo nhóm trong tab Đội nhóm.</p> : <>
      <label className="dispatch-field"><span className="sr-only">Nhóm Fanpage</span><Select id={`${idPrefix}-group`} value={value.groupId} onChange={groupId => onChange({ ...value, groupId })}>{channelGroups.map(g => <option key={g.id} value={g.id}>{g.name} ({g.channel_count ?? g.channels?.length ?? 0} Fanpage){g.require_approval ? " · cần duyệt" : ""}</option>)}</Select></label>
      {group && <p className="dispatch-note"><Users size={14} aria-hidden="true" />Đăng cùng lúc lên {group.channel_count ?? group.channels?.length ?? 0} Fanpage. {group.require_approval ? "Nhóm này yêu cầu phê duyệt trước khi đăng." : "Nhóm này cho phép đăng trực tiếp."}</p>}
    </>)}
    {value.mode === "MULTI" && value.channelIds.length > 1 && <p className="dispatch-note"><Layers size={14} aria-hidden="true" />Mỗi bài sẽ được tạo riêng cho {value.channelIds.length} Fanpage.</p>}
  </div>;
}
