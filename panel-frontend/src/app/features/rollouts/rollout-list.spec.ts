import { TestBed, type ComponentFixture } from '@angular/core/testing';
import { provideRouter } from '@angular/router';
import { createRouterTransport } from '@connectrpc/connect';
import { RolloutService, RolloutStatus } from '../../../gen/zenitdeck/api/v1/clusters_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { RolloutList, toRolloutRows } from './rollout-list';
import { ACTIVE_STATUSES } from './rollout-view';
import { DEFAULT_ROLLOUTS_SETTINGS, ROLLOUTS_SETTINGS } from './rollouts-settings';
import { testRollout } from './testing';
import { TEXTE } from '../../i18n/texte';

const T = TEXTE.rollouts;

async function setup(clusterId = '', listRefreshMs = 0) {
  const requests: { clusterId: string; statuses: number[]; pageToken: string }[] = [];
  const transport = createRouterTransport((router) =>
    router.service(RolloutService, {
      listRollouts: (req) => {
        requests.push({
          clusterId: req.clusterId,
          statuses: [...req.statuses],
          pageToken: req.pageToken,
        });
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
      { provide: ROLLOUTS_SETTINGS, useValue: { ...DEFAULT_ROLLOUTS_SETTINGS, listRefreshMs } },
    ],
  });
  const fixture = TestBed.createComponent(RolloutList);
  fixture.componentRef.setInput('clusterId', clusterId);
  await settle(fixture);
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
  it('prepares rows', () => {
    const [row] = toRolloutRows([testRollout()], 'de-DE');
    expect(row).toMatchObject({
      id: 'ro-1',
      name: 'web angleichen',
      kind: T.art['angleichen'],
      action: T.aktion.angleichen(0),
      createdBy: 'ada',
    });
    expect(row.status.text).toBe(T.status.laeuft);
    expect(row.createdText).toContain('07.12.2026');
  });
});

describe('RolloutList', () => {
  it('lists rollouts of a cluster and loads more', async () => {
    const { fixture, el, requests } = await setup('c1');
    expect(requests[0]).toEqual({ clusterId: 'c1', statuses: [], pageToken: '' });
    expect(names(el)).toEqual(['web angleichen', T.ohneName('ro-2')]);
    expect(el.textContent).toContain(T.fehlerAnzahl(1));
    button(el, T.mehrLaden).click();
    await settle(fixture);
    expect(names(el)).toEqual(['web angleichen', T.ohneName('ro-2'), 'drei']);
    expect(el.textContent).not.toContain(T.mehrLaden);
  });

  it('filters active rollouts on the panel', async () => {
    const { fixture, el, requests } = await setup();
    button(el, T.filter.aktiv).click();
    await settle(fixture);
    expect(requests.at(-1)?.statuses).toEqual([...ACTIVE_STATUSES]);
    expect(el.textContent).toContain(T.keinTrefferTitel);
    button(el, T.filterZuruecksetzen).click();
    await settle(fixture);
    expect(names(el).length).toBe(2);
  });

  it('pauses polling while hidden, refreshes on visible, and stops on destroy', async () => {
    const descriptor = Object.getOwnPropertyDescriptor(document, 'visibilityState');
    let state: DocumentVisibilityState = 'visible';
    Object.defineProperty(document, 'visibilityState', { configurable: true, get: () => state });
    vi.useFakeTimers({ toFake: ['setInterval', 'clearInterval'] });
    try {
      const { fixture, requests } = await setup('', 5000);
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
