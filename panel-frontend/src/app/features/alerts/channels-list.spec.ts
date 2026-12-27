import { TestBed } from '@angular/core/testing';
import { provideRouter } from '@angular/router';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import { of } from 'rxjs';
import { ZDialog, ZToast } from 'zenit-ui';
import {
  AlertService,
  type AlertChannel,
} from '../../../gen/zenitdeck/api/v1/alerts_pb';
import { Role } from '../../../gen/zenitdeck/api/v1/auth_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { TEXTE } from '../../i18n/texte';
import { ChannelDialog } from './channel-dialog';
import { ChannelsList } from './channels-list';
import { buttonTexts, clickButton, settle, signIn } from './spec-helpers';
import { testDiscordChannel, testSmtpChannel } from './testing';

interface SetupOptions {
  role: Role;
  channels?: AlertChannel[];
  listHandler?: () => Promise<AlertChannel[]>;
  testResult?: { ok: boolean; error: string };
  testError?: Error;
  deleteError?: Error;
  dialogResult?: AlertChannel | undefined;
  confirmed?: boolean;
}

async function setup(options: SetupOptions) {
  const calls: string[] = [];
  const toast = { success: vi.fn(), error: vi.fn() };
  const dialog = {
    open: vi.fn(() => ({ closed: of(options.dialogResult) })),
    confirm: vi.fn(() => of(options.confirmed ?? true)),
  };
  let listOverride = options.listHandler;
  const transport = createRouterTransport((router) =>
    router.service(AlertService, {
      listChannels: async () => {
        calls.push('listChannels');
        if (listOverride) {
          const fn = listOverride;
          listOverride = undefined;
          return { channels: await fn() };
        }
        return { channels: options.channels ?? [testSmtpChannel(), testDiscordChannel()] };
      },
      testChannel: (req) => {
        calls.push(`test:${req.channelId}`);
        if (options.testError) {
          throw options.testError;
        }
        return options.testResult ?? { ok: true, error: '' };
      },
      deleteChannel: (req) => {
        calls.push(`delete:${req.id}`);
        if (options.deleteError) {
          throw options.deleteError;
        }
        return {};
      },
    }),
  );
  TestBed.configureTestingModule({
    providers: [
      provideRouter([]),
      { provide: CONNECT_TRANSPORT, useValue: transport },
      { provide: ZToast, useValue: toast },
      { provide: ZDialog, useValue: dialog },
    ],
  });
  signIn(options.role);
  const fixture = TestBed.createComponent(ChannelsList);
  if (options.listHandler) {
    fixture.detectChanges();
  } else {
    await settle(fixture);
  }
  return {
    fixture,
    el: fixture.nativeElement as HTMLElement,
    calls,
    toast,
    dialog,
    component: fixture.componentInstance as unknown as {
      edit(c?: AlertChannel): Promise<void>;
      remove(c: AlertChannel): Promise<void>;
      isBusy(id: string): boolean;
    },
  };
}

