import { TestBed } from '@angular/core/testing';
import { create } from '@bufbuild/protobuf';
import { createRouterTransport, type ServiceImpl } from '@connectrpc/connect';
import {
  RolloutService,
  RolloutStatus,
  StartRolloutRequestSchema,
  WatchRolloutResponseSchema,
  type Rollout,
} from '../../../gen/zenitdeck/api/v1/clusters_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { RolloutsApi } from './rollouts-api';
import { testRollout } from './testing';

function setup(handlers: Partial<ServiceImpl<typeof RolloutService>>) {
  const transport = createRouterTransport((router) => router.service(RolloutService, handlers));
  TestBed.configureTestingModule({
    providers: [{ provide: CONNECT_TRANSPORT, useValue: transport }],
  });
  return TestBed.inject(RolloutsApi);
}

describe('RolloutsApi', () => {
  it('starts a rollout and rejects empty responses with name or fallback', async () => {
    const rollout = testRollout({ id: 'ro-10', name: 'Patchday' });
    let returnRollout: Rollout | undefined = rollout;
    const seen: string[] = [];
    const api = setup({
      startRollout: (req) => {
        seen.push(`${req.name}:${req.dryRun}`);
        return { rollout: returnRollout };
      },
    });

    const req = create(StartRolloutRequestSchema, { name: 'Patchday', dryRun: true });
    await expect(api.startRollout(req)).resolves.toMatchObject({ id: 'ro-10', name: 'Patchday' });
    expect(seen).toEqual(['Patchday:true']);

    returnRollout = undefined;
    await expect(api.startRollout(req)).rejects.toThrow(
      'RolloutService returned no rollout for Patchday',
    );
    await expect(api.startRollout(create(StartRolloutRequestSchema, {}))).rejects.toThrow(
      'RolloutService returned no rollout for new rollout',
    );
  });

  it('lists rollouts with default and explicit filter fields and forwards AbortSignal', async () => {
    const seen: {
      clusterId: string;
      statuses: number[];
      pageSize: number;
      pageToken: string;
      hasSignal: boolean;
    }[] = [];
    const api = setup({
      listRollouts: (req, ctx) => {
        seen.push({
          clusterId: req.clusterId,
          statuses: [...req.statuses],
          pageSize: req.pageSize,
          pageToken: req.pageToken,
          hasSignal: ctx.signal instanceof AbortSignal,
        });
        return { rollouts: [testRollout()], nextPageToken: 'next-2' };
      },
    });

    const def = await api.listRollouts();
    expect(def.rollouts).toHaveLength(1);
    expect(def.nextPageToken).toBe('next-2');
    expect(seen[0]).toEqual({
      clusterId: '',
      statuses: [],
      pageSize: 0,
      pageToken: '',
      hasSignal: true,
    });

    const controller = new AbortController();
    await api.listRollouts(
      {
        clusterId: 'c1',
        statuses: [RolloutStatus.RUNNING, RolloutStatus.PAUSED],
        pageSize: 25,
        pageToken: 'p1',
      },
      controller.signal,
    );
    expect(seen[1]).toEqual({
      clusterId: 'c1',
      statuses: [RolloutStatus.RUNNING, RolloutStatus.PAUSED],
      pageSize: 25,
      pageToken: 'p1',
      hasSignal: true,
    });
  });

  it('gets, pauses, resumes, and aborts rollouts and validates non-empty responses', async () => {
    const seen: string[] = [];
    let empty = false;
    const api = setup({
      getRollout: (req) => {
        seen.push(`get:${req.rolloutId}`);
        return { rollout: empty ? undefined : testRollout({ id: req.rolloutId }) };
      },
      pauseRollout: (req) => {
        seen.push(`pause:${req.rolloutId}`);
        return {
          rollout: empty ? undefined : testRollout({ id: req.rolloutId, status: RolloutStatus.PAUSED }),
        };
      },
      resumeRollout: (req) => {
        seen.push(`resume:${req.rolloutId}:${req.retryFailed}`);
        return {
          rollout: empty ? undefined : testRollout({ id: req.rolloutId, status: RolloutStatus.RUNNING }),
        };
      },
      abortRollout: (req) => {
        seen.push(`abort:${req.rolloutId}`);
        return {
          rollout: empty ? undefined : testRollout({ id: req.rolloutId, status: RolloutStatus.ABORTED }),
        };
      },
    });

    await expect(api.getRollout('ro-1', new AbortController().signal)).resolves.toMatchObject({
      id: 'ro-1',
    });
    await expect(api.pauseRollout('ro-1')).resolves.toMatchObject({ status: RolloutStatus.PAUSED });
    await expect(api.resumeRollout('ro-1', true)).resolves.toMatchObject({
      status: RolloutStatus.RUNNING,
    });
    await expect(api.resumeRollout('ro-1', false)).resolves.toMatchObject({
      status: RolloutStatus.RUNNING,
    });
    await expect(api.abortRollout('ro-1')).resolves.toMatchObject({
      status: RolloutStatus.ABORTED,
    });
    expect(seen).toEqual([
      'get:ro-1',
      'pause:ro-1',
      'resume:ro-1:true',
      'resume:ro-1:false',
      'abort:ro-1',
    ]);

    empty = true;
    await expect(api.getRollout('ro-2')).rejects.toThrow(
      'RolloutService returned no rollout for ro-2',
    );
    await expect(api.pauseRollout('ro-2')).rejects.toThrow(
      'RolloutService returned no rollout for ro-2',
    );
    await expect(api.resumeRollout('ro-2', false)).rejects.toThrow(
      'RolloutService returned no rollout for ro-2',
    );
    await expect(api.abortRollout('ro-2')).rejects.toThrow(
      'RolloutService returned no rollout for ro-2',
    );
  });

  it('streams watch updates and calls onOpen on response headers', async () => {
    let seenId = '';
    const api = setup({
      async *watchRollout(req) {
        seenId = req.rolloutId;
        yield create(WatchRolloutResponseSchema, {
          rollout: testRollout({ id: req.rolloutId, stepsSucceeded: 1 }),
        });
        yield create(WatchRolloutResponseSchema, {
          rollout: testRollout({ id: req.rolloutId, status: RolloutStatus.SUCCEEDED, stepsSucceeded: 2 }),
        });
      },
    });

    const onOpen = vi.fn();
    const received: number[] = [];
    for await (const msg of api.watchRollout('ro-5', {
      signal: new AbortController().signal,
      onOpen,
    })) {
      received.push(msg.rollout?.stepsSucceeded ?? -1);
    }
    expect(seenId).toBe('ro-5');
    expect(onOpen).toHaveBeenCalledTimes(1);
    expect(received).toEqual([1, 2]);

    // Also works without options.
    const defaultReceived: number[] = [];
    for await (const msg of api.watchRollout('ro-6')) {
      defaultReceived.push(msg.rollout?.stepsSucceeded ?? -1);
    }
    expect(defaultReceived).toEqual([1, 2]);
  });
});
