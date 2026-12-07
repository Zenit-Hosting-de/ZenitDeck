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
