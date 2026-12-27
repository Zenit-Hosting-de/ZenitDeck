import { TestBed } from '@angular/core/testing';
import { create } from '@bufbuild/protobuf';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import { of } from 'rxjs';
import { ZDialog, ZToast } from 'zenit-ui';
import {
  AlertService,
  AlertSeverity,
  type AlertRule,
} from '../../../gen/zenitdeck/api/v1/alerts_pb';
import { Role } from '../../../gen/zenitdeck/api/v1/auth_pb';
import { ServerSchema, ServerService, type Server } from '../../../gen/zenitdeck/api/v1/server_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { TEXTE } from '../../i18n/texte';
import { AlertsLive } from './alerts-live';
import { RuleDialog } from './rule-dialog';
import { RulesList } from './rules-list';
import { buttonTexts, clickButton, settle, signIn } from './spec-helpers';
import { testRule, testSmtpChannel } from './testing';

interface SetupOptions {
  role: Role;
  rules?: AlertRule[];
  rulesHandler?: () => Promise<AlertRule[]>;
  channelsError?: Error;
  servers?: Server[];
  serversError?: Error;
  dialogResult?: AlertRule | undefined;
  confirmed?: boolean;
  deleteHandler?: (id: string) => Promise<void> | void;
}

async function setup(options: SetupOptions) {
  const calls: string[] = [];
  const toast = { success: vi.fn(), error: vi.fn() };
  const dialog = {
    open: vi.fn(() => ({ closed: of(options.dialogResult) })),
    confirm: vi.fn(() => of(options.confirmed ?? true)),
  };
  let rulesOverride = options.rulesHandler;
  const transport = createRouterTransport((router) => {
    router.service(AlertService, {
      listRules: async () => {
        calls.push('listRules');
        if (rulesOverride) {
          const fn = rulesOverride;
          rulesOverride = undefined;
          return { rules: await fn() };
        }
        return { rules: options.rules ?? defaultRules() };
      },
      listChannels: () => {
        calls.push('listChannels');
        if (options.channelsError) {
          throw options.channelsError;
        }
        return { channels: [testSmtpChannel()] };
      },
      deleteRule: async (req) => {
        calls.push(`delete:${req.id}`);
        if (options.deleteHandler) {
          await options.deleteHandler(req.id);
        }
        return {};
      },
    });
    router.service(ServerService, {
      listServers: () => {
        if (options.serversError) {
          throw options.serversError;
        }
        return {
          servers: options.servers ?? [create(ServerSchema, { id: 'srv-1', name: 'web-01' })],
        };
      },
    });
  });

  TestBed.configureTestingModule({
    providers: [
      { provide: CONNECT_TRANSPORT, useValue: transport },
      { provide: ZToast, useValue: toast },
      { provide: ZDialog, useValue: dialog },
    ],
  });
  const live = TestBed.inject(AlertsLive);
  const reloadSpy = vi.spyOn(live.feed, 'reload').mockResolvedValue();
  signIn(options.role);
  const fixture = TestBed.createComponent(RulesList);
  if (!options.rulesHandler) {
    await settle(fixture);
  } else {
    fixture.detectChanges();
  }
  return {
    fixture,
    el: fixture.nativeElement as HTMLElement,
    calls,
    toast,
    dialog,
    reloadSpy,
    component: fixture.componentInstance as unknown as {
      edit(rule?: AlertRule): Promise<void>;
      remove(rule: AlertRule): Promise<void>;
      isBusy(id: string): boolean;
    },
  };
}

function defaultRules(): AlertRule[] {
  return [
    testRule({
      id: 'r-zeta',
      name: 'Zeta Disk',
      description: 'Dateisystem prüfen',
      severity: AlertSeverity.WARNING,
      scope: { selector: { case: 'serverIds', value: { ids: ['srv-1', 'srv-missing'] } } },
      channelIds: ['ch-mail', 'ch-gone'],
      enabled: false,
    }),
    testRule({ id: 'r-alpha', name: 'Alpha CPU' }),
  ];
}

