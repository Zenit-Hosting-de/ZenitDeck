import { TestBed, type ComponentFixture } from '@angular/core/testing';
import { provideRouter } from '@angular/router';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import { RolloutService, RolloutStatus, type Rollout } from '../../../gen/zenitdeck/api/v1/clusters_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { RolloutList, toRolloutRows } from './rollout-list';
import { ACTIVE_STATUSES, FINAL_STATUSES } from './rollout-view';
import { DEFAULT_ROLLOUTS_SETTINGS, ROLLOUTS_SETTINGS } from './rollouts-settings';
import { testRollout } from './testing';
import { TEXTE } from '../../i18n/texte';

const T = TEXTE.rollouts;

interface ListResponse {
  rollouts: Rollout[];
  nextPageToken?: string;
}

interface SetupOptions {
  clusterId?: string;
  listRefreshMs?: number;
  deferSettle?: boolean;
  handler?: (req: { clusterId: string; statuses: number[]; pageToken: string }) =>
    | ListResponse
    | Promise<ListResponse>;
}

async function setup(options: SetupOptions = {}) {
  const requests: { clusterId: string; statuses: number[]; pageToken: string }[] = [];
  const transport = createRouterTransport((router) =>
    router.service(RolloutService, {
      listRollouts: (req) => {
        const entry = {
          clusterId: req.clusterId,
          statuses: [...req.statuses],
          pageToken: req.pageToken,
        };
        requests.push(entry);
        if (options.handler) {
          return options.handler(entry);
        }
        if (req.pageToken === 'p2') {
          return { rollouts: [testRollout({ id: 'ro-3', name: 'drei' })], nextPageToken: '' };
        }
        if (req.statuses.length > 0) {
          return { rollouts: [] };
        }
        return {
          rollouts: [
            testRollout(),
            testRollout({ id: 'ro-2', name: '', status: RolloutStatus.FAILED, stepsFailed: 1 }),
          ],
          nextPageToken: 'p2',
        };
      },
    }),
  );
  TestBed.configureTestingModule({
    providers: [
      provideRouter([]),
      { provide: CONNECT_TRANSPORT, useValue: transport },
      {
        provide: ROLLOUTS_SETTINGS,
        useValue: { ...DEFAULT_ROLLOUTS_SETTINGS, listRefreshMs: options.listRefreshMs ?? 0 },
      },
    ],
  });
  const fixture = TestBed.createComponent(RolloutList);
  fixture.componentRef.setInput('clusterId', options.clusterId ?? '');
  if (options.deferSettle) {
    fixture.detectChanges();
    await new Promise((r) => setTimeout(r, 0));
    fixture.detectChanges();
  } else {
    await settle(fixture);
  }
  return { fixture, el: fixture.nativeElement as HTMLElement, requests };
}

async function settle(fixture: ComponentFixture<unknown>): Promise<void> {
  for (let i = 0; i < 3; i++) {
    await fixture.whenStable();
    fixture.detectChanges();
  }
}

const names = (el: HTMLElement) =>
  [...el.querySelectorAll('[data-testid="rollout-row"] a')].map((a) => a.textContent?.trim());
const button = (el: HTMLElement, text: string) =>
  [...el.querySelectorAll('button')].find((b) => b.textContent?.trim() === text)!;

describe('toRolloutRows', () => {
  it('prepares rows and handles missing createdAt', () => {
    const [row, noDate] = toRolloutRows(
      [testRollout(), testRollout({ id: 'ro-x', createdAt: undefined })],
      'de-DE',
    );
    expect(row).toMatchObject({
      id: 'ro-1',
      name: 'web angleichen',
      kind: T.art['angleichen'],
      action: T.aktion.angleichen(0),
      createdBy: 'ada',
    });
    expect(row.status.text).toBe(T.status.laeuft);
    expect(row.createdText).toContain('07.12.2026');
    expect(noDate.createdText).toBe('–');
    expect(noDate.createdIso).toBe('');
  });
});

