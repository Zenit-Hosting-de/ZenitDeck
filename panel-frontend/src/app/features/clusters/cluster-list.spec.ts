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

async function setup(role = Role.OPERATOR, created = testCluster({ id: 'new', name: 'neu' })) {
  const transport = createRouterTransport((router) =>
    router.service(LogicalClusterService, {
      listClusters: () => ({
        clusters: [
          testCluster({ id: 'a', name: 'alpha', memberCount: 3 }),
          testCluster({ id: 'b', name: 'beta', description: '' }),
          testCluster({ id: 'x', name: 'xray' }),
        ],
        types: [{ type: 'generic', configSchemaJson: '{}', capabilities: [] }],
      }),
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
  const dialog = { open: vi.fn(() => ({ closed: of(created) })) };
  const toast = { success: vi.fn(), error: vi.fn() };
  TestBed.configureTestingModule({
    providers: [
      provideRouter([]),
      { provide: CONNECT_TRANSPORT, useValue: transport },
      { provide: ZDialog, useValue: dialog },
      { provide: ZToast, useValue: toast },
      { provide: CLUSTERS_SETTINGS, useValue: { ...DEFAULT_CLUSTERS_SETTINGS, listRefreshMs: 0 } },
    ],
  });
  TestBed.inject(SessionStore).set(create(UserSchema, { username: 'ada', role }));
  const fixture = TestBed.createComponent(ClusterList);
  await settle(fixture, 6);
  return { fixture, el: fixture.nativeElement as HTMLElement, dialog, toast };
}

const rows = (el: HTMLElement) =>
  [...el.querySelectorAll('[data-testid="cluster-row"]')].map((r) =>
    r.textContent?.replace(/\s+/g, ' ').trim(),
  );

describe('ClusterList', () => {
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

  it('hides "create" for read-only users', async () => {
    const { el } = await setup(Role.READONLY);
    expect(el.textContent).not.toContain(T.anlegen);
  });
});
