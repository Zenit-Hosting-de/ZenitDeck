import { TestBed } from '@angular/core/testing';
import { provideRouter } from '@angular/router';
import { create } from '@bufbuild/protobuf';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import { of } from 'rxjs';
import { ZDialog, ZToast } from 'zenit-ui';
import { Role, UserSchema } from '../../../gen/zenitdeck/api/v1/auth_pb';
import {
  K8sAgentMode,
  K8sClusterStatus,
  KubernetesService,
} from '../../../gen/zenitdeck/api/v1/kubernetes_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { SessionStore } from '../../core/auth/session-store';
import { buttonByText, label, settle } from '../clusters/spec-helpers';
import { ImportDialog } from './import-dialog';
import { K8sClusterList } from './k8s-cluster-list';
import { DEFAULT_KUBERNETES_SETTINGS, KUBERNETES_SETTINGS } from './kubernetes-settings';
import { testK8sCluster } from './testing';
import { TEXTE } from '../../i18n/texte';

const T = TEXTE.kubernetes;

async function setup(
  role: Role,
  opts: { empty?: boolean; fail?: boolean; listRefreshMs?: number } = {},
) {
  let lists = 0;
  let fail = opts.fail ?? false;
  const transport = createRouterTransport((router) =>
    router.service(KubernetesService, {
      listClusters: () => {
        lists++;
        if (fail) {
          throw new ConnectError('down', Code.Unavailable);
        }
        return {
          clusters: opts.empty
            ? []
            : [
                testK8sCluster(),
                testK8sCluster({
                  id: 'k2',
                  name: 'edge',
                  distribution: 'rke2',
                  mode: K8sAgentMode.READONLY,
                  status: K8sClusterStatus.DEGRADED,
                  nodeCount: 2,
                  readyNodeCount: 1,
                }),
              ],
        };
      },
      listKubeconfigTokens: () => ({ tokens: [] }),
    }),
  );
  const dialog = { open: vi.fn(() => ({ closed: of('k3' as string | undefined) })) };
  const toast = { success: vi.fn(), error: vi.fn() };
  TestBed.configureTestingModule({
    providers: [
      provideRouter([]),
      { provide: CONNECT_TRANSPORT, useValue: transport },
      { provide: ZDialog, useValue: dialog },
      { provide: ZToast, useValue: toast },
      {
        provide: KUBERNETES_SETTINGS,
        useValue: { ...DEFAULT_KUBERNETES_SETTINGS, listRefreshMs: opts.listRefreshMs ?? 0 },
      },
    ],
  });
  TestBed.inject(SessionStore).set(create(UserSchema, { username: 'ada', role }));
  const fixture = TestBed.createComponent(K8sClusterList);
  await settle(fixture, 6);
  const el = fixture.nativeElement as HTMLElement;
  return {
    fixture,
    el,
    dialog,
    lists: () => lists,
    recover: () => (fail = false),
  };
}

const rows = (el: HTMLElement) =>
  [...el.querySelectorAll('[data-testid="k8s-cluster-row"]')].map((r) =>
    r.textContent?.replace(/\s+/g, ' ').trim(),
  );

