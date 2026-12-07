/**
 * Returns `target` if it is a safe in-app path, otherwise `fallback`. Only
 * absolute paths of this application are accepted, so a crafted
 * `?redirect=` cannot send the user to another origin after login.
 */
export function safeRedirect(target: string | null | undefined, fallback = '/servers'): string {
  if (!target || !target.startsWith('/') || target.startsWith('//') || target.startsWith('/\\')) {
    return fallback;
  }
  if (target === '/login' || target.startsWith('/login?') || target.startsWith('/login/')) {
    return fallback;
  }
  return target;
}
