import { Code, ConnectError } from '@connectrpc/connect';
import { apiError, apiErrorText } from './api-errors';
import { TEXTE } from '../../i18n/texte';

const F = TEXTE.rollouts.fehler;

describe('apiError', () => {
  it.each([
    {
      name: 'Unavailable',
      err: new ConnectError('panel down', Code.Unavailable),
      kind: 'offline',
      message: F.offline,
      detail: 'panel down',
    },
    {
      name: 'PermissionDenied without fresh MFA marker',
      err: new ConnectError('role required', Code.PermissionDenied),
      kind: 'forbidden',
      message: F.keineBerechtigung,
      detail: 'role required',
    },
    {
      name: 'PermissionDenied with fresh second factor required marker',
      err: new ConnectError('Fresh Second Factor Required: verify TOTP', Code.PermissionDenied),
      kind: 'freshMfa',
      message: F.zweiterFaktor,
      detail: 'Fresh Second Factor Required: verify TOTP',
    },
    {
      name: 'PermissionDenied with rollout fresh MFA marker',
      err: new ConnectError(
        'rollouts that may reboot servers require a fresh second factor',
        Code.PermissionDenied,
      ),
      kind: 'freshMfa',
      message: F.zweiterFaktor,
      detail: 'rollouts that may reboot servers require a fresh second factor',
    },
    {
      name: 'InvalidArgument',
      err: new ConnectError('bad batch size', Code.InvalidArgument),
      kind: 'invalid',
      message: F.ungueltig,
      detail: 'bad batch size',
    },
    {
      name: 'Aborted',
      err: new ConnectError('concurrent update', Code.Aborted),
      kind: 'conflict',
      message: F.konflikt,
      detail: 'concurrent update',
    },
    {
      name: 'FailedPrecondition with confirm_name marker',
      err: new ConnectError('confirm_name does not match', Code.FailedPrecondition),
      kind: 'confirmName',
      message: F.nameFalsch,
      detail: 'confirm_name does not match',
    },
    {
      name: 'FailedPrecondition with version marker (case-insensitive)',
      err: new ConnectError('expected VERSION mismatch', Code.FailedPrecondition),
      kind: 'conflict',
      message: F.konflikt,
      detail: 'expected VERSION mismatch',
    },
    {
      name: 'FailedPrecondition without special marker',
      err: new ConnectError('rollout already finished', Code.FailedPrecondition),
      kind: 'precondition',
      message: F.vorbedingung,
      detail: 'rollout already finished',
    },
    {
      name: 'AlreadyExists',
      err: new ConnectError('duplicate name', Code.AlreadyExists),
      kind: 'exists',
      message: F.existiert,
      detail: 'duplicate name',
    },
    {
      name: 'NotFound',
      err: new ConnectError('rollout missing', Code.NotFound),
      kind: 'notFound',
      message: F.nichtGefunden,
      detail: 'rollout missing',
    },
    {
      name: 'Unimplemented',
      err: new ConnectError('watch unsupported', Code.Unimplemented),
      kind: 'unsupported',
      message: F.nichtUnterstuetzt,
      detail: 'watch unsupported',
    },
    {
      name: 'Unauthenticated',
      err: new ConnectError('session expired', Code.Unauthenticated),
      kind: 'unauthenticated',
      message: TEXTE.app.sitzungAbgelaufen,
      detail: 'session expired',
    },
    {
      name: 'Internal falls back to other',
      err: new ConnectError('boom', Code.Internal),
      kind: 'other',
      message: TEXTE.fehler.allgemein,
      detail: 'boom',
    },
    {
      name: 'plain Error falls back to other',
      err: new Error('unexpected'),
      kind: 'other',
      message: TEXTE.fehler.allgemein,
      detail: 'unexpected',
    },
  ])('$name', ({ err, kind, message, detail }) => {
    expect(apiError(err)).toEqual({ kind, message, detail });
  });

  it('maps fetch TypeError and wrapped TypeError causes as network errors', () => {
    const raw = new TypeError('Failed to fetch');
    expect(apiError(raw)).toEqual({
      kind: 'other',
      message: TEXTE.fehler.netzwerk,
      detail: '',
    });

    const wrapped = new ConnectError('transport failed', Code.Unavailable, undefined, undefined, raw);
    expect(apiError(wrapped)).toEqual({
      kind: 'other',
      message: TEXTE.fehler.netzwerk,
      detail: '',
    });
  });
});

describe('apiErrorText', () => {
  it('appends the raw detail when present', () => {
    expect(apiErrorText(new ConnectError('missing id', Code.NotFound))).toBe(
      `${F.nichtGefunden} (missing id)`,
    );
  });

  it('returns only the German message when there is no detail', () => {
    expect(apiErrorText(new ConnectError('', Code.Unavailable))).toBe(F.offline);
    expect(apiErrorText(new TypeError('Failed to fetch'))).toBe(TEXTE.fehler.netzwerk);
  });
});
