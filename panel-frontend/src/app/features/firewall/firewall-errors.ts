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

/** Why a FirewallService call failed, as far as the UI distinguishes it. */
export type FirewallErrorKind =
  | 'offline'
  | 'forbidden'
  | 'freshMfa'
  | 'canceled'
  | 'invalid'
  | 'notConnected'
  | 'inProgress'
  | 'stale'
  | 'confirmName'
  | 'warnings'
  | 'precondition'
  | 'exists'
  | 'exhausted'
  | 'notFound'
  | 'unsupported'
  | 'unauthenticated'
  | 'other';

/** An error of a FirewallService call, mapped for display. */
export interface FirewallErrorView {
  readonly kind: FirewallErrorKind;
  /** German sentence naming cause and next step. */
  readonly message: string;
  /** Raw message of the panel, for a detail line; empty when there is none. */
  readonly detail: string;
}

/**
 * Markers in the FailedPrecondition messages of panel/internal/firewallapi.
 * Checked in this order, the first match wins.
 */
const PRECONDITIONS: readonly (readonly [string, FirewallErrorKind])[] = [
  ['confirm_name', 'confirmName'],
  ['not connected', 'notConnected'],
  ['in progress', 'inProgress'],
  ['differs from the planned state', 'stale'],
];

const MESSAGE: Record<FirewallErrorKind, string> = {
  offline: TEXTE.firewall.fehler.offline,
  forbidden: TEXTE.firewall.fehler.keineBerechtigung,
  freshMfa: TEXTE.firewall.fehler.zweiterFaktor,
  canceled: TEXTE.firewall.fehler.abgebrochen,
  invalid: TEXTE.firewall.fehler.ungueltig,
  notConnected: TEXTE.firewall.fehler.nichtVerbunden,
  inProgress: TEXTE.firewall.fehler.laeuft,
  stale: TEXTE.firewall.fehler.veraltet,
  confirmName: TEXTE.firewall.fehler.nameFalsch,
  warnings: TEXTE.firewall.fehler.warnungen,
  precondition: TEXTE.firewall.fehler.vorbedingung,
  exists: TEXTE.firewall.fehler.existiert,
  exhausted: TEXTE.firewall.fehler.zuViele,
  notFound: TEXTE.firewall.fehler.nichtGefunden,
  unsupported: TEXTE.firewall.fehler.nichtUnterstuetzt,
  unauthenticated: '',
  other: '',
};

function view(kind: FirewallErrorKind, detail: string, fallback = ''): FirewallErrorView {
  return { kind, message: MESSAGE[kind] || fallback, detail };
}

/** Kind of a FailedPrecondition answer, from the panel's message. */
function preconditionKind(detail: string): FirewallErrorKind {
  const lower = detail.toLowerCase();
  // "force, confirm_name and a fresh second factor are required" mentions
  // confirm_name too, so the warnings marker has to be checked first.
  if (lower.includes('force, confirm_name')) {
    return 'warnings';
  }
  for (const [marker, kind] of PRECONDITIONS) {
    if (lower.includes(marker)) {
      return kind;
    }
  }
  return 'precondition';
}

/** Maps the error of a FirewallService call (or a canceled step-up) for display. */
export function firewallError(err: unknown): FirewallErrorView {
  if (err instanceof StepUpCanceledError) {
    return view('canceled', '');
  }
  const detail = errorDetail(err);
  if (isNetworkError(err)) {
    return view('other', detail, errorMessage(err));
  }
  switch (errorCode(err)) {
    case Code.Unavailable:
      return view('offline', detail);
    case Code.PermissionDenied:
      return view(isFreshMfaRequired(err) ? 'freshMfa' : 'forbidden', detail);
    case Code.InvalidArgument:
      return view('invalid', detail);
    case Code.FailedPrecondition:
      return view(preconditionKind(detail), detail);
    case Code.AlreadyExists:
      return view('exists', detail);
    case Code.ResourceExhausted:
      return view('exhausted', detail);
    case Code.NotFound:
      return view('notFound', detail);
    case Code.Unimplemented:
      return view('unsupported', detail);
    case Code.Unauthenticated:
      return view('unauthenticated', detail, errorMessage(err));
    default:
      return view('other', detail, errorMessage(err));
  }
}
