import { TestBed } from '@angular/core/testing';
import { By } from '@angular/platform-browser';
import { create } from '@bufbuild/protobuf';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import {
  GetK8sResourceResponseSchema,
  K8sResourceService,
  type GetK8sResourceResponse,
} from '../../../gen/zenitdeck/api/v1/k8sresources_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { buttonByText, settle } from '../clusters/spec-helpers';
import { K8sExplorerApi } from './k8s-explorer-api';
import { DEFAULT_K8S_EXPLORER_SETTINGS } from './k8s-explorer-settings';
import { ResourceActions } from './resource-actions';
import { ResourceDetail, objectFacts } from './resource-detail';
import { toResourceTypes } from './resource-types';
import { SecretValues } from './secret-values';
import { apiResource, podJson } from './testing';
import { YamlPanel } from './yaml-panel';
import { TEXTE } from '../../i18n/texte';

const T = TEXTE.k8sExplorer;

function deferred<T>() {
  let resolve!: (v: T) => void;
  const promise = new Promise<T>((r) => (resolve = r));
  return { promise, resolve };
}

function makeType(overrides: Parameters<typeof apiResource>[0] = {}) {
  return toResourceTypes([apiResource(overrides)], DEFAULT_K8S_EXPLORER_SETTINGS)[0];
}

function configureDetail(opts: {
  getImpl?: () => Promise<GetK8sResourceResponse>;
  actions?: {
    scale: ReturnType<typeof vi.fn>;
    restart: ReturnType<typeof vi.fn>;
    delete: ReturnType<typeof vi.fn>;
  };
}) {
  const transport = createRouterTransport((router) =>
    router.service(K8sResourceService, {
      getResource: (req) => ({
        json: podJson(req.name),
        yaml: `metadata:\n  name: ${req.name}\n`,
        kind: 'Pod',
        resourceVersion: '1',
      }),
      listEvents: () => ({ events: [] }),
    }),
  );
  const actions = opts.actions ?? {
    scale: vi.fn(() => Promise.resolve(false)),
    restart: vi.fn(() => Promise.resolve(false)),
    delete: vi.fn(() => Promise.resolve(false)),
  };
  TestBed.configureTestingModule({
    providers: [
      { provide: CONNECT_TRANSPORT, useValue: transport },
      { provide: ResourceActions, useValue: actions },
    ],
  });
  const api = TestBed.inject(K8sExplorerApi);
  const getSpy = opts.getImpl ? vi.spyOn(api, 'get').mockImplementation(opts.getImpl) : vi.spyOn(api, 'get');
  return { api, actions, getSpy };
}

describe('objectFacts', () => {
  it('renders labels fallback and optional fields', () => {
    const facts = objectFacts(
      JSON.stringify({ spec: { replicas: 3 }, status: { phase: 'Running' } }),
      'Deployment',
      '42',
      'de-DE',
    );
    expect(facts.map((f) => f.term)).toContain(T.detail.fakten.replicas);
    expect(facts.map((f) => f.term)).toContain(T.detail.fakten.phase);
    expect(facts.find((f) => f.term === T.detail.fakten.labels)?.value).toBe(T.detail.keineLabels);
    expect(facts.find((f) => f.term === T.detail.fakten.version)?.value).toBe('42');
  });
});

