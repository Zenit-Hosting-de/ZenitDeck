import { Code, ConnectError } from '@connectrpc/connect';
import { TEXTE } from '../../i18n/texte';

/** True if `err` is a Connect error with the code `Unauthenticated`. */
export function isUnauthenticated(err: unknown): boolean {
  return ConnectError.from(err).code === Code.Unauthenticated;
}

/** Returns the Connect code of any thrown value. */
export function errorCode(err: unknown): Code {
  return ConnectError.from(err).code;
}

const MESSAGES: Partial<Record<Code, string>> = {
  [Code.Unavailable]: TEXTE.fehler.nichtVerfuegbar,
  [Code.PermissionDenied]: TEXTE.fehler.keineBerechtigung,
  [Code.NotFound]: TEXTE.fehler.nichtGefunden,
  [Code.InvalidArgument]: TEXTE.fehler.ungueltig,
  [Code.FailedPrecondition]: TEXTE.fehler.ungueltig,
  [Code.DeadlineExceeded]: TEXTE.fehler.zeitueberschreitung,
  [Code.ResourceExhausted]: TEXTE.fehler.zuVieleAnfragen,
  [Code.Unauthenticated]: TEXTE.app.sitzungAbgelaufen,
};

/**
 * Turns any error of an API call into a German sentence that names cause and
 * next step. A rejected `fetch` (a `TypeError`, possibly wrapped by connect-web)
 * maps to the network text.
 */
export function errorMessage(err: unknown): string {
  if (isNetworkError(err)) {
    return TEXTE.fehler.netzwerk;
  }
  return MESSAGES[ConnectError.from(err).code] ?? TEXTE.fehler.allgemein;
}

/** True if the request never reached the panel (fetch rejected). */
export function isNetworkError(err: unknown): boolean {
  if (err instanceof TypeError) {
    return true;
  }
  return err instanceof ConnectError && err.cause instanceof TypeError;
}

/**
 * The raw message the panel attached to an error, for a detail line under the
 * German sentence. Empty when there is none.
 */
export function errorDetail(err: unknown): string {
  if (isNetworkError(err)) {
    return '';
  }
  return ConnectError.from(err).rawMessage;
}

/**
 * Panel messages that ask for a fresh second factor (SECURITY 4.5/4.6): most
 * services answer "fresh second factor required: …", RolloutService answers
 * "rollouts that may reboot servers require a fresh second factor".
 */
const FRESH_MFA_MARKERS = ['fresh second factor required', 'require a fresh second factor'];

/**
 * True if the panel refused a call because the second factor of the session
 * is older than `auth.fresh_mfa_window` (`PermissionDenied` "fresh second
 * factor required"). Verifying the TOTP code again (AuthService.VerifyTotp on
 * the full session) and repeating the call resolves it.
 */
export function isFreshMfaRequired(err: unknown): boolean {
  return (
    !isNetworkError(err) &&
    errorCode(err) === Code.PermissionDenied &&
    FRESH_MFA_MARKERS.some((marker) => errorDetail(err).toLowerCase().includes(marker))
  );
}

/**
 * Panel messages indicating a missing, expired, or unverified session rather
 * than wrong credentials or a wrong TOTP code (`auth.ErrUnauthenticated`,
 * `auth.ErrMFARequired`).
 */
const SESSION_EXPIRED_MARKERS = ['not authenticated', 'second factor required', 'session expired'];

/**
 * True if an `Unauthenticated` error means the session itself is gone or
 * expired rather than that the user entered wrong credentials or a wrong TOTP
 * code (`auth.ErrInvalidCredentials`).
 */
export function isSessionExpired(err: unknown): boolean {
  if (isNetworkError(err) || errorCode(err) !== Code.Unauthenticated) {
    return false;
  }
  const detail = errorDetail(err).toLowerCase();
  return detail === '' || SESSION_EXPIRED_MARKERS.some((marker) => detail.includes(marker));
}