describe('K8sClusterList', () => {
  it('lists the clusters, attention first', async () => {
    const { el } = await setup(Role.READONLY);
    const r = rows(el);
    expect(r).toHaveLength(2);
    expect(r[0]).toContain('edge');
    expect(r[0]).toContain('RKE2');
    expect(r[0]).toContain(T.modus.readonly);
    expect(r[0]).toContain(T.status.degraded);
    expect(r[0]).toContain('1 von 2');
    expect(r[1]).toContain('prod');
    expect(r[1]).toContain('Importiert');
    expect(r[1]).toContain('v1.31.2+k3s1');
    expect(r[1]).toContain(T.verbundenJetzt);
    expect(el.textContent).toContain(T.untertitel(2, 1));
    expect(el.querySelector('app-k8s-kubeconfig-tokens')).not.toBeNull();
  });

  it('offers the import to admins only', async () => {
    const { el } = await setup(Role.OPERATOR);
    expect([...el.querySelectorAll('button')].map(label)).not.toContain(T.importieren);
  });

  it.each([
    { role: Role.OPERATOR, links: 0 },
    { role: Role.ADMIN, links: 1 },
  ])('links the provisioning wizard for role $role', async ({ role, links }) => {
    const { el } = await setup(role);
    const wizard = [...el.querySelectorAll('z-page-header a')].filter(
      (a) => a.getAttribute('href') === '/kubernetes/new',
    );
    expect(wizard).toHaveLength(links);
  });

  it('shows the overall health per cluster', async () => {
    const { el } = await setup(Role.READONLY);
    expect(
      el.querySelectorAll('[data-testid="k8s-cluster-row"] app-k8s-cluster-health'),
    ).toHaveLength(2);
  });

  it('opens the import wizard and reloads afterwards', async () => {
    const { el, fixture, dialog, lists } = await setup(Role.ADMIN);
    const before = lists();
    buttonByText(el, T.importieren).click();
    await settle(fixture, 6);
    expect(dialog.open).toHaveBeenCalledWith(ImportDialog);
    expect(lists()).toBe(before + 1);
  });

  it('shows the empty state with the import action', async () => {
    const { el } = await setup(Role.ADMIN, { empty: true });
    expect(el.textContent).toContain(T.leerTitel);
    expect([...el.querySelectorAll('z-empty-state button')].map(label)).toEqual([T.importieren]);
    expect(el.querySelector('z-empty-state a')?.getAttribute('href')).toBe('/kubernetes/new');
  });

  it('shows a load error and retries reloading', async () => {
    const { el, fixture, lists, recover } = await setup(Role.ADMIN, { fail: true });
    expect(el.textContent).toContain(T.ladeFehlerTitel);
    recover();
    buttonByText(el, T.erneutLaden).click();
    await settle(fixture, 6);
    expect(lists()).toBe(2);
    expect(rows(el)).toHaveLength(2);
  });

  it('shows the readonly empty state without import or provisioning actions', async () => {
    const { el } = await setup(Role.READONLY, { empty: true });
    expect(el.textContent).toContain(T.leerTitel);
    expect(el.textContent).toContain(T.leerTextLesend);
    expect(el.querySelectorAll('z-empty-state button')).toHaveLength(0);
    expect(el.querySelectorAll('z-empty-state a')).toHaveLength(0);
  });

  it('does not reload when the import wizard is dismissed', async () => {
    const { el, fixture, dialog, lists } = await setup(Role.ADMIN);
    dialog.open.mockReturnValue({ closed: of(undefined) });
    const before = lists();
    buttonByText(el, T.importieren).click();
    await settle(fixture, 4);
    expect(lists()).toBe(before);
  });

  it('pauses list polling while hidden, resumes when visible and cleans up on destroy', async () => {
    let visibilityState: DocumentVisibilityState = 'visible';
    const descriptor = Object.getOwnPropertyDescriptor(document, 'visibilityState');
    Object.defineProperty(document, 'visibilityState', {
      configurable: true,
      get: () => visibilityState,
    });
    vi.useFakeTimers({ toFake: ['setInterval', 'clearInterval'] });
    try {
      const { fixture, lists } = await setup(Role.READONLY, { listRefreshMs: 1000 });
      expect(lists()).toBe(1);

      await vi.advanceTimersByTimeAsync(1000);
      await settle(fixture);
      expect(lists()).toBe(2);

      visibilityState = 'hidden';
      document.dispatchEvent(new Event('visibilitychange'));
      await vi.advanceTimersByTimeAsync(5000);
      await settle(fixture);
      expect(lists()).toBe(2);

      visibilityState = 'visible';
      document.dispatchEvent(new Event('visibilitychange'));
      await settle(fixture);
      expect(lists()).toBe(3);

      fixture.destroy();
      await vi.advanceTimersByTimeAsync(3000);
      visibilityState = 'hidden';
      document.dispatchEvent(new Event('visibilitychange'));
      visibilityState = 'visible';
      document.dispatchEvent(new Event('visibilitychange'));
      expect(lists()).toBe(3);
    } finally {
      vi.useRealTimers();
      if (descriptor) {
        Object.defineProperty(document, 'visibilityState', descriptor);
      } else {
        delete (document as { visibilityState?: DocumentVisibilityState }).visibilityState;
      }
    }
  });
});