describe('ResourceDetail', () => {
  afterEach(() => TestBed.resetTestingModule());

  it('ignores stale get responses after target inputs change', async () => {
    const first = deferred<GetK8sResourceResponse>();
    const second = deferred<GetK8sResourceResponse>();
    const { api } = configureDetail({});
    vi.spyOn(api, 'get').mockImplementation((_clusterId, ref) =>
      ref.name === 'pod-1' ? first.promise : second.promise,
    );

    const fixture = TestBed.createComponent(ResourceDetail);
    fixture.componentRef.setInput('clusterId', 'k1');
    fixture.componentRef.setInput('type', makeType());
    fixture.componentRef.setInput('namespace', 'default');
    fixture.componentRef.setInput('name', 'pod-1');
    fixture.detectChanges();

    fixture.componentRef.setInput('name', 'pod-2');
    fixture.detectChanges();

    second.resolve(
      create(GetK8sResourceResponseSchema, {
        json: podJson('pod-2'),
        yaml: 'metadata:\n  name: pod-2\n',
        kind: 'Pod',
        resourceVersion: '2',
      }),
    );
    await settle(fixture, 6);

    first.resolve(
      create(GetK8sResourceResponseSchema, {
        json: podJson('pod-1'),
        yaml: 'metadata:\n  name: pod-1\n',
        kind: 'Pod',
        resourceVersion: '1',
      }),
    );
    await settle(fixture, 6);

    const el = fixture.nativeElement as HTMLElement;
    expect(el.querySelector('[data-testid="code-view"]')?.textContent).toContain('name: pod-2');
    expect(el.querySelector('[data-testid="code-view"]')?.textContent).not.toContain('name: pod-1');
  });

  it('does not emit back when a stale delete finishes after target inputs change', async () => {
    const pendingDelete = deferred<boolean>();
    configureDetail({
      actions: {
        scale: vi.fn(() => Promise.resolve(false)),
        restart: vi.fn(() => Promise.resolve(false)),
        delete: vi.fn(() => pendingDelete.promise),
      },
    });
    const fixture = TestBed.createComponent(ResourceDetail);
    const back = vi.fn();
    fixture.componentInstance.back.subscribe(back);
    fixture.componentRef.setInput('clusterId', 'k1');
    fixture.componentRef.setInput('type', makeType());
    fixture.componentRef.setInput('namespace', 'default');
    fixture.componentRef.setInput('name', 'pod-1');
    await settle(fixture, 6);

    const removing = (
      fixture.componentInstance as unknown as { remove(): Promise<void> }
    ).remove();
    fixture.componentRef.setInput('name', 'pod-2');
    await settle(fixture, 4);
    pendingDelete.resolve(true);
    await removing;

    expect(back).not.toHaveBeenCalled();
  });

  it.each([
    {
      name: 'readonly user',
      canChange: false,
      canOperate: false,
      expectDelete: false,
      expectTerminal: false,
    },
    {
      name: 'operator on readonly cluster',
      canChange: false,
      canOperate: true,
      expectDelete: false,
      expectTerminal: false,
    },
    {
      name: 'operator on writable cluster',
      canChange: true,
      canOperate: true,
      expectDelete: true,
      expectTerminal: true,
    },
  ])(
    'gates pod actions and terminal tab for $name',
    async ({ canChange, canOperate, expectDelete, expectTerminal }) => {
      configureDetail({});
      const fixture = TestBed.createComponent(ResourceDetail);
      fixture.componentRef.setInput('clusterId', 'k1');
      fixture.componentRef.setInput('type', makeType());
      fixture.componentRef.setInput('namespace', 'default');
      fixture.componentRef.setInput('name', 'pod-1');
      fixture.componentRef.setInput('canChange', canChange);
      fixture.componentRef.setInput('canOperate', canOperate);
      await settle(fixture, 6);

      const el = fixture.nativeElement as HTMLElement;
      const buttons = [...el.querySelectorAll('button')].map((b) => b.textContent?.trim() ?? '');
      expect(buttons.some((b) => b.includes(T.aktionen.loeschen))).toBe(expectDelete);
      const tabLabels = [...el.querySelectorAll('[role="tab"]')].map((t) => t.textContent?.trim());
      expect(tabLabels.includes(T.detail.tabs.terminal)).toBe(expectTerminal);

      const yamlPanel = fixture.debugElement.query(By.directive(YamlPanel)).componentInstance as YamlPanel;
      expect(yamlPanel.canChange()).toBe(canChange);

      // Events, logs, and terminal stay unmounted until opened.
      expect(el.querySelector('app-k8s-object-events')).toBeNull();
      expect(el.querySelector('app-k8s-pod-logs')).toBeNull();
      expect(el.querySelector('app-k8s-pod-exec')).toBeNull();
    },
  );

  it('shows masked badge and passes canOperate to SecretValues on readonly clusters', async () => {
    configureDetail({
      getImpl: async () =>
        create(GetK8sResourceResponseSchema, {
          json: JSON.stringify({ kind: 'Secret', metadata: { name: 'db', namespace: 'default' } }),
          yaml: 'kind: Secret\n',
          kind: 'Secret',
          masked: true,
          secretKeys: ['password'],
        }),
    });
    const fixture = TestBed.createComponent(ResourceDetail);
    fixture.componentRef.setInput('clusterId', 'k1');
    fixture.componentRef.setInput('type', makeType({ resource: 'secrets', kind: 'Secret', subresources: [] }));
    fixture.componentRef.setInput('namespace', 'default');
    fixture.componentRef.setInput('name', 'db');
    fixture.componentRef.setInput('canChange', false);
    fixture.componentRef.setInput('canOperate', true);
    await settle(fixture, 6);

    const el = fixture.nativeElement as HTMLElement;
    expect(el.textContent).toContain(T.liste.maskiert);
    const valuesTab = [...el.querySelectorAll<HTMLButtonElement>('[role="tab"]')].find(
      (t) => t.textContent?.trim() === T.detail.tabs.werte,
    )!;
    valuesTab.click();
    await settle(fixture, 4);
    const values = fixture.debugElement.query(By.directive(SecretValues)).componentInstance as SecretValues;
    expect(values.canReveal()).toBe(true);
    expect(values.keys()).toEqual(['password']);
  });

  it('shows load error alert and reloads on retry click', async () => {
    const { getSpy } = configureDetail({});
    getSpy
      .mockRejectedValueOnce(new ConnectError('offline', Code.Unavailable))
      .mockResolvedValueOnce(
        create(GetK8sResourceResponseSchema, {
          json: podJson('pod-1'),
          yaml: 'metadata:\n  name: pod-1\n',
          kind: 'Pod',
        }),
      );
    const fixture = TestBed.createComponent(ResourceDetail);
    fixture.componentRef.setInput('clusterId', 'k1');
    fixture.componentRef.setInput('type', makeType());
    fixture.componentRef.setInput('namespace', 'default');
    fixture.componentRef.setInput('name', 'pod-1');
    await settle(fixture, 6);

    const el = fixture.nativeElement as HTMLElement;
    expect(el.querySelector('[data-testid="k8s-detail-error"]')?.textContent).toContain(
      T.fehler.offline,
    );
    buttonByText(el, T.erneutLaden).click();
    await settle(fixture, 6);
    expect(getSpy).toHaveBeenCalledTimes(2);
    expect(el.querySelector('[data-testid="k8s-detail-error"]')).toBeNull();
    expect(el.querySelector('[data-testid="code-view"]')?.textContent).toContain('name: pod-1');
  });

  it('reloads after scale or restart and emits back after delete on deployments', async () => {
    const actions = {
      scale: vi.fn(() => Promise.resolve(true)),
      restart: vi.fn(() => Promise.resolve(true)),
      delete: vi.fn(() => Promise.resolve(true)),
    };
    const { getSpy } = configureDetail({ actions });
    const fixture = TestBed.createComponent(ResourceDetail);
    const back = vi.fn();
    fixture.componentInstance.back.subscribe(back);
    fixture.componentRef.setInput('clusterId', 'k1');
    fixture.componentRef.setInput(
      'type',
      makeType({
        group: 'apps',
        resource: 'deployments',
        kind: 'Deployment',
        subresources: ['scale', 'status'],
      }),
    );
    fixture.componentRef.setInput('namespace', 'prod');
    fixture.componentRef.setInput('name', 'api');
    fixture.componentRef.setInput('canChange', true);
    fixture.componentRef.setInput('canOperate', true);
    await settle(fixture, 6);
    const initialGets = getSpy.mock.calls.length;

    const el = fixture.nativeElement as HTMLElement;
    buttonByText(el, T.aktionen.skalieren).click();
    await settle(fixture, 4);
    expect(actions.scale).toHaveBeenCalledTimes(1);
    expect(getSpy.mock.calls.length).toBeGreaterThan(initialGets);

    const afterScale = getSpy.mock.calls.length;
    buttonByText(el, T.aktionen.neustart).click();
    await settle(fixture, 4);
    expect(actions.restart).toHaveBeenCalledTimes(1);
    expect(getSpy.mock.calls.length).toBeGreaterThan(afterScale);

    buttonByText(el, T.aktionen.loeschen).click();
    await settle(fixture, 4);
    expect(actions.delete).toHaveBeenCalledTimes(1);
    expect(back).toHaveBeenCalledTimes(1);
  });
});
