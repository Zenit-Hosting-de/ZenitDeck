import { TestBed } from '@angular/core/testing';
import { Router, provideRouter } from '@angular/router';
import { create } from '@bufbuild/protobuf';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import { of } from 'rxjs';
import { ZDialog, ZToast } from 'zenit-ui';
import { Role, UserSchema } from '../../../gen/zenitdeck/api/v1/auth_pb';
import {
  ClusterHealthState,
  LogicalClusterService,
} from '../../../gen/zenitdeck/api/v1/clusters_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { SessionStore } from '../../core/auth/session-store';
import { ClusterList } from './cluster-list';
import { DEFAULT_CLUSTERS_SETTINGS, CLUSTERS_SETTINGS } from './clusters-settings';
import { buttonByText, settle } from './spec-helpers';
import { testCluster, testHealth } from './testing';
import { TEXTE } from '../../i18n/texte';

const T = TEXTE.cluster;

interface ListSetupOpts {
  role?: Role;
  created?: ReturnType<typeof testCluster> | undefined;
  empty?: boolean;
  failList?: boolean;
  listRefreshMs?: number;
}

async function setup(opts: ListSetupOpts = {}) {
  let failList = opts.failList ?? false;
  let empty = opts.empty ?? false;
  let listCalls = 0;
  const transport = createRouterTransport((router) =>
    router.service(LogicalClusterService, {
      listClusters: () => {
        listCalls++;
        if (failList) {
          throw new ConnectError('panel down', Code.Unavailable);
        }
        return {
          clusters: empty
            ? []
            : [
                testCluster({ id: 'a', name: 'alpha', memberCount: 3 }),
                testCluster({ id: 'b', name: 'beta', description: '' }),
                testCluster({ id: 'x', name: 'xray' }),
              ],
          types: [{ type: 'generic', configSchemaJson: '{}', capabilities: [] }],
        };
      },
      getClusterHealth: (req) => {
        if (req.clusterId === 'x') {
          throw new ConnectError('boom', Code.Internal);
        }
        return {
          health:
            req.clusterId === 'a'
              ? testHealth({
                  clusterId: 'a',
                  state: ClusterHealthState.HEALTHY,
                  membersTotal: 3,
                  membersOnline: 3,
                  alertsFiring: 0,
                  membersInMaintenance: 1,
                })
              : testHealth({ clusterId: 'b', state: ClusterHealthState.CRITICAL, alertsFiring: 4 }),
        };
      },
    }),
  );
  const created = 'created' in opts ? opts.created : testCluster({ id: 'new', name: 'neu' });
  const dialog = { open: vi.fn(() => ({ closed: of(created) })) };
  const toast = { success: vi.fn(), error: vi.fn() };
  TestBed.configureTestingModule({
    providers: [
      provideRouter([]),
      { provide: CONNECT_TRANSPORT, useValue: transport },
      { provide: ZDialog, useValue: dialog },
      { provide: ZToast, useValue: toast },
      {
        provide: CLUSTERS_SETTINGS,
        useValue: { ...DEFAULT_CLUSTERS_SETTINGS, listRefreshMs: opts.listRefreshMs ?? 0 },
      },
    ],
  });
  TestBed.inject(SessionStore).set(create(UserSchema, { username: 'ada', role: opts.role ?? Role.OPERATOR }));
  const fixture = TestBed.createComponent(ClusterList);
  await settle(fixture, 6);
  return {
    fixture,
    el: fixture.nativeElement as HTMLElement,
    dialog,
    toast,
    getListCalls: () => listCalls,
    setFailList: (v: boolean) => {
      failList = v;
    },
    setEmpty: (v: boolean) => {
      empty = v;
    },
  };
}

const rows = (el: HTMLElement) =>
  [...el.querySelectorAll('[data-testid="cluster-row"]')].map((r) =>
    r.textContent?.replace(/\s+/g, ' ').trim(),
  );

