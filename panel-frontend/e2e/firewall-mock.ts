import { expect, type Page } from '@playwright/test';
import { ConnectFailure, ConnectStream, type ConnectHandler } from './connect-mock';

/**
 * Mock data and handlers for the firewall e2e tests (FirewallService), on top
 * of the generic Connect mock in connect-mock.ts. Messages are in the proto3
 * JSON form (enums as names, 64-bit integers as strings). The mock keeps the
 * applied ruleset and the applies, so a confirmed apply shows up in the next
 * GetFirewall.
 */

export type MockRole = 'ROLE_READONLY' | 'ROLE_OPERATOR' | 'ROLE_ADMIN';

export function user(role: MockRole) {
  return { id: 'u1', username: 'ada', displayName: 'Ada Admin', role };
}

export const SERVER = {
  id: 'srv-1',
  name: 'web-01',
  status: 'SERVER_STATUS_ONLINE',
  labels: { env: 'prod' },
  agentVersion: '0.1.0',
  lastSeenAt: new Date().toISOString(),
  createdAt: '2026-12-01T08:00:00Z',
};

export const RULESET = {
  inputPolicy: 'FIREWALL_POLICY_DROP',
  rules: [
    {
      id: 'ssh',
      direction: 'FIREWALL_DIRECTION_IN',
      action: 'FIREWALL_VERDICT_ACCEPT',
      protocol: 'FIREWALL_PROTOCOL_TCP',
      ports: [{ from: 22 }],
      sources: ['192.0.2.0/24'],
      comment: 'SSH admin',
    },
    {
      id: 'web',
      direction: 'FIREWALL_DIRECTION_IN',
      action: 'FIREWALL_VERDICT_ACCEPT',
      protocol: 'FIREWALL_PROTOCOL_TCP',
      ports: [{ from: 80 }, { from: 443 }],
      comment: 'Web',
    },
  ],
};

export const TEMPLATES = [
  {
    id: 'tpl-1',
    name: 'webserver',
    description: 'SSH and web',
    ruleset: RULESET,
    createdBy: 'ada',
    createdAt: '2026-12-01T08:00:00Z',
    updatedAt: '2026-12-02T09:30:00Z',
  },
];

const SSH_WARNING = {
  code: 'ssh_blocked',
  kind: 'FIREWALL_WARNING_KIND_SSH',
  severity: 'FIREWALL_WARNING_SEVERITY_BLOCKED',
  direction: 'FIREWALL_DIRECTION_IN',
  protocol: 'FIREWALL_PROTOCOL_TCP',
  port: 22,
  ruleIndex: -1,
  message: 'SSH (22/tcp) is blocked for every address',
};

type Rule = { comment?: string; ports?: { from: number }[] } & Record<string, unknown>;
type Ruleset = { inputPolicy?: string; rules?: Rule[] } & Record<string, unknown>;

/** Requests the handlers received, for assertions. */
export interface FirewallCalls {
  plans: Record<string, unknown>[];
  applies: Record<string, unknown>[];
  rollbacks: Record<string, unknown>[];
  createdTemplates: Record<string, unknown>[];
  totp: string[];
}

export function newCalls(): FirewallCalls {
  return { plans: [], applies: [], rollbacks: [], createdTemplates: [], totp: [] };
}

/** Options of {@link firewallHandlers}. */
export interface FirewallMockOptions {
  role?: MockRole;
  /** Final state the apply reaches after `statusPolls` GetApplyStatus calls. */
  outcome?: 'FIREWALL_APPLY_STATE_CONFIRMED' | 'FIREWALL_APPLY_STATE_ROLLED_BACK';
  statusPolls?: number;
}

/** Lockout warnings when SSH (port 22) is no longer accepted by any rule. */
function warningsFor(ruleset: Ruleset): unknown[] {
  const sshOpen = (ruleset.rules ?? []).some((r) => (r.ports ?? []).some((p) => p.from === 22));
  return sshOpen || ruleset.inputPolicy === 'FIREWALL_POLICY_ACCEPT' ? [] : [SSH_WARNING];
}

function nativeDiff(ruleset: Ruleset): string {
  const lines = (ruleset.rules ?? []).map(
    (r) =>
      ` tcp dport { ${(r.ports ?? []).map((p) => p.from).join(', ')} } accept # ${r.comment ?? ''}`,
  );
  return [
    '--- current',
    '+++ planned',
    '@@ -1,4 +1,3 @@',
    ' chain input {',
    ...lines,
    '-  tcp dport 80 accept',
    ' }',
  ].join('\n');
}

