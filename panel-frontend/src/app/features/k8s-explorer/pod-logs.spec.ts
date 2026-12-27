import { TestBed } from '@angular/core/testing';
import { create } from '@bufbuild/protobuf';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import {
  K8sPodLogChunkSchema,
  K8sResourceService,
  type K8sPodLogChunk,
} from '../../../gen/zenitdeck/api/v1/k8sresources_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { buttonByText, settle, typeInto } from '../clusters/spec-helpers';
import { K8sExplorerApi, type LogOptions } from './k8s-explorer-api';
import { DEFAULT_K8S_EXPLORER_SETTINGS, K8S_EXPLORER_SETTINGS } from './k8s-explorer-settings';
import type { PodContainer } from './object-view';
import { PodLogs } from './pod-logs';
import { TEXTE } from '../../i18n/texte';

const T = TEXTE.k8sExplorer.logs;

function chunk(data: string, truncated = false): K8sPodLogChunk {
  return create(K8sPodLogChunkSchema, { data, truncated });
}

class FakeLogStream {
  private readonly queue: (K8sPodLogChunk | Error | null)[] = [];
  private wake: (() => void) | undefined;

  push(item: K8sPodLogChunk | Error | null): void {
    this.queue.push(item);
    this.wake?.();
  }

  async *iterate(signal: AbortSignal): AsyncIterable<K8sPodLogChunk> {
    while (!signal.aborted) {
      const item = this.queue.shift();
      if (item === undefined) {
        await new Promise<void>((resolve) => {
          this.wake = resolve;
          signal.addEventListener('abort', () => resolve(), { once: true });
        });
        continue;
      }
      if (item === null) {
        return;
      }
      if (item instanceof Error) {
        throw item;
      }
      yield item;
    }
  }
}

function setup(
  opts: {
    containers?: PodContainer[];
    maxLines?: number;
  } = {},
) {
  const streams: FakeLogStream[] = [];
  const calls: { options: LogOptions; signal: AbortSignal }[] = [];
  const transport = createRouterTransport((router) =>
    router.service(K8sResourceService, {
      async *getPodLogs() {
        yield chunk('');
      },
    }),
  );
  TestBed.configureTestingModule({
    providers: [
      { provide: CONNECT_TRANSPORT, useValue: transport },
      {
        provide: K8S_EXPLORER_SETTINGS,
        useValue: {
          ...DEFAULT_K8S_EXPLORER_SETTINGS,
          logs: {
            ...DEFAULT_K8S_EXPLORER_SETTINGS.logs,
            maxLines: opts.maxLines ?? DEFAULT_K8S_EXPLORER_SETTINGS.logs.maxLines,
          },
        },
      },
    ],
  });
  const api = TestBed.inject(K8sExplorerApi);
  vi.spyOn(api, 'logs').mockImplementation((_clusterId, options, signal) => {
    const s = new FakeLogStream();
    streams.push(s);
    calls.push({ options, signal });
    return s.iterate(signal);
  });

  const fixture = TestBed.createComponent(PodLogs);
  fixture.componentRef.setInput('clusterId', 'k1');
  fixture.componentRef.setInput('namespace', 'default');
  fixture.componentRef.setInput('pod', 'web-1');
  fixture.componentRef.setInput(
    'containers',
    opts.containers ?? [
      { name: 'app', kind: 'main' },
      { name: 'sidecar', kind: 'main' },
    ],
  );
  fixture.detectChanges();
  return { fixture, el: fixture.nativeElement as HTMLElement, streams, calls };
}

