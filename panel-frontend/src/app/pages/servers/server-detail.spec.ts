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
import { TEXTE } from '../../i18n/texte';
import { StepUpDialog } from '../../shared/step-up/step-up-dialog';
import { testServer, testUser } from '../../testing/fixtures';
import { ServerDetail } from './server-detail';

const FRESH = new ConnectError('fresh second factor required: verify your TOTP code again', Code.PermissionDenied);

interface Setup {
  role?: Role;
  /** Errors of the DeleteServer calls in order; afterwards the call succeeds. */
  deleteErrors?: ConnectError[];
  /** Result of the step-up dialog. */
  stepUp?: boolean;
  /** Overrides of the served server. */
  server?: Parameters<typeof testServer>[0];
}

async function setup(options: Setup = {}) {
  const deletes: { id: string; confirmName: string }[] = [];
  const deleteErrors = [...(options.deleteErrors ?? [])];
  const toast = { success: vi.fn(), error: vi.fn() };
  const dialog = {
    confirm: vi.fn(() => of(true)),
    open: vi.fn(() => ({ closed: of(options.stepUp) })),
  };
  const transport = createRouterTransport((router) => {
    router.service(ServerService, {
      getServer: (req) => ({ server: testServer({ ...options.server, id: req.id }) }),
      deleteServer: (req) => {
        deletes.push({ id: req.id, confirmName: req.confirmName });
        const err = deleteErrors.shift();
        if (err) {
          throw err;
        }
        return {};
      },
      pingServer: () => ({ roundTripMs: 12 }),
    });
    router.service(MaintenanceService, {
      listMaintenance: () => ({ windows: [] }),
    });
    router.service(MetricsService, {
      getLatest: () => ({ latest: {} }),
      queryRange: () => ({ series: [] }),
      async *watchLatest(_req, ctx) {
        // Stays open without samples until the page stops the feed.
        await new Promise((resolve) => ctx.signal.addEventListener('abort', resolve));
        yield* [];
      },
    });
  });
  TestBed.configureTestingModule({
    providers: [
      provideRouter([]),
      { provide: CONNECT_TRANSPORT, useValue: transport },
      { provide: ZDialog, useValue: dialog },
      { provide: ZToast, useValue: toast },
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
  /** Calls the delete action the menu item triggers. */
  const runDelete = () => (fixture.componentInstance as unknown as { delete(): Promise<void> }).delete();
  return { fixture, el, button, actionsMenu, runDelete, deletes, toast, dialog, navigate };
}

describe('ServerDetail', () => {
  afterEach(() => TestBed.resetTestingModule());

  it.each([
    { name: 'read-only', role: Role.READONLY, ping: false, menu: false, labels: false },
    { name: 'operator', role: Role.OPERATOR, ping: true, menu: false, labels: true },
    { name: 'admin', role: Role.ADMIN, ping: true, menu: true, labels: true },
  ])('shows the actions a $name user may run', async ({ role, ping, menu, labels }) => {
    const { el, button, actionsMenu } = await setup({ role });
    expect(!!button(TEXTE.detail.ping)).toBe(ping);
    expect(!!actionsMenu()).toBe(menu);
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
});