/** Handlers for auth, servers and FirewallService. */
export function firewallHandlers(
  calls: FirewallCalls,
  options: FirewallMockOptions = {},
): Record<string, ConnectHandler> {
  const role = options.role ?? 'ROLE_ADMIN';
  let signedIn = false;
  let current: Ruleset = RULESET;
  let polls = 0;
  let applyCounter = 0;
  let pending:
    | { id: string; ruleset: Ruleset; warnings: unknown[]; templateName: string; rollback: number }
    | undefined;

  const applyMessage = () => {
    if (!pending) {
      return undefined;
    }
    const finalState = options.outcome ?? 'FIREWALL_APPLY_STATE_CONFIRMED';
    const done = polls >= (options.statusPolls ?? 2);
    if (done && finalState === 'FIREWALL_APPLY_STATE_CONFIRMED') {
      current = pending.ruleset;
    }
    return {
      id: pending.id,
      serverId: 'srv-1',
      state: done ? finalState : 'FIREWALL_APPLY_STATE_APPLIED',
      ruleset: pending.ruleset,
      warnings: pending.warnings,
      templateName: pending.templateName,
      rollbackAfterSeconds: pending.rollback,
      rollbackDeadline: new Date(Date.now() + pending.rollback * 1000).toISOString(),
      jobId: `job-${pending.id}`,
      createdBy: 'ada',
      createdAt: new Date().toISOString(),
      error:
        done && finalState === 'FIREWALL_APPLY_STATE_ROLLED_BACK'
          ? 'no confirmation over a new connection before the deadline'
          : '',
    };
  };

  return {
    'AuthService/Me': () =>
      signedIn ? { user: user(role) } : new ConnectFailure('unauthenticated', 'no session', 401),
    'AuthService/Login': () => ({ mfaRequired: true }),
    'AuthService/VerifyTotp': (body) => {
      const code = (body as { code?: string }).code ?? '';
      if (signedIn) {
        calls.totp.push(code);
        if (code !== '654321') {
          return new ConnectFailure('unauthenticated', 'invalid credentials', 401);
        }
      }
      signedIn = true;
      return { user: user(role) };
    },
    'ServerService/ListServers': () => ({ servers: [SERVER] }),
    'ServerService/GetServer': () => ({ server: SERVER }),
    'MetricsService/GetLatest': () => ({ latest: {} }),
    'MetricsService/QueryRange': () => ({ series: [] }),
    'MetricsService/WatchLatest': () => new ConnectStream([]),
    'FirewallService/GetFirewall': () => ({
      serverId: 'srv-1',
      connected: true,
      backend: 'nftables',
      managed: true,
      active: true,
      ruleset: current,
      rulesetHash: 'hash-current',
      unmanagedRules: ['table inet docker { chain forward { ... } }'],
      observedAt: new Date().toISOString(),
    }),
    'FirewallService/PlanFirewall': (body) => {
      const req = body as { serverId: string; ruleset?: Ruleset; templateName?: string };
      calls.plans.push(req);
      const ruleset =
        req.ruleset ?? TEMPLATES.find((t) => t.name === req.templateName)?.ruleset ?? {};
      const warnings = warningsFor(ruleset);
      return {
        ruleset,
        rulesetHash: 'hash-planned',
        current,
        currentKnown: true,
        diff: {
          added: [],
          removed: (current.rules ?? []).filter(
            (r) => !(ruleset.rules ?? []).some((n) => n.comment === r.comment),
          ),
        },
        warnings,
        requiresConfirmation: warnings.length > 0,
        backend: 'nftables',
        rendered:
          'table inet zenitdeck {\n  chain input {\n    type filter hook input priority 0;\n  }\n}',
        nativeDiff: nativeDiff(ruleset),
      };
    },
    'FirewallService/ApplyFirewall': (body) => {
      const req = body as {
        ruleset?: Ruleset;
        templateName?: string;
        rollbackAfterSeconds?: number;
        force?: boolean;
        confirmName?: string;
      };
      calls.applies.push(req);
      const ruleset =
        req.ruleset ?? TEMPLATES.find((t) => t.name === req.templateName)?.ruleset ?? {};
      const warnings = warningsFor(ruleset);
      if (warnings.length > 0 && (!req.force || req.confirmName !== 'web-01')) {
        return new ConnectFailure(
          'failed_precondition',
          'confirm_name does not match the server name',
          400,
        );
      }
      polls = 0;
      pending = {
        id: `apply-${++applyCounter}`,
        ruleset,
        warnings,
        templateName: req.templateName ?? '',
        rollback: req.rollbackAfterSeconds ?? 60,
      };
      return { applyId: pending.id, jobId: `job-${pending.id}`, warnings };
    },
    'FirewallService/GetApplyStatus': () => {
      polls++;
      return { apply: applyMessage() };
    },
    'FirewallService/ListApplies': () => ({
      applies: pending ? [applyMessage()] : [],
    }),
    'FirewallService/RollbackFirewall': (body) => {
      calls.rollbacks.push(body as Record<string, unknown>);
      return { apply: applyMessage() };
    },
    'FirewallService/ListTemplates': () => ({ templates: TEMPLATES }),
    'FirewallService/CreateTemplate': (body) => {
      calls.createdTemplates.push(body as Record<string, unknown>);
      const req = body as { name: string; description: string; ruleset: Ruleset };
      return { template: { id: 'tpl-new', ...req, createdAt: new Date().toISOString() } };
    },
    'UpdateService/GetJob': (body) => ({
      job: {
        id: (body as { jobId: string }).jobId,
        kind: 'firewall.apply',
        state: 'JOB_STATE_RUNNING',
        targetKind: 'server',
        targetId: 'srv-1',
        createdAt: new Date().toISOString(),
        percent: -1,
      },
    }),
    'UpdateService/WatchJob': () => new ConnectStream([]),
  };
}

/** Logs in through the mocked two-step login and lands on the server overview. */
export async function login(page: Page): Promise<void> {
  await page.goto('/');
  await expect(page).toHaveURL(/\/login/);
  await page.getByLabel('Benutzername').fill('ada');
  await page.getByLabel('Passwort').fill('geheim');
  await page.getByRole('button', { name: 'Weiter' }).click();
  await page.getByLabel('Einmalcode').fill('123456');
  await page.getByRole('button', { name: 'Anmelden' }).click();
  await expect(page).toHaveURL(/\/servers$/);
}
