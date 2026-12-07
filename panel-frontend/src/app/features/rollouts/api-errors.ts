import { Code } from '@connectrpc/connect';
import {
  errorCode,
  errorDetail,
  errorMessage,
  isFreshMfaRequired,
  isNetworkError,
} from '../../core/api/errors';
import { TEXTE } from '../../i18n/texte';

/**
 * Why a call of RolloutService, LogicalClusterService or MaintenanceService
 * failed, as far as the UI distinguishes it.
 */
export type ApiErrorKind =
  | 'offline'
  | 'forbidden'
  | 'freshMfa'
  | 'invalid'
  | 'precondition'
  | 'confirmName'
  | 'notFound'
  | 'conflict'
  | 'exists'
  | 'unsupported'
  | 'unauthenticated'
  | 'other';

/** An API error, mapped for display. */
export interface ApiErrorView {
  readonly kind: ApiErrorKind;
  /** German sentence naming cause and next step. */
  readonly message: string;
  /** Raw message of the panel, for a detail line; empty when there is none. */
  readonly detail: string;
}

/** Panel message when confirm_name does not match. */
const CONFIRM_NAME_MARKER = 'confirm_name';
/** Panel message of a failed optimistic concurrency check (expected_version). */
const VERSION_MARKER = 'version';

/** Maps the error of a cluster, rollout or maintenance call for display. */
export function apiError(err: unknown): ApiErrorView {
  const detail = errorDetail(err);
  if (isNetworkError(err)) {
    return { kind: 'other', message: errorMessage(err), detail };
  }
  const F = TEXTE.rollouts.fehler;
  switch (errorCode(err)) {
    case Code.Unavailable:
      return { kind: 'offline', message: F.offline, detail };
    case Code.PermissionDenied:
      return isFreshMfaRequired(err)
        ? { kind: 'freshMfa', message: F.zweiterFaktor, detail }
        : { kind: 'forbidden', message: F.keineBerechtigung, detail };
    case Code.InvalidArgument:
      return { kind: 'invalid', message: F.ungueltig, detail };
    case Code.Aborted:
      return { kind: 'conflict', message: F.konflikt, detail };
    case Code.FailedPrecondition:
      if (detail.includes(CONFIRM_NAME_MARKER)) {
        return { kind: 'confirmName', message: F.nameFalsch, detail };
      }
      if (detail.toLowerCase().includes(VERSION_MARKER)) {
        return { kind: 'conflict', message: F.konflikt, detail };
      }
      return { kind: 'precondition', message: F.vorbedingung, detail };
    case Code.AlreadyExists:
      return { kind: 'exists', message: F.existiert, detail };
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

/** The German sentence plus the panel's detail, for a toast. */
export function apiErrorText(err: unknown): string {
  const view = apiError(err);
  return view.detail ? `${view.message} (${view.detail})` : view.message;
}
