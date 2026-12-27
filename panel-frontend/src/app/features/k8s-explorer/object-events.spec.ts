import { TestBed } from '@angular/core/testing';
import { create, type MessageInitShape } from '@bufbuild/protobuf';
import { timestampFromDate } from '@bufbuild/protobuf/wkt';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import {
  K8sEventSchema,
  K8sResourceService,
  type K8sEvent,
} from '../../../gen/zenitdeck/api/v1/k8sresources_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { buttonByText, settle } from '../clusters/spec-helpers';
import { K8sExplorerApi } from './k8s-explorer-api';
import { ObjectEvents, toEventRows } from './object-events';
import { TEXTE } from '../../i18n/texte';

const T = TEXTE.k8sExplorer;

function deferred<T>() {
  let resolve!: (v: T) => void;
  let reject!: (err: unknown) => void;
  const promise = new Promise<T>((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

function makeEvent(overrides: MessageInitShape<typeof K8sEventSchema> = {}): K8sEvent {
  return create(K8sEventSchema, {
    type: 'Normal',
    reason: 'Pulled',
    message: 'Container image already present',
    count: 2,
    lastSeen: timestampFromDate(new Date('2026-12-07T11:30:00Z')),
    source: 'kubelet',
    ...overrides,
  } as MessageInitShape<typeof K8sEventSchema>);
}

describe('toEventRows', () => {
  it('maps event types, clamps count, falls back from lastSeen to firstSeen to unknown', () => {
    const rows = toEventRows(
      [
        makeEvent({ type: 'Warning', reason: 'BackOff', count: 0 }),
        makeEvent({
          type: 'Normal',
          lastSeen: undefined,
          firstSeen: timestampFromDate(new Date('2026-12-07T10:00:00Z')),
          count: -5,
        }),
        makeEvent({
          type: 'CustomType',
          lastSeen: undefined,
          firstSeen: undefined,
          message: '<b>raw</b>',
          source: 'ctrl',
        }),
      ],
      'de-DE',
    );
    expect(rows[0]).toMatchObject({
      type: T.ereignisse.typen['Warning'],
      badge: 'warning',
      reason: 'BackOff',
      count: 1,
    });
    expect(rows[1]).toMatchObject({
      type: T.ereignisse.typen['Normal'],
      badge: 'neutral',
      count: 1,
    });
    expect(rows[1].lastSeen).not.toBe(T.unbekannt);
    expect(rows[2]).toMatchObject({
      type: 'CustomType',
      badge: 'neutral',
      lastSeen: T.unbekannt,
      message: '<b>raw</b>',
      source: 'ctrl',
    });
  });
});

describe('ObjectEvents', () => {
  afterEach(() => TestBed.resetTestingModule());

  function configure() {
    const transport = createRouterTransport((router) =>
      router.service(K8sResourceService, {
        listEvents: () => ({ events: [] }),
      }),
    );
    TestBed.configureTestingModule({
      providers: [{ provide: CONNECT_TRANSPORT, useValue: transport }],
    });
    const api = TestBed.inject(K8sExplorerApi);
    return { api };
  }

  function createFixture() {
    const fixture = TestBed.createComponent(ObjectEvents);
    fixture.componentRef.setInput('clusterId', 'k1');
    fixture.componentRef.setInput('namespace', 'default');
    fixture.componentRef.setInput('kind', 'Pod');
    fixture.componentRef.setInput('name', 'web-1');
    fixture.componentRef.setInput('uid', 'u1');
    return fixture;
  }

  it('shows a skeleton while loading, then renders rows safely as text', async () => {
    const pending = deferred<K8sEvent[]>();
    const { api } = configure();
    vi.spyOn(api, 'events').mockReturnValue(pending.promise);

    const fixture = createFixture();
    fixture.detectChanges();
    const el = fixture.nativeElement as HTMLElement;
    expect(el.querySelector('z-skeleton')).not.toBeNull();

    pending.resolve([
      makeEvent({ type: 'Warning', reason: 'Failed', message: '<b>boom</b>', source: 'kubelet' }),
    ]);
    await settle(fixture);

    const rows = el.querySelectorAll('[data-testid="k8s-event-row"]');
    expect(rows).toHaveLength(1);
    expect(rows[0].textContent).toContain('<b>boom</b>');
    expect(rows[0].querySelector('b')).toBeNull();
    expect(rows[0].textContent).toContain('Failed');
    expect(rows[0].textContent).toContain('kubelet');
  });

  it('shows an empty state when no events exist', async () => {
    const { api } = configure();
    vi.spyOn(api, 'events').mockResolvedValue([]);

    const fixture = createFixture();
    await settle(fixture);
    const el = fixture.nativeElement as HTMLElement;
    expect(el.querySelector('z-empty-state')?.textContent).toContain(T.ereignisse.leer);
  });

  it('shows an error alert and reloads on retry click', async () => {
    const { api } = configure();
    const spy = vi
      .spyOn(api, 'events')
      .mockRejectedValueOnce(new ConnectError('offline', Code.Unavailable))
      .mockResolvedValueOnce([makeEvent({ reason: 'Started' })]);

    const fixture = createFixture();
    await settle(fixture);
    const el = fixture.nativeElement as HTMLElement;
    expect(el.querySelector('z-alert')?.textContent).toContain(T.ereignisse.ladeFehler);
    expect(el.querySelector('z-alert')?.textContent).toContain(T.fehler.offline);

    buttonByText(el, T.erneutLaden).click();
    await settle(fixture);

    expect(spy).toHaveBeenCalledTimes(2);
    expect(el.querySelectorAll('[data-testid="k8s-event-row"]')).toHaveLength(1);
    expect(el.textContent).toContain('Started');
  });

  it('aborts in-flight request when target inputs change or component is destroyed', async () => {
    const { api } = configure();
    const signals: (AbortSignal | undefined)[] = [];
    const first = deferred<K8sEvent[]>();
    const second = deferred<K8sEvent[]>();
    vi.spyOn(api, 'events').mockImplementation((_c, involved, signal) => {
      signals.push(signal);
      return involved.name === 'web-1' ? first.promise : second.promise;
    });

    const fixture = createFixture();
    fixture.detectChanges();
    expect(signals).toHaveLength(1);
    expect(signals[0]?.aborted).toBe(false);

    fixture.componentRef.setInput('name', 'web-2');
    fixture.detectChanges();
    expect(signals[0]?.aborted).toBe(true);
    expect(signals).toHaveLength(2);
    expect(signals[1]?.aborted).toBe(false);

    fixture.destroy();
    expect(signals[1]?.aborted).toBe(true);

    first.resolve([makeEvent({ reason: 'Stale' })]);
    second.resolve([makeEvent({ reason: 'AfterDestroy' })]);
  });
});