describe('ClusterList', () => {
  afterEach(() => {
    vi.useRealTimers();
    vi.restoreAllMocks();
  });

  it('lists clusters with health, worst first', async () => {
    const { el } = await setup();
    const r = rows(el);
    expect(r[0]).toContain('beta');
    expect(r[0]).toContain(T.zustand.kritisch);
    expect(r[0]).toContain(T.onlineVon(1, 2));
    expect(r[0]).toContain('4');
    expect(r[1]).toContain('xray');
    expect(r[1]).toContain(T.gesundheitFehler);
    expect(r[2]).toContain('alpha');
    expect(r[2]).toContain(T.zustand.gesund);
    expect(r[2]).toContain(T.onlineVon(3, 3));
    expect(el.textContent).toContain(T.untertitel(3, 7));
  });

  it('creates a cluster and opens it', async () => {
    const { el, dialog, toast, fixture } = await setup();
    const navigate = vi.spyOn(TestBed.inject(Router), 'navigate').mockResolvedValue(true);
    buttonByText(el, T.anlegen).click();
    await settle(fixture);
    expect(dialog.open).toHaveBeenCalled();
    expect(toast.success).toHaveBeenCalledWith(T.dialog.angelegt('neu'));
    expect(navigate).toHaveBeenCalledWith(['/clusters', 'new']);
  });

  it('does not toast or navigate when create dialog is cancelled', async () => {
    const { el, toast, fixture } = await setup({ created: undefined });
    const navigate = vi.spyOn(TestBed.inject(Router), 'navigate').mockResolvedValue(true);
    buttonByText(el, T.anlegen).click();
    await settle(fixture);
    expect(toast.success).not.toHaveBeenCalled();
    expect(navigate).not.toHaveBeenCalled();
  });

  it.each([
    { role: Role.ADMIN, canCreate: true },
    { role: Role.OPERATOR, canCreate: true },
    { role: Role.READONLY, canCreate: false },
  ])('shows create action according to role $role: $canCreate', async ({ role, canCreate }) => {
    const { el } = await setup({ role });
    expect(el.textContent?.includes(T.anlegen) ?? false).toBe(canCreate);
  });

  it('shows empty state with create button only for writers', async () => {
    const writer = await setup({ empty: true, role: Role.OPERATOR });
    expect(writer.el.textContent).toContain(T.leerTitel);
    expect([...writer.el.querySelectorAll('button')].filter((b) => b.textContent?.includes(T.anlegen))).toHaveLength(2);

    TestBed.resetTestingModule();
    const viewer = await setup({ empty: true, role: Role.READONLY });
    expect(viewer.el.textContent).toContain(T.leerTitel);
    expect(viewer.el.textContent).not.toContain(T.anlegen);
  });

  it('shows load error alert and retries on click', async () => {
    const { el, fixture, getListCalls, setFailList } = await setup({ failList: true });
    expect(el.textContent).toContain(T.ladeFehlerTitel);
    expect(getListCalls()).toBe(1);

    setFailList(false);
    buttonByText(el, T.erneutLaden).click();
    await settle(fixture, 6);
    expect(el.textContent).not.toContain(T.ladeFehlerTitel);
    expect(rows(el)).toHaveLength(3);
  });

  it('polls while visible, pauses when hidden, refreshes on visible, and cleans up on destroy', async () => {
    vi.useFakeTimers({ toFake: ['setInterval', 'clearInterval'] });
    let visibility: DocumentVisibilityState = 'visible';
    vi.spyOn(document, 'visibilityState', 'get').mockImplementation(() => visibility);

    const { fixture, getListCalls } = await setup({ listRefreshMs: 1000 });
    expect(getListCalls()).toBe(1);

    vi.advanceTimersByTime(1000);
    await settle(fixture, 4);
    expect(getListCalls()).toBe(2);

    visibility = 'hidden';
    document.dispatchEvent(new Event('visibilitychange'));
    vi.advanceTimersByTime(3000);
    await settle(fixture, 4);
    expect(getListCalls()).toBe(2);

    visibility = 'visible';
    document.dispatchEvent(new Event('visibilitychange'));
    await settle(fixture, 4);
    expect(getListCalls()).toBe(3);

    fixture.destroy();
    vi.advanceTimersByTime(3000);
    await settle(fixture, 2);
    expect(getListCalls()).toBe(3);
  });
});
