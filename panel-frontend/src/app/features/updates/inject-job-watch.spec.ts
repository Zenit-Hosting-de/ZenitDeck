import { Component } from '@angular/core';
import { TestBed } from '@angular/core/testing';
import { Code, ConnectError } from '@connectrpc/connect';
import { JobEventKind, JobState } from '../../../gen/zenitdeck/api/v1/updates_pb';
import { AuthRedirect } from '../../core/auth/auth-redirect';
import { injectJobWatch } from './inject-job-watch';
import type { JobWatch } from './job-watch';
import { testEvent, testJob } from './testing';
import { UpdatesApi } from './updates-api';
import { DEFAULT_UPDATES_SETTINGS, UPDATES_SETTINGS } from './updates-settings';

@Component({
  selector: 'app-test-job-watch-host',
  template: '',
})
class HostComponent {
  readonly watch: JobWatch = injectJobWatch();
}

describe('injectJobWatch', () => {
  function setup(api: {
    getJob: ReturnType<typeof vi.fn>;
    watchJob: ReturnType<typeof vi.fn>;
  }) {
    const redirect = { sessionExpired: vi.fn() };
    TestBed.configureTestingModule({
      providers: [
        { provide: UpdatesApi, useValue: api },
        { provide: AuthRedirect, useValue: redirect },
        { provide: UPDATES_SETTINGS, useValue: DEFAULT_UPDATES_SETTINGS },
      ],
    });
    const fixture = TestBed.createComponent(HostComponent);
    return { fixture, watch: fixture.componentInstance.watch, redirect };
  }

  it('wires getJob and watchJob through UpdatesApi', async () => {
    const api = {
      getJob: vi.fn(async (id: string) => testJob({ id, state: JobState.RUNNING })),
      watchJob: vi.fn(async function* (jobId: string) {
        yield testEvent(1, { jobId, kind: JobEventKind.STATE, state: JobState.SUCCEEDED });
      }),
    };
    const { fixture, watch } = setup(api);
    watch.start('job-42');

    await vi.waitFor(() => {
      expect(watch.mode()).toBe('done');
    });
    expect(api.getJob).toHaveBeenCalledWith('job-42', expect.any(AbortSignal));
    expect(api.watchJob).toHaveBeenCalledWith(
      'job-42',
      0n,
      expect.objectContaining({ signal: expect.any(AbortSignal), onOpen: expect.any(Function) }),
    );
    expect(watch.state()).toBe(JobState.SUCCEEDED);
    fixture.destroy();
  });

  it('triggers AuthRedirect.sessionExpired on unauthenticated errors', async () => {
    const api = {
      getJob: vi.fn(async () => {
        throw new ConnectError('expired', Code.Unauthenticated);
      }),
      watchJob: vi.fn(),
    };
    const { fixture, watch, redirect } = setup(api);
    watch.start('job-1');

    await vi.waitFor(() => {
      expect(watch.mode()).toBe('failed');
    });
    expect(redirect.sessionExpired).toHaveBeenCalledTimes(1);
    fixture.destroy();
  });

  it('stops watching and aborts the active stream when destroyed', async () => {
    let aborted = false;
    const api = {
      getJob: vi.fn(async (id: string) => testJob({ id, state: JobState.RUNNING })),
      watchJob: vi.fn(
        (
          _jobId: string,
          _afterSeq: bigint,
          options: { signal: AbortSignal; onOpen: () => void },
        ) => ({
          [Symbol.asyncIterator]: () => ({
            next: () => {
              options.onOpen();
              return new Promise<IteratorResult<never>>((resolve) => {
                options.signal.addEventListener('abort', () => {
                  aborted = true;
                  resolve({ value: undefined, done: true });
                });
              });
            },
          }),
        }),
      ),
    };
    const { fixture, watch } = setup(api);
    watch.start('job-live');

    await vi.waitFor(() => {
      expect(watch.mode()).toBe('live');
    });
    fixture.destroy();
    expect(aborted).toBe(true);
    expect(watch.mode()).toBe('idle');
  });
});
