export function formatDate(dateStr?: string): string {
  if (!dateStr) return "-";
  try {
    const d = new Date(dateStr);
    if (isNaN(d.getTime())) return "-";
    return new Intl.DateTimeFormat("vi-VN", {
      dateStyle: "short",
      timeStyle: "medium",
    }).format(d);
  } catch {
    return dateStr;
  }
}

/** Whether an address ends like a picture. */
export const isImageUrl = (url: string): boolean => /\.(jpe?g|png|webp|gif)(\?|$)/i.test(url);

/** Lower-case text without Vietnamese diacritics, so "luu do" finds "Lựu Đỏ". */
export function foldText(text: string): string {
  return text.normalize("NFD").replace(/[\u0300-\u036f]/g, "").replace(/[đĐ]/g, "d").toLowerCase();
}

/**
 * True when every word of the query occurs in the text, ignoring case and diacritics. A query made only of
 * digits and separators is compared as a phone number: "0921 862" finds "0921.862.826".
 */
export function matchesSearch(text: string, query: string): boolean {
  const q = foldText(query).trim();
  if (!q) return true;
  if (/^[\d\s.,-]+$/.test(q) && /\d/.test(q)) return text.replace(/[\s.,-]/g, "").includes(q.replace(/\D/g, ""));
  const folded = foldText(text);
  return q.split(/\s+/).every(word => folded.includes(word));
}
