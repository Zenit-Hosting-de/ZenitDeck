import { TestBed } from '@angular/core/testing';
import { timestampDate } from '@bufbuild/protobuf/wkt';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import { Role } from '../../../gen/zenitdeck/api/v1/auth_pb';
import { APITokenService } from '../../../gen/zenitdeck/api/v1/tokens_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { ApiTokensApi } from './api-tokens-api';
import { API_TOKENS_SETTINGS, DEFAULT_API_TOKENS_SETTINGS } from './api-tokens-settings';
import { testToken } from './testing';

describe('ApiTokensApi', () => {
  function setup(handlers: Record<string, unknown>) {
    const transport = createRouterTransport((router) =>
      router.service(APITokenService, handlers as Parameters<typeof router.service<typeof APITokenService>>[1]),
    );
    TestBed.configureTestingModule({
      providers: [{ provide: CONNECT_TRANSPORT, useValue: transport }],
    });
    return TestBed.inject(ApiTokensApi);
  }

  it('lists tokens with allUsers and includeEnded filters', async () => {
    const seen: { allUsers: boolean; includeEnded: boolean }[] = [];
    const expected = [testToken({ id: 't1', name: 'cli' })];
    const api = setup({
      listTokens: (req: { allUsers: boolean; includeEnded: boolean }) => {
        seen.push({ allUsers: req.allUsers, includeEnded: req.includeEnded });
        return { tokens: expected };
      },
    });

    const own = await api.list({ allUsers: false, includeEnded: false });
    expect(own).toEqual(expected);

    const all = await api.list({ allUsers: true, includeEnded: true });
    expect(all).toEqual(expected);

    expect(seen).toEqual([
      { allUsers: false, includeEnded: false },
      { allUsers: true, includeEnded: true },
    ]);
  });

  it('returns an empty list when the server omits tokens', async () => {
    const api = setup({
      listTokens: () => ({ tokens: [] }),
    });
    expect(await api.list({ allUsers: false, includeEnded: true })).toEqual([]);
  });

  it('forwards the AbortSignal when listing tokens', async () => {
    let observedAborted: boolean | undefined;
    const controller = new AbortController();
    const api = setup({
      listTokens: (_req: unknown, ctx: { signal: AbortSignal }) => {
        observedAborted = ctx.signal.aborted;
        return { tokens: [] };
      },
    });

    await api.list({ allUsers: false, includeEnded: false }, controller.signal);
    expect(observedAborted).toBe(false);

    controller.abort();
    await expect(
      api.list({ allUsers: false, includeEnded: false }, controller.signal),
    ).rejects.toThrow();
  });

  it('creates a token converting expiresAt to a protobuf Timestamp and returns the secret', async () => {
    const expiresAt = new Date('2027-01-15T08:30:00.000Z');
    const captured: {
      name: string;
      role: Role;
      expiresAt: Date | undefined;
      dangerous: boolean;
    }[] = [];
    const token = testToken({ id: 't-new', name: 'deploy', role: Role.ADMIN, dangerous: true });
    const api = setup({
      createToken: (req: {
        name: string;
        role: Role;
        expiresAt?: Parameters<typeof timestampDate>[0];
        dangerous: boolean;
      }) => {
        captured.push({
          name: req.name,
          role: req.role,
          expiresAt: req.expiresAt ? timestampDate(req.expiresAt) : undefined,
          dangerous: req.dangerous,
        });
        return { token, secret: 'zdp_once_only_secret' };
      },
    });

    const res = await api.create({
      name: 'deploy',
      role: Role.ADMIN,
      expiresAt,
      dangerous: true,
    });
    expect(captured).toEqual([
      { name: 'deploy', role: Role.ADMIN, expiresAt, dangerous: true },
    ]);
    expect(res.token).toEqual(token);
    expect(res.secret).toBe('zdp_once_only_secret');
  });

  it('revokes a token and returns the updated token or undefined', async () => {
    const revoked: string[] = [];
    const updated = testToken({ id: 't1', revokedBy: 'admin' });
    const api = setup({
      revokeToken: (req: { id: string }) => {
        revoked.push(req.id);
        return req.id === 't1' ? { token: updated } : {};
      },
    });

    expect(await api.revoke('t1')).toEqual(updated);
    expect(await api.revoke('missing-return')).toBeUndefined();
    expect(revoked).toEqual(['t1', 'missing-return']);
  });

  it('propagates ConnectError failures from create and revoke', async () => {
    const createErr = new ConnectError('fresh second factor required', Code.PermissionDenied);
    const revokeErr = new ConnectError('token already revoked', Code.FailedPrecondition);
    const api = setup({
      createToken: () => {
        throw createErr;
      },
      revokeToken: () => {
        throw revokeErr;
      },
    });

    await expect(
      api.create({
        name: 'ci',
        role: Role.OPERATOR,
        expiresAt: new Date('2027-01-01T00:00:00Z'),
        dangerous: false,
      }),
    ).rejects.toMatchObject({ code: Code.PermissionDenied });
    await expect(api.revoke('t1')).rejects.toMatchObject({ code: Code.FailedPrecondition });
  });

  it('provides sane default API_TOKENS_SETTINGS matching the token lifetime contract', () => {
    TestBed.configureTestingModule({});
    const settings = TestBed.inject(API_TOKENS_SETTINGS);
    expect(settings).toBe(DEFAULT_API_TOKENS_SETTINGS);
    expect(settings.ttlHours).toContain(settings.defaultTtlHours);
    expect(settings.dangerousTtlHours).toContain(settings.defaultDangerousTtlHours);
    expect(Math.max(...settings.dangerousTtlHours)).toBeLessThanOrEqual(24);
    expect(() => new RegExp(settings.namePattern, 'u')).not.toThrow();
  });
});
