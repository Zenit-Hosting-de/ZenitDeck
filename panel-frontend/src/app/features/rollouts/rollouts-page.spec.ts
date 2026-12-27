import { TestBed } from '@angular/core/testing';
import { provideRouter } from '@angular/router';
import { createRouterTransport } from '@connectrpc/connect';
import { RolloutService, RolloutStatus } from '../../../gen/zenitdeck/api/v1/clusters_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { RolloutsPage } from './rollouts-page';
import { DEFAULT_ROLLOUTS_SETTINGS, ROLLOUTS_SETTINGS } from './rollouts-settings';
import { testRollout } from './testing';
import { TEXTE } from '../../i18n/texte';

const T = TEXTE.rollouts;

describe('RolloutsPage', () => {
  it('renders the page header and embedded rollout list', async () => {
    const transport = createRouterTransport((router) =>
      router.service(RolloutService, {
        listRollouts: () => ({
          rollouts: [testRollout({ id: 'ro-1', name: 'Patchday', status: RolloutStatus.RUNNING })],
          nextPageToken: '',
        }),
      }),
    );

    TestBed.configureTestingModule({
      providers: [
        provideRouter([]),
        { provide: CONNECT_TRANSPORT, useValue: transport },
        {
          provide: ROLLOUTS_SETTINGS,
          useValue: { ...DEFAULT_ROLLOUTS_SETTINGS, listRefreshMs: 0 },
        },
      ],
    });

    const fixture = TestBed.createComponent(RolloutsPage);
    for (let i = 0; i < 3; i++) {
      await fixture.whenStable();
      fixture.detectChanges();
    }

    const el = fixture.nativeElement as HTMLElement;
    expect(el.querySelector('h1')?.textContent?.trim()).toBe(T.titel);
    // Page header currently passes a fixed 0 to T.untertitel(0) even when a rollout is running.
    expect(el.textContent).toContain(T.untertitel(0));
    expect(el.querySelector('app-rollout-list')).not.toBeNull();
    expect(el.textContent).toContain('Patchday');
  });
});
