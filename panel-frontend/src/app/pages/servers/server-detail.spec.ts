import { create } from '@bufbuild/protobuf';
import { timestampFromDate } from '@bufbuild/protobuf/wkt';
import { TestBed } from '@angular/core/testing';
import { provideRouter, Router } from '@angular/router';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import { of } from 'rxjs';
import { ZDialog, ZToast } from 'zenit-ui';
import { Role } from '../../../gen/zenitdeck/api/v1/auth_pb';
import { MaintenanceService } from '../../../gen/zenitdeck/api/v1/clusters_pb';
import { MetricsService } from '../../../gen/zenitdeck/api/v1/metrics_pb';
import { ServerCertificateSchema, ServerService } from '../../../gen/zenitdeck/api/v1/server_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { SessionStore } from '../../core/auth/session-store';
import { APP_SETTINGS, DEFAULT_APP_SETTINGS } from '../../core/settings/app-settings';
import { TEXTE } from '../../i18n/texte';
import { StepUpDialog } from '../../shared/step-up/step-up-dialog';
import { testSample, testServer, testUser } from '../../testing/fixtures';
import { ServerDetail } from './server-detail';

const FRESH = new ConnectError('fresh second factor required: verify your TOTP code again', Code.PermissionDenied);

interface Deferred<T> {
  promise: Promise<T>;
  resolve: (value: T) => void;
  reject: (err: unknown) => void;
}

