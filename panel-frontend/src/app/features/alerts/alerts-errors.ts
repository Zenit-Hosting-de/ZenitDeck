import { Code } from '@connectrpc/connect';
import { errorCode, errorDetail, errorMessage, isNetworkError } from '../../core/api/errors';
import { TEXTE } from '../../i18n/texte';

/** An error of an AlertService call, mapped for display. */
export interface AlertsErrorView {
  /** German sentence naming cause and next step. */
  readonly message: string;
  /** Raw message of the panel (e.g. which field it rejected); empty when there is none. */
  readonly detail: string;
}

/**
 * Maps the error of an AlertService call. `InvalidArgument` and
 * `FailedPrecondition` carry the panel's reason in the detail line, because
 * it names the rejected field; `PermissionDenied` means the role is too low.
 */
export function alertsError(err: unknown): AlertsErrorView {
  const detail = errorDetail(err);
  if (isNetworkError(err)) {
    return { message: errorMessage(err), detail };
  }
  switch (errorCode(err)) {
    case Code.PermissionDenied:
      return { message: TEXTE.alarme.fehler.keineBerechtigung, detail };
    case Code.InvalidArgument:
    case Code.FailedPrecondition:
      return { message: TEXTE.alarme.fehler.ungueltig, detail };
    case Code.NotFound:
      return { message: TEXTE.alarme.fehler.nichtGefunden, detail };
    case Code.Unimplemented:
      return { message: TEXTE.alarme.fehler.nichtUnterstuetzt, detail };
    default:
      return { message: errorMessage(err), detail };
  }
}

/** Message plus detail in one line, for toasts. */
export function alertsErrorText(err: unknown): string {
  const view = alertsError(err);
  return view.detail ? `${view.message} (${view.detail})` : view.message;
}
