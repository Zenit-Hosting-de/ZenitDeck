import { Code, ConnectError } from '@connectrpc/connect';
import { StepUpCanceledError } from '../../shared/step-up/step-up';
import { firewallError, type FirewallErrorKind } from './firewall-errors';
import { TEXTE } from '../../i18n/texte';

const F = TEXTE.firewall.fehler;

describe('firewallError', () => {
  it('maps StepUpCanceledError to canceled without raw detail', () => {
    expect(firewallError(new StepUpCanceledError())).toEqual({
      kind: 'canceled',
      message: F.abgebrochen,
      detail: '',
    });
  });

  it('maps network errors to other with network message and empty detail', () => {
    expect(firewallError(new TypeError('Failed to fetch'))).toEqual({
      kind: 'other',
      message: TEXTE.fehler.netzwerk,
      detail: '',
    });
    const wrapped = new ConnectError('fetch failed', Code.Unavailable, undefined, undefined, new TypeError('offline'));
    expect(firewallError(wrapped)).toEqual({
      kind: 'other',
      message: TEXTE.fehler.netzwerk,
      detail: '',
    });
  });

  it.each<{
    label: string;
    err: unknown;
    kind: FirewallErrorKind;
    message: string;
    detail: string;
  }>([
    {
      label: 'Unavailable',
      err: new ConnectError('down', Code.Unavailable),
      kind: 'offline',
      message: F.offline,
      detail: 'down',
    },
    {
      label: 'PermissionDenied (forbidden)',
      err: new ConnectError('denied', Code.PermissionDenied),
      kind: 'forbidden',
      message: F.keineBerechtigung,
      detail: 'denied',
    },
    {
      label: 'PermissionDenied (fresh second factor required)',
      err: new ConnectError('fresh second factor required: firewall apply', Code.PermissionDenied),
      kind: 'freshMfa',
      message: F.zweiterFaktor,
      detail: 'fresh second factor required: firewall apply',
    },
    {
      label: 'PermissionDenied (require a fresh second factor)',
      err: new ConnectError(
        'operations that lock out require a fresh second factor',
        Code.PermissionDenied,
      ),
      kind: 'freshMfa',
      message: F.zweiterFaktor,
      detail: 'operations that lock out require a fresh second factor',
    },
    {
      label: 'InvalidArgument',
      err: new ConnectError('bad port', Code.InvalidArgument),
      kind: 'invalid',
      message: F.ungueltig,
      detail: 'bad port',
    },
    {
      label: 'FailedPrecondition warnings takes precedence over confirm_name',
      err: new ConnectError(
        'force, confirm_name and a fresh second factor are required',
        Code.FailedPrecondition,
      ),
      kind: 'warnings',
      message: F.warnungen,
      detail: 'force, confirm_name and a fresh second factor are required',
    },
    {
      label: 'FailedPrecondition confirm_name',
      err: new ConnectError('confirm_name does not match server name', Code.FailedPrecondition),
      kind: 'confirmName',
      message: F.nameFalsch,
      detail: 'confirm_name does not match server name',
    },
    {
      label: 'FailedPrecondition not connected (case-insensitive)',
      err: new ConnectError('Agent is NOT CONNECTED', Code.FailedPrecondition),
      kind: 'notConnected',
      message: F.nichtVerbunden,
      detail: 'Agent is NOT CONNECTED',
    },
    {
      label: 'FailedPrecondition in progress',
      err: new ConnectError('another apply is in progress', Code.FailedPrecondition),
      kind: 'inProgress',
      message: F.laeuft,
      detail: 'another apply is in progress',
    },
    {
      label: 'FailedPrecondition stale plan',
      err: new ConnectError('current state differs from the planned state', Code.FailedPrecondition),
      kind: 'stale',
      message: F.veraltet,
      detail: 'current state differs from the planned state',
    },
    {
      label: 'FailedPrecondition unmatched',
      err: new ConnectError('unexpected state', Code.FailedPrecondition),
      kind: 'precondition',
      message: F.vorbedingung,
      detail: 'unexpected state',
    },
    {
      label: 'AlreadyExists',
      err: new ConnectError('duplicate template', Code.AlreadyExists),
      kind: 'exists',
      message: F.existiert,
      detail: 'duplicate template',
    },
    {
      label: 'ResourceExhausted',
      err: new ConnectError('limit reached', Code.ResourceExhausted),
      kind: 'exhausted',
      message: F.zuViele,
      detail: 'limit reached',
    },
    {
      label: 'NotFound',
      err: new ConnectError('missing', Code.NotFound),
      kind: 'notFound',
      message: F.nichtGefunden,
      detail: 'missing',
    },
    {
      label: 'Unimplemented',
      err: new ConnectError('unsupported', Code.Unimplemented),
      kind: 'unsupported',
      message: F.nichtUnterstuetzt,
      detail: 'unsupported',
    },
    {
      label: 'Unauthenticated',
      err: new ConnectError('session expired', Code.Unauthenticated),
      kind: 'unauthenticated',
      message: TEXTE.app.sitzungAbgelaufen,
      detail: 'session expired',
    },
    {
      label: 'Internal fallback',
      err: new ConnectError('boom', Code.Internal),
      kind: 'other',
      message: TEXTE.fehler.allgemein,
      detail: 'boom',
    },
    {
      label: 'Non-ConnectError fallback',
      err: new Error('unexpected'),
      kind: 'other',
      message: TEXTE.fehler.allgemein,
      detail: 'unexpected',
    },
  ])('maps $label', ({ err, kind, message, detail }) => {
    expect(firewallError(err)).toEqual({ kind, message, detail });
  });
});