function deferred<T>(): Deferred<T> {
  let resolve!: (value: T) => void;
  let reject!: (err: unknown) => void;
  const promise = new Promise<T>((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

interface Setup {
  role?: Role;
  /** Errors of the DeleteServer calls in order; afterwards the call succeeds. */
  deleteErrors?: ConnectError[];
  /** Errors of the RevokeAgentCertificates calls in order; afterwards the call succeeds. */
  revokeErrors?: ConnectError[];
  /** Number of revoked certificates returned. */
  revokedCount?: number;
  /** Result of the confirm dialog. */
  confirm?: boolean;
  /** Result of the step-up dialog. */
  stepUp?: boolean;
  /** Overrides of the served server. */
  server?: Parameters<typeof testServer>[0];
  /** Optional custom ping handler. */
  pingImpl?: (id: string) => Promise<number>;
  /** Optional custom updateServerLabels handler. */
  updateLabelsImpl?: (id: string, labels: Record<string, string>) => Promise<ReturnType<typeof testServer>>;
  /** Optional initial live sample timestamp. */
  sampleAt?: Date;
  /** Override staleAfterMs / serverListRefreshMs for reactivity tests. */
  staleAfterMs?: number;
  serverListRefreshMs?: number;
}

async function setup(options: Setup = {}) {
  const deletes: { id: string; confirmName: string }[] = [];
  const revokes: { id: string; confirmName: string }[] = [];
  const deleteErrors = [...(options.deleteErrors ?? [])];
  const revokeErrors = [...(options.revokeErrors ?? [])];
  const toast = { success: vi.fn(), error: vi.fn() };
  const dialog = {
    confirm: vi.fn(() => of(options.confirm ?? true)),
    open: vi.fn(() => ({ closed: of(options.stepUp) })),
  };
  const transport = createRouterTransport((router) => {
    router.service(ServerService, {
      getServer: (req) => ({
        server: testServer({
          ...options.server,
          id: req.id,
          name: req.id === 'srv-2' ? 'db-02' : (options.server?.name ?? 'web-01'),
        }),
      }),
      deleteServer: (req) => {
        deletes.push({ id: req.id, confirmName: req.confirmName });
        const err = deleteErrors.shift();
        if (err) {
          throw err;
        }
        return {};
      },
      revokeAgentCertificates: (req) => {
        revokes.push({ id: req.id, confirmName: req.confirmName });
        const err = revokeErrors.shift();
        if (err) {
          throw err;
        }
        return { revoked: options.revokedCount ?? 2 };
      },
      pingServer: async (req) => ({
        roundTripMs: options.pingImpl ? await options.pingImpl(req.id) : 12,
      }),
      updateServerLabels: async (req) => ({
        server: options.updateLabelsImpl
          ? await options.updateLabelsImpl(req.id, { ...req.labels })
          : testServer({ id: req.id, name: req.id === 'srv-2' ? 'db-02' : 'web-01', labels: { ...req.labels } }),
      }),
    });
    router.service(MaintenanceService, {
      listMaintenance: () => ({ windows: [] }),
    });
    router.service(MetricsService, {
      getLatest: () => {
        const latest: Record<string, ReturnType<typeof testSample>> = options.sampleAt
          ? { 'srv-1': testSample(options.sampleAt) }
          : {};
        return { latest };
      },
      queryRange: () => ({ series: [] }),
      async *watchLatest(_req, ctx) {
        if (options.sampleAt) {
          yield { serverId: 'srv-1', sample: testSample(options.sampleAt) };
        }
        // Stays open without further samples until the page stops the feed.
        await new Promise((resolve) => ctx.signal.addEventListener('abort', resolve));
      },
    });
  });
  TestBed.configureTestingModule({
    providers: [
      provideRouter([]),
      { provide: CONNECT_TRANSPORT, useValue: transport },
      { provide: ZDialog, useValue: dialog },
      { provide: ZToast, useValue: toast },
      {
        provide: APP_SETTINGS,
        useValue: {
          ...DEFAULT_APP_SETTINGS,
          serverListRefreshMs: options.serverListRefreshMs ?? DEFAULT_APP_SETTINGS.serverListRefreshMs,
          metrics: {
            ...DEFAULT_APP_SETTINGS.metrics,
            staleAfterMs: options.staleAfterMs ?? DEFAULT_APP_SETTINGS.metrics.staleAfterMs,
          },
        },
      },
    ],
  });
  TestBed.inject(SessionStore).set(testUser(options.role ?? Role.ADMIN));
  const navigate = vi.spyOn(TestBed.inject(Router), 'navigateByUrl').mockResolvedValue(true);
  const fixture = TestBed.createComponent(ServerDetail);
  fixture.componentRef.setInput('id', 'srv-1');
  await vi.waitFor(async () => {
    await fixture.whenStable();
    expect((fixture.nativeElement as HTMLElement).querySelector('h1')?.textContent).toContain('web-01');
  });
  const el = fixture.nativeElement as HTMLElement;
  const button = (text: string) =>
    [...el.querySelectorAll('button')].find((b) => b.textContent?.includes(text));
  const actionsMenu = () => el.querySelector(`button[aria-label="${TEXTE.detail.weitereAktionen}"]`);
  const revokeButton = () => el.querySelector<HTMLButtonElement>('[data-testid="revoke-agent-certs"]');
  /** Calls the delete action the menu item triggers. */
  const runDelete = () => (fixture.componentInstance as unknown as { delete(): Promise<void> }).delete();
  const runRevoke = () =>
    (fixture.componentInstance as unknown as { revokeCertificates(): Promise<void> }).revokeCertificates();
  const runPing = () => (fixture.componentInstance as unknown as { ping(): Promise<void> }).ping();
  return {
    fixture,
    el,
    button,
    actionsMenu,
    revokeButton,
    runDelete,
    runRevoke,
    runPing,
    deletes,
    revokes,
    toast,
    dialog,
    navigate,
  };
}

describe('ServerDetail', () => {
  afterEach(() => TestBed.resetTestingModule());

  it.each([
    { name: 'read-only', role: Role.READONLY, ping: false, menu: false, labels: false, revoke: false },
    { name: 'operator', role: Role.OPERATOR, ping: true, menu: false, labels: true, revoke: false },
    { name: 'admin', role: Role.ADMIN, ping: true, menu: true, labels: true, revoke: true },
  ])('shows the actions a $name user may run', async ({ role, ping, menu, labels, revoke }) => {
    const { el, button, actionsMenu, revokeButton } = await setup({ role });
    expect(!!button(TEXTE.detail.ping)).toBe(ping);
    expect(!!actionsMenu()).toBe(menu);
    expect(!!revokeButton()).toBe(revoke);
    expect(!!el.querySelector('app-label-editor')).toBe(labels);
    expect(el.textContent?.includes(TEXTE.detail.nurLesen)).toBe(!labels);
  });

  it('shows certificate and clock alerts above the panels', async () => {
    const day = 86_400_000;
    const { el } = await setup({
      server: {
        clockOffsetMs: 900_000n,
        actionsClockOk: false,
        certificate: create(ServerCertificateSchema, {
          serial: 'abc',
          notAfter: timestampFromDate(new Date(Date.now() + 5 * day)),
          renewalDueAt: timestampFromDate(new Date(Date.now() - 10 * day)),
        }),
      },
    });
    const alerts = [...el.querySelectorAll('z-alert')].map((a) =>
      a.classList.contains('z-alert--danger') ? 'danger' : a.classList.contains('z-alert--warning') ? 'warning' : '',
    );
    expect(alerts).toEqual(['danger', 'warning']);
    expect(el.textContent).toContain(TEXTE.agentZustand.uhrGesperrtTitel);
    expect(el.textContent).toContain(TEXTE.agentZustand.ueberfaelligTitel);
    expect(el.textContent).toContain(TEXTE.agentZustand.panelZertifikat);
    expect(el.textContent).toContain('abc');
  });

  it('shows no alerts for a healthy agent', async () => {
    const { el } = await setup({ server: { clockOffsetMs: 20n, actionsClockOk: true } });
    expect(el.querySelectorAll('z-alert')).toHaveLength(0);
    expect(el.textContent).toContain(TEXTE.agentZustand.keinZertifikat);
  });

  it('deletes without a step-up while the second factor is fresh', async () => {
    const { runDelete, deletes, dialog, toast, navigate } = await setup();
    await runDelete();
    expect(deletes).toEqual([{ id: 'srv-1', confirmName: 'web-01' }]);
    expect(dialog.open).not.toHaveBeenCalled();
    expect(toast.success).toHaveBeenCalledWith(TEXTE.detail.geloescht('web-01'));
    expect(navigate).toHaveBeenCalledWith('/servers');
  });

  it('asks for a fresh second factor and repeats the deletion once', async () => {
    const { runDelete, deletes, dialog, toast, navigate } = await setup({ deleteErrors: [FRESH], stepUp: true });
    await runDelete();
    expect(dialog.confirm).toHaveBeenCalledTimes(1);
    expect(dialog.open).toHaveBeenCalledWith(StepUpDialog);
    expect(deletes).toEqual([
      { id: 'srv-1', confirmName: 'web-01' },
      { id: 'srv-1', confirmName: 'web-01' },
    ]);
    expect(toast.error).not.toHaveBeenCalled();
    expect(toast.success).toHaveBeenCalledWith(TEXTE.detail.geloescht('web-01'));
    expect(navigate).toHaveBeenCalledWith('/servers');
  });

  it.each([false, undefined])('keeps the server when the step-up closes with %s', async (stepUp) => {
    const { runDelete, deletes, dialog, toast, navigate } = await setup({ deleteErrors: [FRESH], stepUp });
    await runDelete();
    expect(dialog.open).toHaveBeenCalledWith(StepUpDialog);
    expect(deletes).toHaveLength(1);
    expect(toast.success).not.toHaveBeenCalled();
    expect(toast.error).not.toHaveBeenCalled();
    expect(navigate).not.toHaveBeenCalled();
  });

  it('reports a missing role without a step-up', async () => {
    const denied = new ConnectError('requires the admin role', Code.PermissionDenied);
    const { runDelete, dialog, toast, navigate } = await setup({ deleteErrors: [denied] });
    await runDelete();
    expect(dialog.open).not.toHaveBeenCalled();
    expect(toast.error).toHaveBeenCalledWith(TEXTE.fehler.keineBerechtigung);
    expect(navigate).not.toHaveBeenCalled();
  });

  it('revokes agent certificates after confirmation and links to /servers for re-enrollment', async () => {
    const { fixture, el, runRevoke, revokes, dialog, toast } = await setup({ revokedCount: 2 });
    await runRevoke();
    fixture.detectChanges();
    expect(dialog.confirm).toHaveBeenCalledWith(
      expect.objectContaining({
        title: TEXTE.agentZustand.widerrufenTitel('web-01'),
        body: TEXTE.agentZustand.widerrufenText,
        requireText: 'web-01',
        danger: true,
      }),
    );
    expect(revokes).toEqual([{ id: 'srv-1', confirmName: 'web-01' }]);
    expect(toast.success).toHaveBeenCalledWith(TEXTE.agentZustand.widerrufenErfolg(2));
    const alert = el.querySelector('[data-testid="certs-revoked-alert"]');
    expect(alert?.textContent).toContain(TEXTE.agentZustand.widerrufenHinweisTitel);
    expect(alert?.querySelector('a')?.getAttribute('href')).toBe('/servers');
  });

  it('shows the revoked alert even when revoked count is 0', async () => {
    const { fixture, el, runRevoke } = await setup({ revokedCount: 0 });
    await runRevoke();
    fixture.detectChanges();
    expect(el.querySelector('[data-testid="certs-revoked-alert"]')?.textContent).toContain(
      TEXTE.agentZustand.widerrufenHinweisText(0),
    );
  });

  it('prompts step-up on fresh MFA error for RevokeAgentCertificates and suppresses toast on cancel', async () => {
    const retry = await setup({ revokeErrors: [FRESH], stepUp: true });
    await retry.runRevoke();
    expect(retry.dialog.open).toHaveBeenCalledWith(StepUpDialog);
    expect(retry.revokes).toHaveLength(2);
    expect(retry.toast.error).not.toHaveBeenCalled();

    TestBed.resetTestingModule();

    const canceled = await setup({ revokeErrors: [FRESH], stepUp: false });
    await canceled.runRevoke();
    expect(canceled.dialog.open).toHaveBeenCalledWith(StepUpDialog);
    expect(canceled.revokes).toHaveLength(1);
    expect(canceled.toast.success).not.toHaveBeenCalled();
    expect(canceled.toast.error).not.toHaveBeenCalled();
  });

  it('does not revoke certificates when confirmation is dismissed', async () => {
    const { runRevoke, revokes } = await setup({ confirm: false });
    await runRevoke();
    expect(revokes).toEqual([]);
  });

  it('resets lastPing and ignores a stale ping response after switching server id', async () => {
    const pending = deferred<number>();
    const { fixture, el, runPing, toast } = await setup({
      pingImpl: (id) => (id === 'srv-1' ? pending.promise : Promise.resolve(5)),
    });
    const inst = fixture.componentInstance as unknown as { lastPing: () => string };

    const firstPing = runPing();
    fixture.componentRef.setInput('id', 'srv-2');
    await vi.waitFor(async () => {
      await fixture.whenStable();
      fixture.detectChanges();
      expect(el.querySelector('h1')?.textContent).toContain('db-02');
    });

    pending.resolve(42);
    await firstPing;
    fixture.detectChanges();
    expect(inst.lastPing()).toBe('');
    expect(toast.success).not.toHaveBeenCalled();

    await runPing();
    fixture.detectChanges();
    expect(inst.lastPing()).toContain('5');

    fixture.componentRef.setInput('id', 'srv-1');
    fixture.detectChanges();
    expect(inst.lastPing()).toBe('');
  });

  it('flips current metrics to stale reactively as time passes', async () => {
    const { fixture } = await setup({
      sampleAt: new Date(),
      staleAfterMs: 1200,
      serverListRefreshMs: 50,
    });
    const inst = fixture.componentInstance as unknown as { current: () => { stale: boolean } | undefined };
    await vi.waitFor(async () => {
      await fixture.whenStable();
      expect(inst.current()).toBeDefined();
    });
    expect(inst.current()?.stale).toBe(false);

    await vi.waitFor(
      async () => {
        await fixture.whenStable();
        expect(inst.current()?.stale).toBe(true);
      },
      { timeout: 4000 },
    );
    fixture.destroy();
  });
});
