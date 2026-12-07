import { Code } from '@connectrpc/connect';
import {
  errorCode,
  errorDetail,
  errorMessage,
  isFreshMfaRequired,
  isNetworkError,
} from '../../core/api/errors';
import { StepUpCanceledError } from '../../shared/step-up/step-up';
import { TEXTE } from '../../i18n/texte';

/** Why a ProvisioningService call failed, as far as the UI distinguishes it. */
export type ProvisioningErrorKind =
  | 'offline'
  | 'forbidden'
  | 'freshMfa'
  | 'canceled'
  | 'invalid'
  | 'expired'
  | 'confirmName'
  | 'precondition'
  | 'conflict'
  | 'notFound'
  | 'unsupported'
  | 'unauthenticated'
  | 'other';

/** An error of a ProvisioningService call, mapped for display. */
export interface ProvisioningErrorView {
  readonly kind: ProvisioningErrorKind;
  /** German sentence naming cause and next step. */
  readonly message: string;
  /** Raw message of the panel, for a detail line; empty when there is none. */
  readonly detail: string;
}

/** Maps the error of a ProvisioningService call for display. */
export function provisioningError(err: unknown): ProvisioningErrorView {
  const F = TEXTE.k8sProvisioning.fehler;
  if (err instanceof StepUpCanceledError) {
    return { kind: 'canceled', message: F.zweiterFaktorAbgebrochen, detail: '' };
  }
  const detail = errorDetail(err);
  if (isNetworkError(err)) {
    return { kind: 'other', message: errorMessage(err), detail };
  }
  const lower = detail.toLowerCase();
  switch (errorCode(err)) {
    case Code.Unavailable:
      return { kind: 'offline', message: F.offline, detail };
    case Code.PermissionDenied:
      return isFreshMfaRequired(err)
        ? { kind: 'freshMfa', message: F.zweiterFaktor, detail }
        : { kind: 'forbidden', message: F.keineBerechtigung, detail };
    case Code.InvalidArgument:
      return { kind: 'invalid', message: F.ungueltig, detail };
    case Code.FailedPrecondition:
      if (lower.includes('expired')) {
        return { kind: 'expired', message: F.abgelaufen, detail };
      }
      if (lower.includes('confirm_name')) {
        return { kind: 'confirmName', message: F.nameFalsch, detail };
      }
      return { kind: 'precondition', message: F.vorbedingung, detail };
    case Code.AlreadyExists:
    case Code.Aborted:
      return { kind: 'conflict', message: F.konflikt, detail };
    case Code.NotFound:
      return { kind: 'notFound', message: F.nichtGefunden, detail };
    case Code.Unimplemented:
      return { kind: 'unsupported', message: F.nichtUnterstuetzt, detail };
    case Code.Unauthenticated:
      return { kind: 'unauthenticated', message: errorMessage(err), detail };
    default:
      return { kind: 'other', message: errorMessage(err), detail };
  }
}