describe('PodLogs', () => {
  afterEach(() => TestBed.resetTestingModule());

  it('shows a placeholder message when the pod has no containers', () => {
    const { el } = setup({ containers: [] });
    expect(el.textContent).toContain(T.keineContainer);
    expect(el.querySelector('form')).toBeNull();
    expect(el.querySelector('app-ph-log-viewer')).toBeNull();
  });

  it('streams chunks, joins partial lines, flushes trailing rest, and shows truncation', async () => {
    const { fixture, el, streams, calls } = setup();
    const startPromise = fixture.componentInstance.start();
    await settle(fixture, 2);

    expect(calls).toHaveLength(1);
    expect(calls[0].options).toEqual({
      namespace: 'default',
      pod: 'web-1',
      container: 'app',
      follow: true,
      tailLines: DEFAULT_K8S_EXPLORER_SETTINGS.logs.tailLines,
      timestamps: true,
      previous: false,
    });
    expect(el.querySelector('[data-testid="k8s-logs-state"]')?.textContent?.trim()).toBe(T.laeuft);

    streams[0].push(chunk('2026-12-07T10:00:00Z first\nsec'));
    await settle(fixture, 2);
    expect(el.querySelectorAll('[data-testid="log-line"]')).toHaveLength(1);

    streams[0].push(chunk('ond\nlast-without-newline', true));
    streams[0].push(null);
    await startPromise;
    await settle(fixture, 2);

    const lines = [...el.querySelectorAll('[data-testid="log-line"] .ph-log__msg')].map((n) =>
      n.textContent?.trim(),
    );
    expect(lines).toEqual(['first', 'second', 'last-without-newline']);
    expect(el.querySelector('[data-testid="k8s-logs-state"]')?.textContent?.trim()).toBe(T.beendet);
    expect(el.textContent).toContain(T.gekappt);
    expect(el.textContent).toContain(T.zeilenAnzahl(3));
  });

  it('caps buffered lines to settings.logs.maxLines', async () => {
    const { fixture, el, streams } = setup({ maxLines: 2 });
    const startPromise = fixture.componentInstance.start();
    await settle(fixture, 2);

    streams[0].push(chunk('one\ntwo\nthree\nfour\n'));
    streams[0].push(null);
    await startPromise;
    await settle(fixture, 2);

    const lines = [...el.querySelectorAll('[data-testid="log-line"] .ph-log__msg')].map((n) =>
      n.textContent?.trim(),
    );
    expect(lines).toEqual(['three', 'four']);
  });

  it('disables follow when previous container logs are requested', async () => {
    const { fixture, el, streams, calls } = setup();
    typeInto(el.querySelector<HTMLSelectElement>('#k8s-logs-container')!, 'sidecar');
    typeInto(el.querySelector<HTMLSelectElement>('#k8s-logs-tail')!, '100');
    const checks = el.querySelectorAll<HTMLInputElement>('input[type="checkbox"]');
    checks[1].click();
    await settle(fixture, 2);

    const startPromise = fixture.componentInstance.start();
    await settle(fixture, 2);

    expect(calls[0].options).toMatchObject({
      container: 'sidecar',
      tailLines: 100,
      previous: true,
      follow: false,
      timestamps: true,
    });
    streams[0].push(null);
    await startPromise;
  });

  it('stops a streaming log without discarding lines and aborts the stream', async () => {
    const { fixture, el, streams, calls } = setup();
    const startPromise = fixture.componentInstance.start();
    await settle(fixture, 2);

    streams[0].push(chunk('hello\n'));
    await settle(fixture, 2);
    buttonByText(el, T.anhalten).click();
    await startPromise;
    await settle(fixture, 2);

    expect(calls[0].signal.aborted).toBe(true);
    expect(el.querySelector('[data-testid="k8s-logs-state"]')?.textContent?.trim()).toBe(T.beendet);
    expect(el.querySelectorAll('[data-testid="log-line"]')).toHaveLength(1);
    expect(el.querySelector('z-alert')).toBeNull();
  });

  it('aborts the previous stream when restarted and resets previous error and truncation', async () => {
    const { fixture, el, streams, calls } = setup();
    const first = fixture.componentInstance.start();
    await settle(fixture, 2);
    streams[0].push(chunk('old\n', true));
    await settle(fixture, 2);
    expect(el.textContent).toContain(T.gekappt);

    const second = fixture.componentInstance.start();
    await first;
    await settle(fixture, 2);
    expect(calls[0].signal.aborted).toBe(true);
    expect(calls[1].signal.aborted).toBe(false);
    expect(el.textContent).not.toContain(T.gekappt);
    expect(el.querySelectorAll('[data-testid="log-line"]')).toHaveLength(0);

    streams[1].push(chunk('fresh\n'));
    streams[1].push(null);
    await second;
    await settle(fixture, 2);
    const lines = [...el.querySelectorAll('[data-testid="log-line"] .ph-log__msg')].map((n) =>
      n.textContent?.trim(),
    );
    expect(lines).toEqual(['fresh']);
  });

  it('displays an error alert when the stream fails without being aborted', async () => {
    const { fixture, el, streams } = setup();
    const startPromise = fixture.componentInstance.start();
    await settle(fixture, 2);

    streams[0].push(new ConnectError('container creating', Code.FailedPrecondition));
    await startPromise;
    await settle(fixture, 2);

    expect(el.querySelector('z-alert')?.textContent).toContain(T.ladeFehler);
    expect(el.querySelector('z-alert')?.textContent).toContain('container creating');
    expect(el.querySelector('[data-testid="k8s-logs-state"]')).toBeNull();
  });

  it('aborts the active stream on destroy', async () => {
    const { fixture, calls } = setup();
    const startPromise = fixture.componentInstance.start();
    await settle(fixture, 2);

    expect(calls[0].signal.aborted).toBe(false);
    fixture.destroy();
    await startPromise;
    expect(calls[0].signal.aborted).toBe(true);
  });

  it('updates selected container when containers input changes', async () => {
    const { fixture, el, streams, calls } = setup();
    fixture.componentRef.setInput('containers', [{ name: 'ephem', kind: 'ephemeral' }]);
    await settle(fixture, 2);
    expect(el.querySelector<HTMLSelectElement>('#k8s-logs-container')?.value).toBe('ephem');

    const startPromise = fixture.componentInstance.start();
    await settle(fixture, 2);
    expect(calls[0].options.container).toBe('ephem');
    streams[0].push(null);
    await startPromise;
  });
});
