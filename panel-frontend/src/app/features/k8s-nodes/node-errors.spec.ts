import { Code, ConnectError } from '@connectrpc/connect';
import { TEXTE } from '../../i18n/texte';
import { nodeError, nodeErrorText } from './node-errors';

const F = TEXTE.k8sNodes.fehler;

describe('nodeError', () => {
  it.each([
    ['Unavailable', Code.Unavailable, 'cluster down', F.offline],
    ['PermissionDenied', Code.PermissionDenied, 'forbidden', F.keineBerechtigung],
    [
      'PermissionDenied (fresh second factor required)',
      Code.PermissionDenied,
      'fresh second factor required: drain node',
      F.zweiterFaktor,
    ],
    [
      'PermissionDenied (require a fresh second factor, mixed case)',
      Code.PermissionDenied,
      'Action may REQUIRE A FRESH SECOND FACTOR',
      F.zweiterFaktor,
    ],
    ['InvalidArgument', Code.InvalidArgument, 'bad label', F.ungueltig],
    ['NotFound', Code.NotFound, 'node not found', F.nichtGefunden],
    ['Aborted', Code.Aborted, 'resource version conflict', F.konflikt],
    [
      'FailedPrecondition (readonly)',
      Code.FailedPrecondition,
      'cluster is readonly',
      F.nurLesen,
    ],
    [
      'FailedPrecondition (READONLY uppercase)',
      Code.FailedPrecondition,
      'agent mode READONLY',
      F.nurLesen,
    ],
    [
      'FailedPrecondition (other)',
      Code.FailedPrecondition,
      'drain already running',
      F.ungueltig,
    ],
    ['Unauthenticated', Code.Unauthenticated, 'not authenticated', TEXTE.app.sitzungAbgelaufen],
    ['Internal', Code.Internal, 'boom', F.sonstiges],
    ['DeadlineExceeded', Code.DeadlineExceeded, 'timeout', F.sonstiges],
    ['ResourceExhausted', Code.ResourceExhausted, 'rate limited', F.sonstiges],
  ])('maps %s', (_label, code, rawMessage, expectedMessage) => {
    expect(nodeError(new ConnectError(rawMessage, code))).toEqual({
      message: expectedMessage,
      detail: rawMessage,
    });
  });

  it('maps a bare TypeError as a network error with empty detail', () => {
    expect(nodeError(new TypeError('Failed to fetch'))).toEqual({
      message: TEXTE.fehler.netzwerk,
      detail: '',
    });
  });

  it('maps a ConnectError caused by TypeError as a network error with empty detail', () => {
    const err = new ConnectError('network', Code.Unavailable, undefined, undefined, new TypeError('offline'));
    expect(nodeError(err)).toEqual({
      message: TEXTE.fehler.netzwerk,
      detail: '',
    });
  });

  it('maps non-Connect errors to the generic fallback', () => {
    expect(nodeError(new Error('unexpected failure'))).toEqual({
      message: F.sonstiges,
      detail: 'unexpected failure',
    });
  });
});

describe('nodeErrorText', () => {
  it('appends the raw detail in parentheses when present', () => {
    expect(nodeErrorText(new ConnectError('node missing', Code.NotFound))).toBe(
      `${F.nichtGefunden} (node missing)`,
    );
  });

  it('returns only the message when there is no detail', () => {
    expect(nodeErrorText(new TypeError('Failed to fetch'))).toBe(TEXTE.fehler.netzwerk);
    expect(nodeErrorText(new ConnectError('', Code.Unavailable))).toBe(F.offline);
  });
});
