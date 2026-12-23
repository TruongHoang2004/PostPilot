/** Address of one post in the studio. The workspace is part of it, so the link opens for any member. */
export const postPath = (postId: string, orgId: string) => `/?${new URLSearchParams({ org: orgId, post: postId })}`;

/** Value of a query parameter of the current address, or null. */
export const urlParam = (name: string): string | null =>
  typeof window === "undefined" ? null : new URLSearchParams(window.location.search).get(name);

const RETURN_KEY = "postpilot_return_to";
/** Facebook sign-in leaves the site and always comes back to "/": keep the address that was asked for. */
export const rememberAddress = () => { if (window.location.search) sessionStorage.setItem(RETURN_KEY, window.location.search); };
export const takeRememberedAddress = (): string => {
  const search = sessionStorage.getItem(RETURN_KEY) || "";
  sessionStorage.removeItem(RETURN_KEY);
  return search;
};
