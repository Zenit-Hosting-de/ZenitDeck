import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import { TestBed } from '@angular/core/testing';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import {
  AlertService,
  type Alert,
  type AlertSilence,
} from '../../../gen/zenitdeck/api/v1/alerts_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { toDate } from '../../core/format';
import { TEXTE } from '../../i18n/texte';
import { ALERTS_SETTINGS, DEFAULT_ALERTS_SETTINGS } from './alerts-settings';
import { SilenceDialog, silenceEnd, type SilenceDialogData } from './silence-dialog';
import { clickButton, settle, type } from './spec-helpers';
import { testAlert, testSilence } from './testing';

const NOW = new Date('2026-12-07T12:00:00Z');

describe('silenceEnd', () => {
  it.each([
    ['preset', { duration: '3600', until: '' }, new Date('2026-12-07T13:00:00Z')],
    ['custom missing', { duration: 'custom', until: '' }, 'missing'],
    ['custom garbage', { duration: 'custom', until: 'morgen' }, 'missing'],
    ['custom past', { duration: 'custom', until: '2026-12-01T10:00' }, 'past'],
    ['custom too far', { duration: 'custom', until: '2027-06-01T10:00' }, 'tooFar'],
  ])('%s', (_name, model, expected) => {
    expect(silenceEnd(model, NOW, 30)).toEqual(expected);
  });

  it('accepts a custom time within the limit', () => {
    const end = silenceEnd({ duration: 'custom', until: '2026-12-09T10:00' }, NOW, 30);
    expect(end).toBeInstanceOf(Date);
  });
});

interface SetupOptions {
  alert?: Alert;
  response?: AlertSilence | undefined;
  error?: Error;
  commentMaxLength?: number;
}

interface CapturedSilence {
  ruleId: string;
  serverId: string;
  until: Date | undefined;
  comment: string;
}

async function setup(options: SetupOptions = {}) {
  const alert = options.alert ?? testAlert();
  const requests: CapturedSilence[] = [];
  let nextError = options.error;
  const ref = { close: vi.fn() };
  const transport = createRouterTransport((router) =>
    router.service(AlertService, {
      silenceAlerts: (req) => {
        requests.push({
          ruleId: req.ruleId,
          serverId: req.serverId,
          until: toDate(req.until),
          comment: req.comment,
        });
        if (nextError) {
          const err = nextError;
          nextError = undefined;
          throw err;
        }
        return { silence: 'response' in options ? options.response : testSilence() };
      },
    }),
  );
  TestBed.configureTestingModule({
    providers: [
      { provide: CONNECT_TRANSPORT, useValue: transport },
      { provide: DialogRef, useValue: ref },
      { provide: DIALOG_DATA, useValue: { alert } satisfies SilenceDialogData },
      {
        provide: ALERTS_SETTINGS,
        useValue: {
          ...DEFAULT_ALERTS_SETTINGS,
          commentMaxLength: options.commentMaxLength ?? DEFAULT_ALERTS_SETTINGS.commentMaxLength,
        },
      },
    ],
  });
  const fixture = TestBed.createComponent(SilenceDialog);
  await settle(fixture);
  const el = fixture.nativeElement as HTMLElement;
  const submit = async () => {
    el.querySelector('form')?.dispatchEvent(new Event('submit', { cancelable: true }));
    await settle(fixture);
  };
  return { fixture, el, ref, requests, submit };
}

const errors = (el: HTMLElement) =>
  [...el.querySelectorAll('.z-field__error')].map((e) => e.textContent?.trim());

describe('SilenceDialog', () => {
  it('defaults to ruleServer, falls back to serverId when serverName is empty, and trims comment', async () => {
    const created = testSilence({ id: 's-new' });
    const { el, ref, requests, submit } = await setup({
      alert: testAlert({ serverName: '' }),
      response: created,
    });

    expect(el.textContent).toContain('„CPU hoch“ auf srv-1');
    expect(el.querySelector('#silence-until')).toBeNull();
    type(el, '#silence-comment', '  Wartung  ');
    await submit();

    expect(requests).toHaveLength(1);
    expect(requests[0]).toMatchObject({
      ruleId: 'r-cpu',
      serverId: 'srv-1',
      comment: 'Wartung',
    });
    expect(requests[0]?.until?.getTime()).toBeGreaterThan(Date.now());
    expect(ref.close).toHaveBeenCalledWith(created);
  });

  it.each([
    ['server', '', 'srv-1'],
    ['rule', 'r-cpu', ''],
  ])('maps target %s to ruleId=%j serverId=%j', async (target, ruleId, serverId) => {
    const { el, fixture, requests, submit } = await setup();
    type(el, '#silence-target', target);
    await settle(fixture);
    await submit();

    expect(requests[0]).toMatchObject({ ruleId, serverId });
  });

  it('shows and validates custom end datetime', async () => {
    const { el, fixture, requests, ref, submit } = await setup();
    type(el, '#silence-duration', 'custom');
    await settle(fixture);
    expect(el.querySelector('#silence-until')).not.toBeNull();

    // Missing custom timestamp.
    await submit();
    expect(requests).toEqual([]);
    expect(errors(el)).toContain(TEXTE.alarme.stummDialog.bisFehlt);

    // Past timestamp.
    type(el, '#silence-until', '2020-01-01T10:00');
    await submit();
    expect(requests).toEqual([]);
    expect(errors(el)).toContain(TEXTE.alarme.stummDialog.bisVergangen);

    // Too far in the future.
    const tooFar = new Date(Date.now() + 45 * 86_400_000).toISOString().slice(0, 16);
    type(el, '#silence-until', tooFar);
    await submit();
    expect(requests).toEqual([]);
    expect(errors(el)).toContain(
      TEXTE.alarme.stummDialog.bisZuWeit(DEFAULT_ALERTS_SETTINGS.silenceMaxDays),
    );

    // Valid future timestamp.
    const valid = new Date(Date.now() + 2 * 86_400_000).toISOString().slice(0, 16);
    type(el, '#silence-until', valid);
    await submit();
    expect(requests).toHaveLength(1);
    expect(ref.close).toHaveBeenCalledTimes(1);
  });

  it('validates the maximum comment length', async () => {
    const { el, requests, submit } = await setup({ commentMaxLength: 5 });
    type(el, '#silence-comment', '123456');
    await submit();

    expect(requests).toEqual([]);
    expect(errors(el)).toContain(TEXTE.alarme.bestaetigenDialog.kommentarZuLang(5));
  });

  it('shows mapped error alert with detail and lets user retry', async () => {
    const { el, ref, requests, submit } = await setup({
      error: new ConnectError('until too far', Code.InvalidArgument),
    });

    await submit();
    expect(ref.close).not.toHaveBeenCalled();
    const banner = el.querySelector('z-alert');
    expect(banner?.textContent).toContain(TEXTE.alarme.fehler.ungueltig);
    expect(banner?.textContent).toContain('until too far');

    await submit();
    expect(requests).toHaveLength(2);
    expect(ref.close).toHaveBeenCalledTimes(1);
  });

  it('closes with undefined when the API returns no silence (current behavior)', async () => {
    const { el, ref, submit } = await setup({ response: undefined });
    await submit();
    expect(el.querySelector('z-alert')).toBeNull();
    expect(ref.close).toHaveBeenCalledWith(undefined);
  });

  it('closes without result on cancel', async () => {
    const { el, ref } = await setup();
    clickButton(el, TEXTE.alarme.stummDialog.abbrechen);
    expect(ref.close).toHaveBeenCalledWith();
  });
});

