import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import { TestBed } from '@angular/core/testing';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import { AlertService, type Alert } from '../../../gen/zenitdeck/api/v1/alerts_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { TEXTE } from '../../i18n/texte';
import { AckDialog, type AckDialogData } from './ack-dialog';
import { ALERTS_SETTINGS, DEFAULT_ALERTS_SETTINGS } from './alerts-settings';
import { clickButton, settle, type } from './spec-helpers';
import { at, testAlert } from './testing';

interface SetupOptions {
  alert?: Alert;
  response?: Alert | undefined;
  error?: Error;
  commentMaxLength?: number;
}

async function setup(options: SetupOptions = {}) {
  const alert = options.alert ?? testAlert();
  const requests: { alertId: string; comment: string }[] = [];
  let nextError = options.error;
  const ref = { close: vi.fn() };
  const transport = createRouterTransport((router) =>
    router.service(AlertService, {
      acknowledgeAlert: (req) => {
        requests.push({ alertId: req.alertId, comment: req.comment });
        if (nextError) {
          const err = nextError;
          nextError = undefined;
          throw err;
        }
        return {
          alert: 'response' in options ? options.response : { ...alert, acknowledgedBy: 'ada' },
        };
      },
    }),
  );
  TestBed.configureTestingModule({
    providers: [
      { provide: CONNECT_TRANSPORT, useValue: transport },
      { provide: DialogRef, useValue: ref },
      { provide: DIALOG_DATA, useValue: { alert } satisfies AckDialogData },
      {
        provide: ALERTS_SETTINGS,
        useValue: {
          ...DEFAULT_ALERTS_SETTINGS,
          commentMaxLength: options.commentMaxLength ?? DEFAULT_ALERTS_SETTINGS.commentMaxLength,
        },
      },
    ],
  });
  const fixture = TestBed.createComponent(AckDialog);
  await settle(fixture);
  const el = fixture.nativeElement as HTMLElement;
  const submit = async () => {
    el.querySelector('form')?.dispatchEvent(new Event('submit', { cancelable: true }));
    await settle(fixture);
  };
  return { fixture, el, ref, requests, submit, alert };
}

describe('AckDialog', () => {
  it('submits a trimmed comment and closes with the updated alert', async () => {
    const updated = testAlert({ acknowledgedBy: 'ada', acknowledgedAt: at(0) });
    const { el, ref, requests, submit } = await setup({ response: updated });

    expect(el.textContent).toContain(TEXTE.alarme.bestaetigenDialog.titel('CPU hoch'));
    type(el, '#ack-comment', '  ich schaue mir das an  ');
    await submit();

    expect(requests).toEqual([{ alertId: 'a1', comment: 'ich schaue mir das an' }]);
    expect(ref.close).toHaveBeenCalledWith(updated);
  });

  it('falls back to the original alert when the API returns no alert', async () => {
    const { ref, submit, alert } = await setup({ response: undefined });
    await submit();
    expect(ref.close).toHaveBeenCalledWith(alert);
  });

  it('validates the maximum comment length before calling the API', async () => {
    const { el, requests, ref, submit } = await setup({ commentMaxLength: 10 });
    type(el, '#ack-comment', '12345678901');
    await submit();

    expect(requests).toEqual([]);
    expect(ref.close).not.toHaveBeenCalled();
    expect(el.querySelector('.z-field__error')?.textContent?.trim()).toBe(
      TEXTE.alarme.bestaetigenDialog.kommentarZuLang(10),
    );
  });

  it('shows a mapped error alert with detail and allows retrying', async () => {
    const { el, ref, requests, submit } = await setup({
      error: new ConnectError('readonly user', Code.PermissionDenied),
    });

    await submit();
    expect(ref.close).not.toHaveBeenCalled();
    const banner = el.querySelector('z-alert');
    expect(banner?.textContent).toContain(TEXTE.alarme.fehler.keineBerechtigung);
    expect(banner?.textContent).toContain('readonly user');

    await submit();
    expect(requests).toHaveLength(2);
    expect(ref.close).toHaveBeenCalledTimes(1);
  });

  it('closes without result on cancel', async () => {
    const { el, ref } = await setup();
    clickButton(el, TEXTE.alarme.bestaetigenDialog.abbrechen);
    expect(ref.close).toHaveBeenCalledWith();
  });
});