describe('RolloutList', () => {
  it('shows skeleton rows while loading and then renders the table', async () => {
    let resolveLoad!: (res: ListResponse) => void;
    const { fixture, el } = await setup({
      deferSettle: true,
      handler: () =>
        new Promise<ListResponse>((resolve) => {
          resolveLoad = resolve;
        }),
    });
    expect(el.querySelectorAll('z-skeleton').length).toBeGreaterThan(0);
    expect(el.querySelector(`[aria-label="${T.laedt}"]`)).not.toBeNull();

    resolveLoad({ rollouts: [testRollout({ name: 'Geladen' })], nextPageToken: '' });
    await settle(fixture);
    expect(el.querySelectorAll('z-skeleton')).toHaveLength(0);
    expect(names(el)).toEqual(['Geladen']);
  });

  it('shows the empty state when there are no rollouts', async () => {
    const { el } = await setup({ handler: () => ({ rollouts: [], nextPageToken: '' }) });
    expect(el.textContent).toContain(T.leerTitel);
    expect(el.textContent).not.toContain(T.filterZuruecksetzen);
  });

  it('shows an error alert on load failure and recovers on retry', async () => {
    let shouldFail = true;
    const { fixture, el, requests } = await setup({
      handler: () => {
        if (shouldFail) {
          throw new ConnectError('panel down', Code.Unavailable);
        }
        return { rollouts: [testRollout({ name: 'Wieder da' })], nextPageToken: '' };
      },
    });
    expect(el.textContent).toContain(T.ladeFehlerTitel);
    expect(el.textContent).toContain(T.fehler.offline);

    shouldFail = false;
    button(el, T.erneutLaden).click();
    await settle(fixture);
    expect(requests).toHaveLength(2);
    expect(el.textContent).not.toContain(T.ladeFehlerTitel);
    expect(names(el)).toEqual(['Wieder da']);
  });

  it('lists rollouts of a cluster, loads more, and clears extra pages on reload or cluster change', async () => {
    const { fixture, el, requests } = await setup({ clusterId: 'c1' });
    expect(requests[0]).toEqual({ clusterId: 'c1', statuses: [], pageToken: '' });
    expect(names(el)).toEqual(['web angleichen', T.ohneName('ro-2')]);
    expect(el.textContent).toContain(T.fehlerAnzahl(1));

    button(el, T.mehrLaden).click();
    await settle(fixture);
    expect(names(el)).toEqual(['web angleichen', T.ohneName('ro-2'), 'drei']);
    expect(el.textContent).not.toContain(T.mehrLaden);

    el.querySelector<HTMLButtonElement>(`button[aria-label="${T.neuLaden}"]`)!.click();
    await settle(fixture);
    expect(requests.at(-1)).toEqual({ clusterId: 'c1', statuses: [], pageToken: '' });
    expect(names(el)).toEqual(['web angleichen', T.ohneName('ro-2')]);

    fixture.componentRef.setInput('clusterId', 'c2');
    await settle(fixture);
    expect(requests.at(-1)).toEqual({ clusterId: 'c2', statuses: [], pageToken: '' });
  });

  it('filters active and final rollouts on the panel and resets the filter', async () => {
    const { fixture, el, requests } = await setup();
    button(el, T.filter.aktiv).click();
    await settle(fixture);
    expect(requests.at(-1)?.statuses).toEqual([...ACTIVE_STATUSES]);
    expect(el.textContent).toContain(T.keinTrefferTitel);

    button(el, T.filter.beendet).click();
    await settle(fixture);
    expect(requests.at(-1)?.statuses).toEqual([...FINAL_STATUSES]);

    button(el, T.filterZuruecksetzen).click();
    await settle(fixture);
    expect(requests.at(-1)?.statuses).toEqual([]);
    expect(names(el).length).toBe(2);
  });

  it('pauses polling while hidden, refreshes on visible, and stops on destroy', async () => {
    const descriptor = Object.getOwnPropertyDescriptor(document, 'visibilityState');
    let state: DocumentVisibilityState = 'visible';
    Object.defineProperty(document, 'visibilityState', { configurable: true, get: () => state });
    vi.useFakeTimers({ toFake: ['setInterval', 'clearInterval'] });
    try {
      const { fixture, requests } = await setup({ listRefreshMs: 5000 });
      expect(requests).toHaveLength(1);

      vi.advanceTimersByTime(5000);
      await settle(fixture);
      expect(requests).toHaveLength(2);

      state = 'hidden';
      document.dispatchEvent(new Event('visibilitychange'));
      vi.advanceTimersByTime(10_000);
      await settle(fixture);
      expect(requests).toHaveLength(2);

      state = 'visible';
      document.dispatchEvent(new Event('visibilitychange'));
      await settle(fixture);
      expect(requests).toHaveLength(3);

      fixture.destroy();
      vi.advanceTimersByTime(10_000);
      state = 'hidden';
      document.dispatchEvent(new Event('visibilitychange'));
      state = 'visible';
      document.dispatchEvent(new Event('visibilitychange'));
      expect(requests).toHaveLength(3);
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
