import { Code } from '@connectrpc/connect';
import { errorCode, errorDetail, errorMessage, isNetworkError } from '../../core/api/errors';
import { TEXTE } from '../../i18n/texte';

/** An error of a backup call, mapped for display. */
export interface BackupsErrorView {
  /** German sentence naming cause and next step. */
  readonly message: string;
  /** Raw message of the panel, for a detail line; empty when there is none. */
  readonly detail: string;
}

/**
 * Maps the error of a BackupService/VeleroService call: `Unavailable` =
 * agent offline, `FailedPrecondition` = rejected (busy, in use, Velero
 * missing, wrong confirmation), `Aborted`/`AlreadyExists` = conflict.
 */
export function backupsError(err: unknown): BackupsErrorView {
  const detail = errorDetail(err);
  const F = TEXTE.backups.fehler;
  if (isNetworkError(err)) {
    return { message: errorMessage(err), detail };
  }
  switch (errorCode(err)) {
    case Code.Unavailable:
      return { message: F.offline, detail };
    case Code.FailedPrecondition:
      return { message: F.abgelehnt, detail };
    case Code.PermissionDenied:
      return { message: F.keineBerechtigung, detail };
    case Code.InvalidArgument:
      return { message: F.ungueltig, detail };
    case Code.NotFound:
      return { message: F.nichtGefunden, detail };
    case Code.Aborted:
    case Code.AlreadyExists:
      return { message: F.konflikt, detail };
    case Code.DeadlineExceeded:
      return { message: F.zeitueberschreitung, detail };
  }
  return { message: F.sonstiges, detail: detail || errorMessage(err) };
}
