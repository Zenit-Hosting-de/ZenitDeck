import { TestBed } from '@angular/core/testing';
import { By } from '@angular/platform-browser';
import { provideRouter } from '@angular/router';
import { create } from '@bufbuild/protobuf';
import { createRouterTransport } from '@connectrpc/connect';
import { of } from 'rxjs';
import { ZDialog, ZToast } from 'zenit-ui';
import { Role, UserSchema } from '../../../gen/zenitdeck/api/v1/auth_pb';
import {
  K8sResourceService,
  K8sWatchEventType,
} from '../../../gen/zenitdeck/api/v1/k8sresources_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { SessionStore } from '../../core/auth/session-store';
import { settle } from '../clusters/spec-helpers';
import { K8sExplorerTab, type ExplorerFocus } from './k8s-explorer-tab';
import { DEFAULT_K8S_EXPLORER_SETTINGS, K8S_EXPLORER_SETTINGS } from './k8s-explorer-settings';
import { ResourceDetail } from './resource-detail';
import { ResourceList } from './resource-list';
import { discovery, podJson } from './testing';
import { TEXTE } from '../../i18n/texte';

const T = TEXTE.k8sExplorer;

interface Options {
  role?: Role;
  readonly?: boolean;
  discoveryFails?: boolean;
  namespacesFail?: boolean;
  focus?: ExplorerFocus;
}

async function setup(opts: Options = {}) {
  const calls: string[] = [];
  const transport = createRouterTransport((router) =>
    router.service(K8sResourceService, {
      listAPIResources: (req) => {
        calls.push(`discovery:${req.refresh}`);
        if (opts.discoveryFails) {
          throw new Error('discovery failed');
        }
        return { resources: discovery(), failedGroups: ['metrics.k8s.io/v1beta1'] };
      },
      listResources: (req) => {
        const what = `${req.gvr?.group}/${req.gvr?.resource}`;
        calls.push(`list:${what}:${req.namespace}`);
        if (req.gvr?.resource === 'namespaces') {
          if (opts.namespacesFail) {
            throw new Error('forbidden namespaces');
          }
          return { items: [{ name: 'default' }, { name: 'kube-system' }] };
        }
        return {
          columns: [
            { name: 'Name', type: 'string', format: 'name' },
            { name: 'Status', type: 'string' },
            { name: 'Age', type: 'date' },
          ],
          items: [
            { name: 'web-1', namespace: 'default', uid: 'u1', cells: ['web-1', 'Running', '1h'] },
            { name: 'web-2', namespace: 'default', uid: 'u2', cells: ['web-2', 'Pending', '2m'] },
          ],
          resourceVersion: '10',
        };
      },
      async *watchResources(req, ctx) {
        calls.push(`watch:${req.gvr?.resource}:${req.namespace}`);
        // Like the API server: the current objects first, then SYNCED.
        for (const [name, uid] of [
          ['web-1', 'u1'],
          ['web-2', 'u2'],
        ]) {
          yield {
            type: K8sWatchEventType.ADDED,
            name,
            namespace: 'default',
            uid,
            object: podJson(name),
          };
        }
        yield { type: K8sWatchEventType.SYNCED };
        await new Promise<void>((resolve) => ctx.signal.addEventListener('abort', () => resolve()));
      },
      getResource: (req) => {
        calls.push(`get:${req.name}`);
        return {
          json: podJson(req.name),
          yaml: `kind: Pod\nmetadata:\n  name: ${req.name}\n`,
          kind: 'Pod',
        };
      },
      listEvents: () => ({ events: [] }),
    }),
  );
  const dialog = { confirm: vi.fn(() => of(true)), open: vi.fn(() => ({ closed: of(undefined) })) };
  const toast = { success: vi.fn(), error: vi.fn(), info: vi.fn() };
  TestBed.configureTestingModule({
    providers: [
      provideRouter([]),
      { provide: CONNECT_TRANSPORT, useValue: transport },
      { provide: ZDialog, useValue: dialog },
      { provide: ZToast, useValue: toast },
      {
        provide: K8S_EXPLORER_SETTINGS,
        useValue: { ...DEFAULT_K8S_EXPLORER_SETTINGS, detailRefreshMs: 0 },
      },
    ],
  });
  TestBed.inject(SessionStore).set(
    create(UserSchema, { username: 'ada', role: opts.role ?? Role.OPERATOR }),
  );
  const fixture = TestBed.createComponent(K8sExplorerTab);
  fixture.componentRef.setInput('clusterId', 'k1');
  fixture.componentRef.setInput('readonly', opts.readonly ?? false);
  if (opts.focus) {
    fixture.componentRef.setInput('focus', opts.focus);
  }
  await settle(fixture, 8);
  return { fixture, el: fixture.nativeElement as HTMLElement, calls };
}

