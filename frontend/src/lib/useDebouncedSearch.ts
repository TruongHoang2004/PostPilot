import { useEffect, useState } from "react";

/** Long enough to cover the pauses between keys when typing Vietnamese with Telex/VNI. */
const SEARCH_DELAY_MS = 500;

/**
 * The search text to send to the server: trimmed, and only once typing has paused. Clearing the box applies at once.
 * Every search box that calls the API must use this; boxes that filter loaded data do not need it.
 */
export function useDebouncedSearch(text: string): string {
  const query = text.trim();
  const [settled, setSettled] = useState(query);
  useEffect(() => {
    const timer = setTimeout(() => setSettled(query), query ? SEARCH_DELAY_MS : 0);
    return () => clearTimeout(timer);
  }, [query]);
  return settled;
}
