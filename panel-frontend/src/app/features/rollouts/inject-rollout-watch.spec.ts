import { Component } from '@angular/core';
import { TestBed } from '@angular/core/testing';
import { Code, ConnectError } from '@connectrpc/connect';
import { RolloutStatus } from '../../../gen/zenitdeck/api/v1/clusters_pb';
import { AuthRedirect } from '../../core/auth/auth-redirect';
import { injectRolloutWatch } from './inject-rollout-watch';
import { RolloutsApi } from './rollouts-api';
import { DEFAULT_ROLLOUTS_SETTINGS, ROLLOUTS_SETTINGS } from './rollouts-settings';
import { testRollout } from './testing';

@Component({
  selector: 'app-watch-host',
  template: '',
})
class WatchHost {
  readonly watch = injectRolloutWatch();
}

const tick = () => new Promise((r) => setTimeout(r, 0));

async function until(check: () => boolean): Promise<void> {
  for (let i = 0; i < 50 && !check(); i++) {
    await tick();
  }
}

describe('injectRolloutWatch', () => {
  it('wires RolloutsApi, settings, and AuthRedirect, and stops on destroy', async () => {
    let activeSignal: AbortSignal | undefined;
    const api = {
      getRollout: vi.fn(async (id: string) => testRollout({ id, status: RolloutStatus.RUNNING })),
      watchRollout: vi.fn((_id: string, options: { signal?: AbortSignal; onOpen?: () => void }) => {
        activeSignal = options.signal;
        return {
          // eslint-disable-next-line require-yield
          async *[Symbol.asyncIterator]() {
            options.onOpen?.();
            await new Promise<void>((_, reject) => {
              options.signal?.addEventListener('abort', () => reject(new Error('aborted')));
            });
          },
        };
      }),
    };
    const redirect = { sessionExpired: vi.fn() };
    const customSettings = {
      ...DEFAULT_ROLLOUTS_SETTINGS,
      watch: { backoffInitialMs: 50, backoffMaxMs: 200, pollMs: 25 },
    };

    TestBed.configureTestingModule({
      providers: [
        { provide: RolloutsApi, useValue: api },
        { provide: AuthRedirect, useValue: redirect },
        { provide: ROLLOUTS_SETTINGS, useValue: customSettings },
      ],
    });

    const fixture = TestBed.createComponent(WatchHost);
    const { watch } = fixture.componentInstance;

    watch.start('ro-42');
    await until(() => watch.mode() === 'live');
    expect(api.getRollout).toHaveBeenCalledWith('ro-42', expect.any(AbortSignal));
    expect(api.watchRollout).toHaveBeenCalledWith('ro-42', {
      signal: expect.any(AbortSignal),
      onOpen: expect.any(Function),
    });
    expect(activeSignal?.aborted).toBe(false);

    fixture.destroy();
    expect(activeSignal?.aborted).toBe(true);
    expect(watch.mode()).toBe('idle');
    expect(redirect.sessionExpired).not.toHaveBeenCalled();
  });

  it('calls AuthRedirect.sessionExpired on Unauthenticated responses', async () => {
    const api = {
      getRollout: vi.fn(async () => {
        throw new ConnectError('expired', Code.Unauthenticated);
      }),
      watchRollout: vi.fn(),
    };
    const redirect = { sessionExpired: vi.fn() };

    TestBed.configureTestingModule({
      providers: [
        { provide: RolloutsApi, useValue: api },
        { provide: AuthRedirect, useValue: redirect },
      ],
    });

    const fixture = TestBed.createComponent(WatchHost);
    const { watch } = fixture.componentInstance;

    watch.start('ro-1');
    await until(() => watch.mode() === 'failed');
    expect(redirect.sessionExpired).toHaveBeenCalledTimes(1);
    fixture.destroy();
    expect(watch.mode()).toBe('failed');
  });
});