const text = (el: Element | null) => el?.textContent?.replace(/\s+/g, ' ').trim() ?? '';

describe('K8sExplorerTab', () => {
  afterEach(() => TestBed.resetTestingModule());

  it('groups the discovered types and lists pods across all namespaces', async () => {
    const { el, calls } = await setup();
    const items = [...el.querySelectorAll('[data-testid="k8s-nav-item"]')];
    expect(items).toHaveLength(8);
    expect(items.find((i) => i.getAttribute('aria-current'))?.textContent).toContain('Pod');
    expect(calls).toContain('list:/pods:');
    expect(calls).toContain('watch:pods:');
    const rows = el.querySelectorAll('[data-testid="k8s-resource-row"]');
    expect(rows).toHaveLength(2);
    expect(text(rows[0])).toContain('default');
    expect(text(el.querySelector('[data-testid="k8s-table-mode"]'))).toBe(T.zustand.live);
    expect(text(el)).toContain('metrics.k8s.io/v1beta1');
  });

  it('switches the type from the navigator', async () => {
    const { el, fixture, calls } = await setup();
    const deploy = [...el.querySelectorAll<HTMLButtonElement>('[data-testid="k8s-nav-item"]')].find(
      (b) => text(b).includes('Deployment'),
    )!;
    deploy.click();
    await settle(fixture, 8);
    expect(calls).toContain('list:apps/deployments:');
    expect(deploy.getAttribute('aria-current')).toBeTruthy();
  });

  it('opens an object and shows its YAML', async () => {
    const { el, fixture, calls } = await setup();
    el.querySelector<HTMLButtonElement>(`[aria-label="${T.liste.oeffnen('web-1')}"]`)!.click();
    await settle(fixture, 8);
    expect(calls).toContain('get:web-1');
    expect(el.querySelector('app-k8s-resource-detail')).not.toBeNull();
    expect(text(el.querySelector('[data-testid="code-view"]'))).toContain('name: web-1');
  });

  it.each([
    { name: 'operator', role: Role.OPERATOR, readonly: false, expected: true },
    { name: 'reader', role: Role.READONLY, readonly: false, expected: false },
    {
      name: 'operator on a readonly cluster',
      role: Role.OPERATOR,
      readonly: true,
      expected: false,
    },
  ])('$name may change objects: $expected', async ({ role, readonly, expected }) => {
    const { fixture } = await setup({ role, readonly });
    const list = fixture.debugElement.query(By.directive(ResourceList));
    expect((list.componentInstance as ResourceList).canChange()).toBe(expected);
  });

  it.each([
    { name: 'a pod', focus: { key: '/pods', namespace: 'default', name: 'web-2' }, type: 'Pod' },
    {
      name: 'a deployment',
      focus: { key: 'apps/deployments', namespace: 'prod', name: 'api' },
      type: 'Deployment',
    },
  ])('opens $name from a deep link', async ({ focus, type }) => {
    const { el, calls } = await setup({ focus });
    expect(calls).toContain(`get:${focus.name}`);
    expect(el.querySelector('app-k8s-resource-detail')).not.toBeNull();
    const current = el.querySelector('[data-testid="k8s-nav-item"][aria-current]');
    expect(text(current)).toContain(type);
  });

  it('shows the list again after leaving the linked object', async () => {
    const { fixture } = await setup({
      focus: { key: '/pods', namespace: 'default', name: 'web-2' },
    });
    const tab = fixture.componentInstance as unknown as {
      opened: { set(v: undefined): void };
      selectType(key: string): void;
    };
    tab.opened.set(undefined);
    await settle(fixture, 8);
    const el = fixture.nativeElement as HTMLElement;
    expect(el.querySelector('app-k8s-resource-detail')).toBeNull();
    expect(el.querySelectorAll('[data-testid="k8s-resource-row"]')).toHaveLength(2);
    // Coming back to the type does not reopen the linked object.
    tab.selectType('apps/deployments');
    await settle(fixture, 8);
    tab.selectType('/pods');
    await settle(fixture, 8);
    expect(el.querySelector('app-k8s-resource-detail')).toBeNull();
  });

  it.each([
    { name: 'admin', role: Role.ADMIN, readonly: false, canChange: true, canOperate: true },
    { name: 'operator', role: Role.OPERATOR, readonly: false, canChange: true, canOperate: true },
    { name: 'reader', role: Role.READONLY, readonly: false, canChange: false, canOperate: false },
    {
      name: 'admin on a readonly cluster',
      role: Role.ADMIN,
      readonly: true,
      canChange: false,
      canOperate: true,
    },
    {
      name: 'operator on a readonly cluster',
      role: Role.OPERATOR,
      readonly: true,
      canChange: false,
      canOperate: true,
    },
  ])(
    '$name gets canChange=$canChange and canOperate=$canOperate in detail view',
    async ({ role, readonly, canChange, canOperate }) => {
      const { fixture, el } = await setup({
        role,
        readonly,
        focus: { key: '/pods', namespace: 'default', name: 'web-1' },
      });
      const detail = fixture.debugElement.query(By.directive(ResourceDetail))
        .componentInstance as ResourceDetail;
      expect(detail.canChange()).toBe(canChange);
      expect(detail.canOperate()).toBe(canOperate);
      expect(el.textContent?.includes(T.nurLesenHinweis)).toBe(readonly);
    },
  );

  it('validates custom namespace input and falls back gracefully when listing namespaces fails', async () => {
    const { fixture, el, calls } = await setup({ namespacesFail: true });
    const tab = fixture.componentInstance as unknown as {
      setNamespace(value: string): void;
      namespace(): string;
      namespaceInvalid(): boolean;
    };

    tab.setNamespace('BAD_NS');
    await settle(fixture, 4);
    expect(tab.namespaceInvalid()).toBe(true);
    expect(tab.namespace()).toBe('');
    expect(el.textContent).toContain(T.namespace.ungueltig);

    tab.setNamespace('prod');
    await settle(fixture, 8);
    expect(tab.namespaceInvalid()).toBe(false);
    expect(tab.namespace()).toBe('prod');
    expect(calls).toContain('list:/pods:prod');

    tab.setNamespace('*');
    await settle(fixture, 8);
    expect(tab.namespace()).toBe('');
  });

  it('forces discovery refresh when refresh button is clicked', async () => {
    const { fixture, el, calls } = await setup();
    expect(calls).toContain('discovery:false');
    el.querySelector<HTMLButtonElement>(`[aria-label="${T.navigator.aktualisieren}"]`)!.click();
    await settle(fixture, 6);
    expect(calls).toContain('discovery:true');
  });

  it('shows the discovery error', async () => {
    const { el } = await setup({ discoveryFails: true });
    expect(el.querySelector('[data-testid="k8s-types-error"]')).not.toBeNull();
  });
});
