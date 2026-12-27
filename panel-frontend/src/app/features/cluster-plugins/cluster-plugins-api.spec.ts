import { TestBed } from '@angular/core/testing';
import { Code, ConnectError, createRouterTransport, type ServiceImpl } from '@connectrpc/connect';
import {
  CephOsdOp,
  ClusterPluginService,
  PluginMemberOperation,
} from '../../../gen/zenitdeck/api/v1/clusterplugins_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { ClusterPluginsApi } from './cluster-plugins-api';
import { pveJoinPlan, pveStatus } from './testing';

function setup(impl: Partial<ServiceImpl<typeof ClusterPluginService>>) {
  const transport = createRouterTransport((router) => router.service(ClusterPluginService, impl));
  TestBed.configureTestingModule({
    providers: [{ provide: CONNECT_TRANSPORT, useValue: transport }],
  });
  return TestBed.inject(ClusterPluginsApi);
}

describe('ClusterPluginsApi', () => {
  describe('getStatus', () => {
    it('returns the plugin status and forwards clusterId and abort signal', async () => {
      const status = pveStatus();
      const controller = new AbortController();
      let seenClusterId = '';
      let seenSignal: AbortSignal | undefined;
      const api = setup({
        getPluginStatus: (req, ctx) => {
          seenClusterId = req.clusterId;
          seenSignal = ctx.signal;
          return { status };
        },
      });

      const res = await api.getStatus('c-42', controller.signal);
      expect(res).toEqual(status);
      expect(seenClusterId).toBe('c-42');
      expect(seenSignal).toBeDefined();
    });

    it('throws when the response omits status', async () => {
      const api = setup({ getPluginStatus: () => ({}) });
      await expect(api.getStatus('c-empty')).rejects.toThrow('GetPluginStatus returned no status for c-empty');
    });

    it('propagates ConnectError from the transport', async () => {
      const api = setup({
        getPluginStatus: () => {
          throw new ConnectError('not a plugin cluster', Code.FailedPrecondition);
        },
      });
      await expect(api.getStatus('c-bad')).rejects.toMatchObject({
        code: Code.FailedPrecondition,
        rawMessage: 'not a plugin cluster',
      });
    });

    it('aborts the request when the caller signal is already aborted', async () => {
      const controller = new AbortController();
      controller.abort();
      const api = setup({
        getPluginStatus: () => ({ status: pveStatus() }),
      });
      await expect(api.getStatus('c-abort', controller.signal)).rejects.toMatchObject({
        code: Code.Canceled,
      });
    });
  });

  describe('cephOsd', () => {
    it('sends the OSD action with default empty confirmName', async () => {
      let captured: Record<string, unknown> | undefined;
      const api = setup({
        cephOsdAction: (req) => {
          captured = {
            clusterId: req.clusterId,
            osdId: req.osdId,
            op: req.op,
            confirmName: req.confirmName,
          };
          return { message: 'osd.2 out', auditId: 'aud-1' };
        },
      });

      const res = await api.cephOsd('c1', 2, CephOsdOp.OUT);
      expect(captured).toEqual({ clusterId: 'c1', osdId: 2, op: CephOsdOp.OUT, confirmName: '' });
      expect(res).toEqual({ message: 'osd.2 out', auditId: 'aud-1' });
    });

    it('forwards confirmName for purge and propagates errors', async () => {
      let capturedConfirm = '';
      const api = setup({
        cephOsdAction: (req) => {
          capturedConfirm = req.confirmName;
          throw new ConnectError('fresh second factor required', Code.PermissionDenied);
        },
      });

      await expect(api.cephOsd('c1', 3, CephOsdOp.PURGE, 'osd.3')).rejects.toMatchObject({
        code: Code.PermissionDenied,
        rawMessage: 'fresh second factor required',
      });
      expect(capturedConfirm).toBe('osd.3');
    });
  });

  describe('patroniSwitchover', () => {
    it('sends switchover parameters and returns message and auditId', async () => {
      let captured: Record<string, unknown> | undefined;
      const api = setup({
        patroniSwitchover: (req) => {
          captured = {
            clusterId: req.clusterId,
            candidate: req.candidate,
            failover: req.failover,
            confirmName: req.confirmName,
          };
          return { message: 'switchover scheduled', auditId: 'aud-2' };
        },
      });

      const res = await api.patroniSwitchover('pg-c1', 'pg2', true, 'pg-prod');
      expect(captured).toEqual({ clusterId: 'pg-c1', candidate: 'pg2', failover: true, confirmName: 'pg-prod' });
      expect(res).toEqual({ message: 'switchover scheduled', auditId: 'aud-2' });
    });

    it('propagates ConnectError', async () => {
      const api = setup({
        patroniSwitchover: () => {
          throw new ConnectError('no leader', Code.FailedPrecondition);
        },
      });
      await expect(api.patroniSwitchover('pg-c1', '', false, 'pg-prod')).rejects.toMatchObject({
        code: Code.FailedPrecondition,
      });
    });
  });

  describe('redisFailover', () => {
    it('sends failover parameters and returns message and auditId', async () => {
      let captured: Record<string, unknown> | undefined;
      const api = setup({
        redisFailover: (req) => {
          captured = {
            clusterId: req.clusterId,
            masterName: req.masterName,
            confirmName: req.confirmName,
          };
          return { message: 'failover triggered', auditId: 'aud-3' };
        },
      });

      const res = await api.redisFailover('r-c1', 'mymaster', 'cache-prod');
      expect(captured).toEqual({ clusterId: 'r-c1', masterName: 'mymaster', confirmName: 'cache-prod' });
      expect(res).toEqual({ message: 'failover triggered', auditId: 'aud-3' });
    });

    it('propagates ConnectError', async () => {
      const api = setup({
        redisFailover: () => {
          throw new ConnectError('agent unavailable', Code.Unavailable);
        },
      });
      await expect(api.redisFailover('r-c1', 'mymaster', 'cache-prod')).rejects.toMatchObject({
        code: Code.Unavailable,
      });
    });
  });

  describe('planMembers', () => {
    it('clones member role arrays, returns the plan, and forwards abort signal', async () => {
      const plan = pveJoinPlan();
      const inputRoles = ['node', 'mon'];
      const controller = new AbortController();
      let captured: {
        clusterId: string;
        operation: PluginMemberOperation;
        members: { serverId: string; roles: string[] }[];
        signal: AbortSignal;
      } | undefined;

      const api = setup({
        planMembers: (req, ctx) => {
          captured = {
            clusterId: req.clusterId,
            operation: req.operation,
            members: req.members.map((m) => ({ serverId: m.serverId, roles: [...m.roles] })),
            signal: ctx.signal,
          };
          return { plan };
        },
      });

      const res = await api.planMembers(
        'c1',
        PluginMemberOperation.JOIN,
        [{ serverId: 'srv-4', roles: inputRoles }],
        controller.signal,
      );
      expect(res).toEqual(plan);
      expect(captured?.clusterId).toBe('c1');
      expect(captured?.operation).toBe(PluginMemberOperation.JOIN);
      expect(captured?.members).toEqual([{ serverId: 'srv-4', roles: ['node', 'mon'] }]);
      expect(captured?.members[0].roles).not.toBe(inputRoles);
      expect(captured?.signal).toBeDefined();
    });

    it('throws when the response omits plan', async () => {
      const api = setup({ planMembers: () => ({}) });
      await expect(
        api.planMembers('c-noplan', PluginMemberOperation.REMOVE, [{ serverId: 'srv-1', roles: [] }]),
      ).rejects.toThrow('PlanMembers returned no plan for c-noplan');
    });

    it('propagates ConnectError', async () => {
      const api = setup({
        planMembers: () => {
          throw new ConnectError('plan: quorum lost', Code.FailedPrecondition);
        },
      });
      await expect(
        api.planMembers('c1', PluginMemberOperation.REMOVE, [{ serverId: 'srv-1', roles: [] }]),
      ).rejects.toMatchObject({ code: Code.FailedPrecondition, rawMessage: 'plan: quorum lost' });
    });
  });

  describe('executePlan', () => {
    it('sends default empty confirmName and pveRootPassword and returns execution data', async () => {
      const plan = pveJoinPlan();
      let captured: Record<string, unknown> | undefined;
      const api = setup({
        executePlan: (req) => {
          captured = {
            clusterId: req.clusterId,
            operation: req.operation,
            members: req.members.map((m) => ({ serverId: m.serverId, roles: [...m.roles] })),
            confirmName: req.confirmName,
            pveRootPassword: req.pveRootPassword,
          };
          return { jobId: 'job-99', plan, auditId: 'aud-9' };
        },
      });

      const res = await api.executePlan('c1', PluginMemberOperation.JOIN, [{ serverId: 'srv-4', roles: ['node'] }]);
      expect(captured).toEqual({
        clusterId: 'c1',
        operation: PluginMemberOperation.JOIN,
        members: [{ serverId: 'srv-4', roles: ['node'] }],
        confirmName: '',
        pveRootPassword: '',
      });
      expect(res).toEqual({ jobId: 'job-99', plan, auditId: 'aud-9' });
    });

    it('forwards confirmName and pveRootPassword and handles omitted plan', async () => {
      let captured: Record<string, unknown> | undefined;
      const api = setup({
        executePlan: (req) => {
          captured = { confirmName: req.confirmName, pveRootPassword: req.pveRootPassword };
          return { jobId: 'job-100', auditId: 'aud-10' };
        },
      });

      const res = await api.executePlan(
        'c1',
        PluginMemberOperation.REMOVE,
        [{ serverId: 'srv-3', roles: [] }],
        'pve-prod',
        's3cret',
      );
      expect(captured).toEqual({ confirmName: 'pve-prod', pveRootPassword: 's3cret' });
      expect(res).toEqual({ jobId: 'job-100', plan: undefined, auditId: 'aud-10' });
    });

    it('propagates ConnectError', async () => {
      const api = setup({
        executePlan: () => {
          throw new ConnectError('a destructive plan requires the role admin', Code.PermissionDenied);
        },
      });
      await expect(
        api.executePlan('c1', PluginMemberOperation.REMOVE, [{ serverId: 'srv-3', roles: [] }]),
      ).rejects.toMatchObject({ code: Code.PermissionDenied });
    });
  });
});
