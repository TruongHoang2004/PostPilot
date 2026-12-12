// Facebook sign-in/link is hidden until the Meta app can request the `email` permission.
// Enable with NEXT_PUBLIC_FACEBOOK_SIGNIN=true at build time (NEXT_PUBLIC_* is inlined by Next.js).
export const FACEBOOK_SIGNIN_ENABLED = process.env.NEXT_PUBLIC_FACEBOOK_SIGNIN === "true";
