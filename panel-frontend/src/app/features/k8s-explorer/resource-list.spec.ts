import { TestBed } from '@angular/core/testing';
import { create } from '@bufbuild/protobuf';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import {
  K8sResourceService,
  K8sTableColumnSchema,
  K8sWatchEventType,
  ListK8sResourcesResponseSchema,
  type ListK8sResourcesResponse,
} from '../../../gen/zenitdeck/api/v1/k8sresources_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { buttonByText, settle, typeInto } from '../clusters/spec-helpers';
import { K8sExplorerApi, type ListOptions } from './k8s-explorer-api';
import { DEFAULT_K8S_EXPLORER_SETTINGS } from './k8s-explorer-settings';
import { ResourceActions } from './resource-actions';
import { ResourceList, modeView, viewColumns } from './resource-list';
import { toResourceTypes } from './resource-types';
import { parseReplicas } from './scale-dialog';
import type { TableMode } from './resource-table';
import { apiResource, podJson } from './testing';
import { TEXTE } from '../../i18n/texte';

const T = TEXTE.k8sExplorer;

const col = (name: string, extra: { type?: string; format?: string; priority?: number } = {}) =>
  create(K8sTableColumnSchema, { name, type: 'string', ...extra });

describe('viewColumns', () => {
  const server = [
    col('Name', { format: 'name' }),
    col('Ready'),
    col('IP', { priority: 1 }),
    col('Age', { type: 'date' }),
  ];
  it.each([
    {
      name: 'namespaced across all namespaces adds the namespace column',
      namespaced: true,
      all: true,
      expected: ['name', 'namespace', 'text', 'age'],
    },
    { name: 'one namespace', namespaced: true, all: false, expected: ['name', 'text', 'age'] },
    { name: 'cluster scoped', namespaced: false, all: true, expected: ['name', 'text', 'age'] },
  ])('$name', ({ namespaced, all, expected }) => {
    const cols = viewColumns(server, namespaced, all);
    expect(cols.map((c) => c.kind)).toEqual(expected);
    expect(cols.at(-1)?.label).toBe(T.liste.alterSpalte);
  });

  it('falls back to a name column when the server sends none', () => {
    expect(viewColumns([], false, false)).toEqual([{ label: 'Name', index: -2, kind: 'name' }]);
  });
});

describe('modeView', () => {
  it.each<{ mode: TableMode; badge: string }>([
    { mode: 'loading', badge: 'neutral' },
    { mode: 'syncing', badge: 'info' },
    { mode: 'live', badge: 'success' },
    { mode: 'reconnecting', badge: 'warning' },
    { mode: 'polling', badge: 'info' },
    { mode: 'failed', badge: 'danger' },
    { mode: 'stopped', badge: 'neutral' },
  ])('$mode', ({ mode, badge }) => {
    expect(modeView(mode).badge).toBe(badge);
  });
});

describe('parseReplicas', () => {
  it.each([
    { text: '0', expected: 0 },
    { text: ' 3 ', expected: 3 },
    { text: '1000', expected: 1000 },
    { text: '1001', expected: undefined },
    { text: '-1', expected: undefined },
    { text: '2.5', expected: undefined },
    { text: '', expected: undefined },
  ])('"$text"', ({ text, expected }) => {
    expect(parseReplicas(text, 1000)).toBe(expected);
  });
});

function listRes(
  names: string[],
  opts: { continueToken?: string; masked?: boolean } = {},
): ListK8sResourcesResponse {
  return create(ListK8sResourcesResponseSchema, {
    columns: [
      { name: 'Name', type: 'string', format: 'name' },
      { name: 'Status', type: 'string' },
    ],
    items: names.map((n) => ({
      name: n,
      namespace: 'default',
      uid: `u-${n}`,
      object: podJson(n),
      cells: [n, 'Running'],
    })),
    continueToken: opts.continueToken ?? '',
    masked: opts.masked ?? false,
  });
}

function makeType(overrides: Parameters<typeof apiResource>[0] = {}) {
  return toResourceTypes([apiResource(overrides)], DEFAULT_K8S_EXPLORER_SETTINGS)[0];
}