describe('RulesList', () => {
  it('shows skeleton rows while rules are loading', async () => {
    let resolveRules!: (rules: AlertRule[]) => void;
    const pending = new Promise<AlertRule[]>((resolve) => {
      resolveRules = resolve;
    });
    const { el, fixture } = await setup({ role: Role.READONLY, rulesHandler: () => pending });

    expect(el.querySelectorAll('z-skeleton').length).toBeGreaterThan(0);
    expect(el.querySelectorAll('[data-testid="rule-row"]')).toHaveLength(0);

    resolveRules(defaultRules());
    await settle(fixture);
    expect(el.querySelectorAll('[data-testid="rule-row"]')).toHaveLength(2);
  });

  it.each([Role.READONLY, Role.OPERATOR])(
    'lists sorted rules without write actions for %s',
    async (role) => {
      const { el } = await setup({ role });
      const rows = [...el.querySelectorAll('[data-testid="rule-row"]')];
      expect(rows).toHaveLength(2);
      expect(rows[0]?.textContent).toContain('Alpha CPU');
      expect(rows[0]?.textContent).toContain('Alle Server');
      expect(rows[0]?.textContent).toContain('Ops-Mail');
      expect(rows[0]?.textContent).toContain(TEXTE.alarme.regeln.aktiv);

      expect(rows[1]?.textContent).toContain('Zeta Disk');
      expect(rows[1]?.textContent).toContain('Dateisystem prüfen');
      expect(rows[1]?.textContent).toContain('web-01, srv-missing');
      expect(rows[1]?.textContent).toContain('Ops-Mail, ch-gone');
      expect(rows[1]?.textContent).toContain(TEXTE.alarme.regeln.inaktiv);

      expect(buttonTexts(el).some((t) => t.includes(TEXTE.alarme.regeln.neu))).toBe(false);
      expect(el.querySelector('[aria-label^="Aktionen für Regel"]')).toBeNull();
    },
  );

  it('shows empty state tailored to admin vs non-admin', async () => {
    const readonly = await setup({ role: Role.READONLY, rules: [] });
    expect(readonly.el.textContent).toContain(TEXTE.alarme.regeln.leerTextLesend);
    expect(buttonTexts(readonly.el).some((t) => t.includes(TEXTE.alarme.regeln.neu))).toBe(false);

    TestBed.resetTestingModule();
    const admin = await setup({ role: Role.ADMIN, rules: [] });
    expect(admin.el.textContent).toContain(TEXTE.alarme.regeln.leerText);
    expect(buttonTexts(admin.el).some((t) => t.includes(TEXTE.alarme.regeln.neu))).toBe(true);
  });

  it('shows an error alert on load failure and reloads rules and channels on retry', async () => {
    const { el, fixture, calls } = await setup({
      role: Role.ADMIN,
      rulesHandler: async () => {
        throw new ConnectError('boom', Code.Unavailable);
      },
    });
    await settle(fixture);
    expect(el.querySelector('z-alert')?.textContent).toContain(TEXTE.alarme.regeln.ladeFehlerTitel);

    const beforeRules = calls.filter((c) => c === 'listRules').length;
    const beforeChannels = calls.filter((c) => c === 'listChannels').length;
    clickButton(el, TEXTE.alarme.liste.erneutLaden);
    await settle(fixture);

    expect(calls.filter((c) => c === 'listRules').length).toBe(beforeRules + 1);
    expect(calls.filter((c) => c === 'listChannels').length).toBe(beforeChannels + 1);
    expect(el.querySelectorAll('[data-testid="rule-row"]')).toHaveLength(2);
  });

  it('falls back to raw ids when loading channels or servers fails', async () => {
    const { el } = await setup({
      role: Role.READONLY,
      channelsError: new ConnectError('no channels', Code.Unavailable),
      serversError: new ConnectError('no servers', Code.Unavailable),
    });
    const zeta = el.querySelectorAll('[data-testid="rule-row"]')[1];
    expect(zeta?.textContent).toContain('srv-1, srv-missing');
    expect(zeta?.textContent).toContain('ch-mail, ch-gone');
    expect(el.querySelector('z-alert')).toBeNull();
  });

  it('lets admins create, update, and ignore canceled RuleDialog results', async () => {
    const created = testRule({ id: 'r-new', name: 'Beta RAM' });
    const { el, fixture, dialog, toast, component } = await setup({
      role: Role.ADMIN,
      dialogResult: created,
    });

    clickButton(el, TEXTE.alarme.regeln.neu);
    await settle(fixture);
    expect(dialog.open).toHaveBeenCalledWith(RuleDialog, {
      data: {
        rule: undefined,
        channels: [testSmtpChannel()],
        servers: [create(ServerSchema, { id: 'srv-1', name: 'web-01' })],
      },
    });
    expect(toast.success).toHaveBeenCalledWith(TEXTE.alarme.regeln.angelegt('Beta RAM'));
    expect(el.querySelectorAll('[data-testid="rule-row"]')).toHaveLength(3);

    const updated = testRule({ id: 'r-alpha', name: 'Alpha CPU v2' });
    dialog.open.mockReturnValueOnce({ closed: of(updated) });
    await component.edit(testRule({ id: 'r-alpha', name: 'Alpha CPU' }));
    await settle(fixture);
    expect(toast.success).toHaveBeenCalledWith(TEXTE.alarme.regeln.gespeichert('Alpha CPU v2'));
    expect(el.textContent).toContain('Alpha CPU v2');

    dialog.open.mockReturnValueOnce({ closed: of(undefined) });
    toast.success.mockClear();
    await component.edit(updated);
    expect(toast.success).not.toHaveBeenCalled();
  });

  it('deletes a rule after confirmation, tracks busy state, and reloads the shared feed', async () => {
    let finishDelete!: () => void;
    const pendingDelete = new Promise<void>((resolve) => {
      finishDelete = resolve;
    });
    const { el, fixture, calls, dialog, toast, reloadSpy, component } = await setup({
      role: Role.ADMIN,
      deleteHandler: () => pendingDelete,
    });

    expect(el.querySelector('[aria-label="Aktionen für Regel Alpha CPU"]')).not.toBeNull();
    const promise = component.remove(testRule({ id: 'r-alpha', name: 'Alpha CPU' }));
    await Promise.resolve();
    expect(component.isBusy('r-alpha')).toBe(true);

    finishDelete();
    await promise;
    await settle(fixture);

    expect(dialog.confirm).toHaveBeenCalledWith(
      expect.objectContaining({
        title: TEXTE.alarme.regeln.loeschenTitel('Alpha CPU'),
        danger: true,
      }),
    );
    expect(calls).toContain('delete:r-alpha');
    expect(component.isBusy('r-alpha')).toBe(false);
    expect(toast.success).toHaveBeenCalledWith(TEXTE.alarme.regeln.geloescht('Alpha CPU'));
    expect(reloadSpy).toHaveBeenCalledTimes(1);
    expect(el.querySelectorAll('[data-testid="rule-row"]')).toHaveLength(1);
  });

  it('does not delete when confirmation is canceled and reports API errors', async () => {
    const canceled = await setup({ role: Role.ADMIN, confirmed: false });
    await canceled.component.remove(testRule({ id: 'r-alpha', name: 'Alpha CPU' }));
    expect(canceled.calls.filter((c) => c.startsWith('delete:'))).toEqual([]);
    expect(canceled.reloadSpy).not.toHaveBeenCalled();

    TestBed.resetTestingModule();
    const failing = await setup({
      role: Role.ADMIN,
      deleteHandler: () => {
        throw new ConnectError('forbidden', Code.PermissionDenied);
      },
    });
    await failing.component.remove(testRule({ id: 'r-alpha', name: 'Alpha CPU' }));
    await settle(failing.fixture);

    expect(failing.component.isBusy('r-alpha')).toBe(false);
    expect(failing.toast.error).toHaveBeenCalledWith(
      `${TEXTE.alarme.fehler.keineBerechtigung} (forbidden)`,
      { title: TEXTE.alarme.regeln.loeschenFehler('Alpha CPU') },
    );
    expect(failing.reloadSpy).not.toHaveBeenCalled();
    expect(failing.el.querySelectorAll('[data-testid="rule-row"]')).toHaveLength(2);
  });
});
