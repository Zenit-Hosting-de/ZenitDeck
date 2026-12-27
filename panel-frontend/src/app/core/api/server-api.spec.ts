import { TestBed } from '@angular/core/testing';
import { createRouterTransport } from '@connectrpc/connect';
import { ServerService } from '../../../gen/zenitdeck/api/v1/server_pb';
import { testServer } from '../../testing/fixtures';
import { ServerApi } from './server-api';
import { CONNECT_TRANSPORT } from './transport';

describe('ServerApi', () => {
  const calls: Record<string, unknown[]> = {};
  const record = (name: string, req: unknown) => (calls[name] ??= []).push(req);

  beforeEach(() => {
    for (const key of Object.keys(calls)) {
      delete calls[key];
    }
    const transport = createRouterTransport((router) =>
      router.service(ServerService, {
        listServers: (req) => {
          record('list', req.labels);
          return { servers: [testServer()] };
        },
        getServer: (req) => ({ server: testServer({ id: req.id }) }),
        updateServerLabels: (req) => ({ server: testServer({ id: req.id, labels: req.labels }) }),
        deleteServer: (req) => {
          record('delete', { id: req.id, confirmName: req.confirmName });
          return {};
        },
        revokeAgentCertificates: (req) => {
          record('revokeCerts', { id: req.id, confirmName: req.confirmName });
          return { revoked: 2 };
        },
        pingServer: () => ({ roundTripMs: 42 }),
        createEnrollToken: (req) => {
          record('enroll', { name: req.name, labels: req.labels, ttl: req.ttlSeconds });
          return { token: 't', installCommand: 'curl … | sh' };
        },
        listEnrollTokens: () => ({ tokens: [{ id: 'tok-1', name: 'db-01', createdBy: 'ada' }] }),
        revokeEnrollToken: (req) => {
          record('revoke', req.id);
          return {};
        },
      }),
    );
    TestBed.configureTestingModule({ providers: [{ provide: CONNECT_TRANSPORT, useValue: transport }] });
  });

  it('lists servers with the label selector', async () => {
    const servers = await TestBed.inject(ServerApi).listServers({ env: 'prod' });
    expect(servers.map((s) => s.name)).toEqual(['web-01']);
    expect(calls['list']).toEqual([{ env: 'prod' }]);
  });

  it('loads, relabels, pings and deletes a server', async () => {
    const api = TestBed.inject(ServerApi);
    expect((await api.getServer('srv-9')).id).toBe('srv-9');
    expect((await api.updateLabels('srv-9', { a: 'b' })).labels).toEqual({ a: 'b' });
    expect(await api.ping('srv-9')).toBe(42);
    await api.deleteServer('srv-9', 'web-01');
    expect(calls['delete']).toEqual([{ id: 'srv-9', confirmName: 'web-01' }]);
  });

  it('revokes agent certificates and returns the revoked count', async () => {
    const api = TestBed.inject(ServerApi);
    expect(await api.revokeAgentCertificates('srv-9', 'web-01')).toBe(2);
    expect(calls['revokeCerts']).toEqual([{ id: 'srv-9', confirmName: 'web-01' }]);
    expect(api.enrollTokensChanged()).toBe(0);
  });

  it('creates enrollment tokens', async () => {
    const res = await TestBed.inject(ServerApi).createEnrollToken({
      name: 'db-01',
      labels: { env: 'dev' },
      ttlSeconds: 900,
    });
    expect(res.installCommand).toBe('curl … | sh');
    expect(calls['enroll']).toEqual([{ name: 'db-01', labels: { env: 'dev' }, ttl: 900 }]);
  });

  it('lists and revokes enrollment tokens and reports every change', async () => {
    const api = TestBed.inject(ServerApi);
    expect(api.enrollTokensChanged()).toBe(0);
    const tokens = await api.listEnrollTokens();
    expect(tokens.map((t) => [t.id, t.createdBy])).toEqual([['tok-1', 'ada']]);
    expect(api.enrollTokensChanged()).toBe(0);
    await api.createEnrollToken({ name: '', labels: {}, ttlSeconds: 0 });
    expect(api.enrollTokensChanged()).toBe(1);
    await api.revokeEnrollToken('tok-1');
    expect(calls['revoke']).toEqual(['tok-1']);
    expect(api.enrollTokensChanged()).toBe(2);
  });
});
