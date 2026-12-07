import { ConnectFailure, type ConnectHandler } from './connect-mock';
import { USER } from './services-mock';

/** What the API token mock recorded. */
export interface ApiTokensCalls {
  /** VerifyTotp calls after the login (fresh second factor). */
  totp: number;
  lists: Record<string, unknown>[];
  creates: Record<string, unknown>[];
  revokes: string[];
}

export function newApiTokensCalls(): ApiTokensCalls {
  return { totp: 0, lists: [], creates: [], revokes: [] };
}

const day = 86_400_000;
const iso = (offset: number) => new Date(Date.now() + offset).toISOString();

/**
 * Handlers for auth and APITokenService. A dangerous token needs a fresh
 * second factor (VerifyTotp after the login), like the panel answers it.
 */
export function apiTokensHandlers(calls: ApiTokensCalls): Record<string, ConnectHandler> {
  let signedIn = false;
  let freshMfa = false;
  const tokens: Record<string, unknown>[] = [
    {
      id: 'tok-1',
      userId: 'u1',
      username: 'admin',
      name: 'laptop',
      role: 'ROLE_OPERATOR',
      prefix: 'zdp_AbCd',
      createdAt: iso(-day),
      expiresAt: iso(30 * day),
      lastUsedAt: iso(-3_600_000),
      lastUsedIp: '10.0.0.5',
    },
  ];
  return {
    'AuthService/Me': () =>
      signedIn ? { user: USER } : new ConnectFailure('unauthenticated', 'no session', 401),
    'AuthService/Login': () => ({ mfaRequired: true }),
    'AuthService/VerifyTotp': () => {
      if (signedIn) {
        calls.totp++;
        freshMfa = true;
      }
      signedIn = true;
      return { user: USER };
    },
    'ServerService/ListServers': () => ({ servers: [] }),
    'APITokenService/ListTokens': (body) => {
      const req = (body ?? {}) as { includeEnded?: boolean; allUsers?: boolean };
      calls.lists.push(req);
      return { tokens: tokens.filter((t) => req.includeEnded || !t['revokedAt']) };
    },
    'APITokenService/CreateToken': (body) => {
      const req = body as { name: string; role?: string; dangerous?: boolean; expiresAt: string };
      calls.creates.push(req as unknown as Record<string, unknown>);
      if (req.dangerous && !freshMfa) {
        return new ConnectFailure(
          'permission_denied',
          'fresh second factor required: verify your TOTP code again',
          403,
        );
      }
      const token = {
        id: `tok-${tokens.length + 1}`,
        userId: 'u1',
        username: 'admin',
        name: req.name,
        role: req.role ?? 'ROLE_ADMIN',
        dangerous: req.dangerous ?? false,
        prefix: 'zdp_New1',
        createdAt: iso(0),
        expiresAt: req.expiresAt,
      };
      tokens.push(token);
      return { token, secret: 'zdp_New1secretsecretsecretsecretsecretsecret00' };
    },
    'APITokenService/RevokeToken': (body) => {
      const id = (body as { id: string }).id;
      calls.revokes.push(id);
      const token = tokens.find((t) => t['id'] === id);
      if (!token) {
        return new ConnectFailure('not_found', 'api token not found', 404);
      }
      token['revokedAt'] = iso(0);
      token['revokedBy'] = 'admin';
      return { token };
    },
  };
}
