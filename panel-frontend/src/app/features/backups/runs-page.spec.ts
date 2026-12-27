import { TestBed } from '@angular/core/testing';
import { provideRouter } from '@angular/router';
import { create } from '@bufbuild/protobuf';
import { createRouterTransport } from '@connectrpc/connect';
import {
  BackupRunKind,
  BackupRunSchema,
  BackupService,
} from '../../../gen/zenitdeck/api/v1/backups_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { buttonByText, settle } from '../clusters/spec-helpers';
import { BACKUPS_SETTINGS, DEFAULT_BACKUPS_SETTINGS } from './backups-settings';
import { RunsPage } from './runs-page';
import { TEXTE } from '../../i18n/texte';

const V = TEXTE.backups.verlauf;

async function setup(listRefreshMs = 0) {
  let listCalls = 0;
  const transport = createRouterTransport((router) =>
    router.service(BackupService, {
      listRuns: (req) => {
        listCalls++;
        return {
          runs: [
            create(BackupRunSchema, {
              id: req.beforeId ? 'run-2' : 'run-1',
              jobName: 'web-nightly',
              serverName: 'srv-1',
              kind: BackupRunKind.BACKUP,
            }),
          ],
        };
      },
    }),
  );
  TestBed.configureTestingModule({
    providers: [
      provideRouter([]),
      { provide: CONNECT_TRANSPORT, useValue: transport },
      {
        provide: BACKUPS_SETTINGS,
        useValue: { ...DEFAULT_BACKUPS_SETTINGS, listRefreshMs, runsPageSize: 1 },
      },
    ],
  });
  const fixture = TestBed.createComponent(RunsPage);
  await settle(fixture, 6);
  return { fixture, el: fixture.nativeElement as HTMLElement, listCalls: () => listCalls };
}

describe('RunsPage', () => {
  afterEach(() => TestBed.resetTestingModule());

  it('pauses polling while hidden, refreshes on visible, skips while paged, and stops on destroy', async () => {
    const descriptor = Object.getOwnPropertyDescriptor(document, 'visibilityState');
    let state: DocumentVisibilityState = 'visible';
    Object.defineProperty(document, 'visibilityState', { configurable: true, get: () => state });
    vi.useFakeTimers({ toFake: ['setInterval', 'clearInterval'] });
    try {
      const { fixture, el, listCalls } = await setup(5000);
      expect(listCalls()).toBe(1);

      vi.advanceTimersByTime(5000);
      await settle(fixture);
      expect(listCalls()).toBe(2);

      state = 'hidden';
      document.dispatchEvent(new Event('visibilitychange'));
      vi.advanceTimersByTime(10_000);
      await settle(fixture);
      expect(listCalls()).toBe(2);

      state = 'visible';
      document.dispatchEvent(new Event('visibilitychange'));
      await settle(fixture);
      expect(listCalls()).toBe(3);

      // Once paged back (before() !== ''), polling must not reload.
      buttonByText(el, V.mehr).click();
      await settle(fixture, 6);
      expect(listCalls()).toBe(4);
      vi.advanceTimersByTime(10_000);
      await settle(fixture);
      expect(listCalls()).toBe(4);

      fixture.destroy();
      state = 'hidden';
      document.dispatchEvent(new Event('visibilitychange'));
      state = 'visible';
      document.dispatchEvent(new Event('visibilitychange'));
      vi.advanceTimersByTime(10_000);
      expect(listCalls()).toBe(4);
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