describe('ChannelsList', () => {
  it('shows skeleton rows while channels are loading', async () => {
    let resolveList!: (channels: AlertChannel[]) => void;
    const pending = new Promise<AlertChannel[]>((resolve) => {
      resolveList = resolve;
    });
    const { el, fixture } = await setup({ role: Role.READONLY, listHandler: () => pending });
    expect(el.querySelectorAll('z-skeleton').length).toBeGreaterThan(0);

    resolveList([testSmtpChannel()]);
    await settle(fixture);
    expect(el.querySelectorAll('[data-testid="channel-row"]')).toHaveLength(1);
  });

  it('shows empty state tailored to admin vs non-admin and handles load error with retry', async () => {
    const ro = await setup({ role: Role.READONLY, channels: [] });
    expect(ro.el.textContent).toContain(TEXTE.alarme.kanaele.leerTextLesend);
    expect(buttonTexts(ro.el).some((t) => t.includes(TEXTE.alarme.kanaele.neu))).toBe(false);

    TestBed.resetTestingModule();
    const admin = await setup({ role: Role.ADMIN, channels: [] });
    expect(admin.el.textContent).toContain(TEXTE.alarme.kanaele.leerText);
    expect(buttonTexts(admin.el).some((t) => t.includes(TEXTE.alarme.kanaele.neu))).toBe(true);

    TestBed.resetTestingModule();
    const failing = await setup({
      role: Role.ADMIN,
      listHandler: async () => {
        throw new ConnectError('boom', Code.Unavailable);
      },
    });
    await settle(failing.fixture);
    expect(failing.el.querySelector('z-alert')?.textContent).toContain(
      TEXTE.alarme.kanaele.ladeFehlerTitel,
    );
    clickButton(failing.el, TEXTE.alarme.liste.erneutLaden);
    await settle(failing.fixture);
    expect(failing.el.querySelectorAll('[data-testid="channel-row"]')).toHaveLength(2);
  });

  it('lists channels without secrets for read-only users and offers no actions', async () => {
    const { el } = await setup({ role: Role.READONLY });
    const rows = [...el.querySelectorAll('[data-testid="channel-row"]')].map((r) => r.textContent);
    expect(rows).toHaveLength(2);
    expect(rows[0]).toContain('Discord');
    expect(rows[0]).toContain('Webhook: Gesetzt');
    expect(rows[1]).toContain('ops@example.org');
    expect(buttonTexts(el).filter((t) => t !== '')).toEqual([]);
  });

  it('lets operators send a test message but not edit', async () => {
    const { el, fixture, calls, toast } = await setup({ role: Role.OPERATOR });
    expect(buttonTexts(el).some((t) => t.includes('Kanal anlegen'))).toBe(false);
    expect(el.querySelector('[aria-label^="Aktionen für Kanal"]')).toBeNull();
    clickButton(el, 'Testnachricht senden: Ops-Mail');
    await settle(fixture);
    expect(calls).toContain('test:ch-mail');
    expect(toast.success).toHaveBeenCalledWith('Testnachricht über „Ops-Mail“ wurde gesendet');
  });

  it('reports failed test results (with/without reason) and thrown API errors', async () => {
    const withReason = await setup({
      role: Role.OPERATOR,
      testResult: { ok: false, error: '535 auth failed' },
    });
    clickButton(withReason.el, 'Testnachricht senden: Ops-Mail');
    await settle(withReason.fixture);
    expect(withReason.toast.error).toHaveBeenCalledWith(
      `${TEXTE.alarme.fehler.kanalTest} (535 auth failed)`,
      { title: 'Testnachricht über „Ops-Mail“ ist fehlgeschlagen' },
    );

    TestBed.resetTestingModule();
    const withoutReason = await setup({
      role: Role.OPERATOR,
      testResult: { ok: false, error: '' },
    });
    clickButton(withoutReason.el, 'Testnachricht senden: Ops-Mail');
    await settle(withoutReason.fixture);
    expect(withoutReason.toast.error).toHaveBeenCalledWith(TEXTE.alarme.fehler.kanalTest, {
      title: 'Testnachricht über „Ops-Mail“ ist fehlgeschlagen',
    });

    TestBed.resetTestingModule();
    const thrown = await setup({
      role: Role.OPERATOR,
      testError: new ConnectError('denied', Code.PermissionDenied),
    });
    clickButton(thrown.el, 'Testnachricht senden: Ops-Mail');
    await settle(thrown.fixture);
    expect(thrown.toast.error).toHaveBeenCalledWith(
      `${TEXTE.alarme.fehler.keineBerechtigung} (denied)`,
      { title: 'Testnachricht über „Ops-Mail“ ist fehlgeschlagen' },
    );
    expect(thrown.component.isBusy('ch-mail')).toBe(false);
  });

  it('gives admins create, edit, cancel, and delete (with cancel and error handling)', async () => {
    const created = testSmtpChannel({ id: 'ch-new', name: 'Alarm-Mail', enabled: false });
    const { el, fixture, calls, dialog, toast, component } = await setup({
      role: Role.ADMIN,
      dialogResult: created,
    });
    expect(buttonTexts(el).some((t) => t.includes('Kanal anlegen'))).toBe(true);
    expect(el.querySelector('[aria-label="Aktionen für Kanal Ops-Mail"]')).not.toBeNull();

    clickButton(el, TEXTE.alarme.kanaele.neu);
    await settle(fixture);
    expect(dialog.open).toHaveBeenCalledWith(ChannelDialog, { data: { channel: undefined } });
    expect(toast.success).toHaveBeenCalledWith(TEXTE.alarme.kanaele.angelegt('Alarm-Mail'));
    expect(el.querySelectorAll('[data-testid="channel-row"]')).toHaveLength(3);
    expect(el.textContent).toContain(TEXTE.alarme.kanaele.inaktiv);

    const updated = testSmtpChannel({ id: 'ch-mail', name: 'Ops-Mail 2' });
    dialog.open.mockReturnValueOnce({ closed: of(updated) });
    await component.edit(testSmtpChannel());
    await settle(fixture);
    expect(toast.success).toHaveBeenCalledWith(TEXTE.alarme.kanaele.gespeichert('Ops-Mail 2'));

    toast.success.mockClear();
    dialog.open.mockReturnValueOnce({ closed: of(undefined) });
    await component.edit(updated);
    expect(toast.success).not.toHaveBeenCalled();

    dialog.confirm.mockReturnValueOnce(of(false));
    await component.remove(testSmtpChannel());
    expect(calls.filter((c) => c.startsWith('delete:'))).toEqual([]);

    await component.remove(testSmtpChannel());
    await settle(fixture);
    expect(calls).toContain('delete:ch-mail');
    expect(el.querySelectorAll('[data-testid="channel-row"]')).toHaveLength(2);

    TestBed.resetTestingModule();
    const failing = await setup({
      role: Role.ADMIN,
      deleteError: new ConnectError('in use', Code.FailedPrecondition),
    });
    await failing.component.remove(testSmtpChannel());
    await settle(failing.fixture);
    expect(failing.toast.error).toHaveBeenCalledWith(
      `${TEXTE.alarme.fehler.ungueltig} (in use)`,
      { title: TEXTE.alarme.kanaele.loeschenFehler('Ops-Mail') },
    );
    expect(failing.component.isBusy('ch-mail')).toBe(false);
    expect(failing.el.querySelectorAll('[data-testid="channel-row"]')).toHaveLength(2);
  });
});

