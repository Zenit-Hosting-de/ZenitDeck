import { TestBed } from '@angular/core/testing';
import { Code, ConnectError, createRouterTransport, type ServiceImpl } from '@connectrpc/connect';
import { K8sNodeService } from '../../../gen/zenitdeck/api/v1/k8snodes_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { K8sNodesApi } from './k8s-nodes-api';
import { testNode, testPod } from './testing';

function setup(handlers: Partial<ServiceImpl<typeof K8sNodeService>>) {
  const transport = createRouterTransport((router) => {
    router.service(K8sNodeService, handlers);
  });
  TestBed.configureTestingModule({
    providers: [{ provide: CONNECT_TRANSPORT, useValue: transport }],
  });
  return TestBed.inject(K8sNodesApi);
}

describe('K8sNodesApi', () => {
  it('listNodes sends clusterId, forwards AbortSignal and returns the response', async () => {
    const node = testNode();
    let seenClusterId = '';
    let seenSignal: AbortSignal | undefined;
    const api = setup({
      listNodes: (req, ctx) => {
        seenClusterId = req.clusterId;
        seenSignal = ctx.signal;
        return { nodes: [node], metricsAvailable: true, metricsError: '', readonly: false };
      },
    });
    const controller = new AbortController();

    const res = await api.listNodes('cluster-1', controller.signal);

    expect(seenClusterId).toBe('cluster-1');
    expect(seenSignal).toBeDefined();
    expect(res.nodes).toEqual([node]);
    expect(res.metricsAvailable).toBe(true);
    expect(res.readonly).toBe(false);
  });

  it('listNodes aborts when the caller signal is already aborted', async () => {
    const api = setup({
      listNodes: () => ({ nodes: [], metricsAvailable: false }),
    });
    const controller = new AbortController();
    controller.abort();

    await expect(api.listNodes('cluster-1', controller.signal)).rejects.toThrow();
  });

  it('getNode sends clusterId and name and returns the response', async () => {
    const node = testNode({ name: 'worker-1' });
    const pod = testPod({ name: 'app-1' });
    let captured: { clusterId: string; name: string } | undefined;
    let seenSignal: AbortSignal | undefined;
    const api = setup({
      getNode: (req, ctx) => {
        captured = { clusterId: req.clusterId, name: req.name };
        seenSignal = ctx.signal;
        return { node, pods: [pod], readonly: true };
      },
    });
    const controller = new AbortController();

    const res = await api.getNode('cluster-1', 'worker-1', controller.signal);

    expect(captured).toEqual({ clusterId: 'cluster-1', name: 'worker-1' });
    expect(seenSignal).toBeDefined();
    expect(res.node).toEqual(node);
    expect(res.pods).toEqual([pod]);
    expect(res.readonly).toBe(true);
  });

  it('getNode throws when the response contains no node', async () => {
    const api = setup({
      getNode: () => ({ node: undefined, pods: [] }),
    });

    await expect(api.getNode('cluster-1', 'ghost-node')).rejects.toThrow(
      'GetNode returned no node for ghost-node',
    );
  });

  it('cordon sends clusterId and name and returns the updated node or undefined', async () => {
    const updated = testNode({ name: 'node-1', unschedulable: true });
    let captured: { clusterId: string; name: string } | undefined;
    let returnNode = true;
    const api = setup({
      cordonNode: (req) => {
        captured = { clusterId: req.clusterId, name: req.name };
        return returnNode ? { node: updated } : {};
      },
    });

    expect(await api.cordon('k1', 'node-1')).toEqual(updated);
    expect(captured).toEqual({ clusterId: 'k1', name: 'node-1' });

    returnNode = false;
    expect(await api.cordon('k1', 'node-1')).toBeUndefined();
  });

  it('uncordon sends clusterId and name and returns the updated node or undefined', async () => {
    const updated = testNode({ name: 'node-1', unschedulable: false });
    let captured: { clusterId: string; name: string } | undefined;
    let returnNode = true;
    const api = setup({
      uncordonNode: (req) => {
        captured = { clusterId: req.clusterId, name: req.name };
        return returnNode ? { node: updated } : {};
      },
    });

    expect(await api.uncordon('k1', 'node-1')).toEqual(updated);
    expect(captured).toEqual({ clusterId: 'k1', name: 'node-1' });

    returnNode = false;
    expect(await api.uncordon('k1', 'node-1')).toBeUndefined();
  });

  it('drain maps DrainOptions to the proto request and returns jobId', async () => {
    let captured: Record<string, unknown> | undefined;
    const api = setup({
      drainNode: (req) => {
        captured = {
          clusterId: req.clusterId,
          name: req.name,
          confirmName: req.confirmName,
          deleteEmptydirData: req.deleteEmptydirData,
          force: req.force,
          timeoutSeconds: req.timeoutSeconds,
          gracePeriodSeconds: req.gracePeriodSeconds,
        };
        return { jobId: 'job-drain-99' };
      },
    });

    const jobId = await api.drain('k1', 'node-01', 'node-01', {
      deleteEmptyDirData: true,
      force: true,
      timeoutSeconds: 180,
      gracePeriodSeconds: 30,
    });

    expect(jobId).toBe('job-drain-99');
    expect(captured).toEqual({
      clusterId: 'k1',
      name: 'node-01',
      confirmName: 'node-01',
      deleteEmptydirData: true,
      force: true,
      timeoutSeconds: 180,
      gracePeriodSeconds: 30,
    });
  });

  it('setLabels clones set and remove collections and returns the updated node', async () => {
    const updated = testNode({ labels: { env: 'staging' } });
    let captured: Record<string, unknown> | undefined;
    const api = setup({
      setNodeLabels: (req) => {
        captured = {
          clusterId: req.clusterId,
          name: req.name,
          set: { ...req.set },
          remove: [...req.remove],
        };
        return { node: updated };
      },
    });
    const set: Record<string, string> = { env: 'staging' };
    const remove = ['old-key'];

    const res = await api.setLabels('k1', 'node-01', set, remove);
    set['mutated'] = 'bad';
    remove.push('other');

    expect(res).toEqual(updated);
    expect(captured).toEqual({
      clusterId: 'k1',
      name: 'node-01',
      set: { env: 'staging' },
      remove: ['old-key'],
    });
  });

  it('setTaints maps taint inputs and returns the updated node or undefined', async () => {
    const updated = testNode();
    let captured: Record<string, unknown> | undefined;
    let returnNode = true;
    const api = setup({
      setNodeTaints: (req) => {
        captured = {
          clusterId: req.clusterId,
          name: req.name,
          taints: req.taints.map((t) => ({ key: t.key, value: t.value, effect: t.effect })),
        };
        return returnNode ? { node: updated } : {};
      },
    });

    expect(
      await api.setTaints('k1', 'node-01', [
        { key: 'gpu', value: 'true', effect: 'NoSchedule' },
        { key: 'maintenance', value: '', effect: 'NoExecute' },
      ]),
    ).toEqual(updated);
    expect(captured).toEqual({
      clusterId: 'k1',
      name: 'node-01',
      taints: [
        { key: 'gpu', value: 'true', effect: 'NoSchedule' },
        { key: 'maintenance', value: '', effect: 'NoExecute' },
      ],
    });

    returnNode = false;
    expect(await api.setTaints('k1', 'node-01', [])).toBeUndefined();
  });

  it('propagates ConnectError unchanged', async () => {
    const api = setup({
      cordonNode: () => {
        throw new ConnectError('denied', Code.PermissionDenied);
      },
    });

    await expect(api.cordon('k1', 'node-01')).rejects.toMatchObject({
      code: Code.PermissionDenied,
      rawMessage: 'denied',
    });
  });
});