describe('ResourceList', () => {
  afterEach(() => TestBed.resetTestingModule());

  function configure() {
    const watchSignals: AbortSignal[] = [];
    const listCalls: { namespace: string; options: ListOptions }[] = [];
    const transport = createRouterTransport((router) =>
      router.service(K8sResourceService, {
        listResources: () => ({ items: [] }),
        async *watchResources(_req, ctx) {
          watchSignals.push(ctx.signal);
          yield { type: K8sWatchEventType.SYNCED };
          await new Promise<void>((resolve) => ctx.signal.addEventListener('abort', () => resolve()));
        },
      }),
    );
    const actions = {
      scale: vi.fn(() => Promise.resolve(true)),
      restart: vi.fn(() => Promise.resolve(true)),
      delete: vi.fn(() => Promise.resolve(true)),
    };
    TestBed.configureTestingModule({
      providers: [
        { provide: CONNECT_TRANSPORT, useValue: transport },
        { provide: ResourceActions, useValue: actions },
      ],
    });
    const api = TestBed.inject(K8sExplorerApi);
    const listSpy = vi.spyOn(api, 'list').mockImplementation(async (_c, _gvr, options) => {
      listCalls.push({ namespace: options.namespace, options });
      return listRes(['web-1']);
    });
    const watchSpy = vi.spyOn(api, 'watch').mockImplementation((_c, _gvr, _ns, _sel, signal) => {
      watchSignals.push(signal);
      return (async function* () {
        yield {
          type: K8sWatchEventType.ADDED,
          name: 'web-1',
          namespace: 'default',
          uid: 'u-web-1',
          object: podJson('web-1'),
        } as never;
        yield { type: K8sWatchEventType.SYNCED } as never;
        await new Promise<void>((resolve) => signal.addEventListener('abort', () => resolve()));
      })();
    });
    return { api, listSpy, watchSpy, watchSignals, listCalls, actions };
  }

  it('shows empty state when no objects match and masked note for masked lists', async () => {
    const { listSpy, watchSpy } = configure();
    listSpy.mockResolvedValue(listRes([], { masked: true }));
    watchSpy.mockImplementation((_c, _gvr, _ns, _sel, signal) =>
      (async function* () {
        yield { type: K8sWatchEventType.SYNCED } as never;
        await new Promise<void>((resolve) => signal.addEventListener('abort', () => resolve()));
      })(),
    );

    const fixture = TestBed.createComponent(ResourceList);
    fixture.componentRef.setInput('clusterId', 'k1');
    fixture.componentRef.setInput('type', makeType());
    await settle(fixture, 6);

    const el = fixture.nativeElement as HTMLElement;
    expect(el.querySelector('z-empty-state')?.textContent).toContain(T.liste.leerTitel('Pod'));
    expect(el.textContent).toContain(T.liste.maskiert);
    fixture.destroy();
  });

  it('shows error alert on refused list and retries on button click', async () => {
    const { listSpy } = configure();
    listSpy
      .mockRejectedValueOnce(new ConnectError('forbidden', Code.PermissionDenied))
      .mockResolvedValueOnce(listRes(['web-1']));

    const fixture = TestBed.createComponent(ResourceList);
    fixture.componentRef.setInput('clusterId', 'k1');
    fixture.componentRef.setInput('type', makeType());
    await settle(fixture, 6);

    const el = fixture.nativeElement as HTMLElement;
    expect(el.querySelector('[data-testid="k8s-list-error"]')?.textContent).toContain(
      T.fehler.keineBerechtigung,
    );
    expect(el.querySelector('[data-testid="k8s-table-mode"]')?.textContent?.trim()).toBe(
      T.zustand.fehler,
    );

    buttonByText(el, T.erneutLaden).click();
    await settle(fixture, 6);
    expect(el.querySelector('[data-testid="k8s-list-error"]')).toBeNull();
    expect(el.querySelectorAll('[data-testid="k8s-resource-row"]')).toHaveLength(1);
    fixture.destroy();
  });

  it('validates label selector and restarts list/watch with trimmed selector', async () => {
    const { listCalls, watchSignals } = configure();
    const fixture = TestBed.createComponent(ResourceList);
    fixture.componentRef.setInput('clusterId', 'k1');
    fixture.componentRef.setInput('type', makeType());
    await settle(fixture, 6);

    const el = fixture.nativeElement as HTMLElement;
    const input = el.querySelector<HTMLInputElement>('input[type="search"]')!;
    const applyBtn = buttonByText(el, T.liste.anwenden);

    typeInto(input, 'app=web;drop');
    await settle(fixture, 2);
    expect(input.getAttribute('aria-invalid')).toBe('true');
    expect(applyBtn.disabled).toBe(true);

    typeInto(input, '  app=web  ');
    await settle(fixture, 2);
    expect(input.getAttribute('aria-invalid')).toBeNull();
    expect(applyBtn.disabled).toBe(false);

    applyBtn.click();
    await settle(fixture, 6);
    expect(watchSignals[0].aborted).toBe(true);
    expect(listCalls.at(-1)?.options.labelSelector).toBe('app=web');
    fixture.destroy();
  });

  it('loads additional pages via continueToken button', async () => {
    const { listSpy } = configure();
    listSpy
      .mockResolvedValueOnce(listRes(['web-1'], { continueToken: 'next-tok' }))
      .mockResolvedValueOnce(listRes(['web-2']));

    const fixture = TestBed.createComponent(ResourceList);
    fixture.componentRef.setInput('clusterId', 'k1');
    fixture.componentRef.setInput('type', makeType());
    await settle(fixture, 6);

    const el = fixture.nativeElement as HTMLElement;
    expect(el.textContent).toContain(T.liste.unvollstaendig);
    buttonByText(el, T.liste.mehrLaden).click();
    await settle(fixture, 6);

    expect(listSpy).toHaveBeenCalledWith(
      'k1',
      expect.anything(),
      expect.objectContaining({ continueToken: 'next-tok' }),
      expect.anything(),
    );
    expect(el.querySelectorAll('[data-testid="k8s-resource-row"]')).toHaveLength(2);
    expect(el.textContent).not.toContain(T.liste.unvollstaendig);
    fixture.destroy();
  });

  it('clears namespace for cluster-scoped types and aborts watch on destroy', async () => {
    const { listCalls, watchSignals } = configure();
    const removeSpy = vi.spyOn(document, 'removeEventListener');
    const fixture = TestBed.createComponent(ResourceList);
    fixture.componentRef.setInput('clusterId', 'k1');
    fixture.componentRef.setInput(
      'type',
      makeType({ resource: 'namespaces', kind: 'Namespace', namespaced: false }),
    );
    fixture.componentRef.setInput('namespace', 'ignored');
    await settle(fixture, 6);

    expect(listCalls[0].namespace).toBe('');
    expect(watchSignals[0].aborted).toBe(false);

    fixture.destroy();
    expect(watchSignals[0].aborted).toBe(true);
    expect(removeSpy).toHaveBeenCalledWith('visibilitychange', expect.any(Function));
    removeSpy.mockRestore();
  });

  it('emits open when row name button is clicked and hides write actions when canChange is false', async () => {
    configure();
    const fixture = TestBed.createComponent(ResourceList);
    const opened: unknown[] = [];
    fixture.componentInstance.open.subscribe((o) => opened.push(o));
    fixture.componentRef.setInput('clusterId', 'k1');
    fixture.componentRef.setInput('type', makeType());
    fixture.componentRef.setInput('canChange', false);
    await settle(fixture, 6);

    const el = fixture.nativeElement as HTMLElement;
    el.querySelector<HTMLButtonElement>(`[aria-label="${T.liste.oeffnen('web-1')}"]`)!.click();
    expect(opened).toEqual([{ namespace: 'default', name: 'web-1' }]);

    el.querySelector<HTMLButtonElement>(`[aria-label="${T.liste.weitereAktionen('web-1')}"]`)!.click();
    await settle(fixture, 2);
    const menuText = document.body.querySelector('z-menu')?.textContent ?? '';
    expect(menuText).toContain(T.aktionen.details);
    expect(menuText).not.toContain(T.aktionen.loeschen);
    fixture.destroy();
  });
});
