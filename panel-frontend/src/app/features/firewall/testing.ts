import { create, type DescMessage, type MessageInitShape } from '@bufbuild/protobuf';
import { timestampFromDate } from '@bufbuild/protobuf/wkt';
import {
  FirewallApplySchema,
  FirewallApplyState,
  FirewallDirection,
  FirewallPolicy,
  FirewallProtocol,
  FirewallRuleSchema,
  FirewallRulesetDiffSchema,
  FirewallRulesetSchema,
  FirewallTemplateSchema,
  FirewallVerdict,
  FirewallWarningKind,
  FirewallWarningSchema,
  FirewallWarningSeverity,
  GetFirewallResponseSchema,
  PlanFirewallResponseSchema,
  type FirewallApply,
  type FirewallRule,
  type FirewallRuleset,
  type FirewallTemplate,
  type FirewallWarning,
  type GetFirewallResponse,
  type PlanFirewallResponse,
} from '../../../gen/zenitdeck/api/v1/firewall_pb';

type Init<S extends DescMessage> = MessageInitShape<S>;

/** A rule for tests: incoming SSH accepted from 192.0.2.0/24. */
export function testRule(overrides: Init<typeof FirewallRuleSchema> = {}): FirewallRule {
  return create(FirewallRuleSchema, {
    id: 'ssh',
    direction: FirewallDirection.IN,
    action: FirewallVerdict.ACCEPT,
    protocol: FirewallProtocol.TCP,
    ports: [{ from: 22, to: 0 }],
    sources: ['192.0.2.0/24'],
    comment: 'SSH admin',
    ...overrides,
  });
}

/** A ruleset for tests: drop incoming, SSH and HTTP/HTTPS allowed. */
export function testRuleset(overrides: Init<typeof FirewallRulesetSchema> = {}): FirewallRuleset {
  return create(FirewallRulesetSchema, {
    inputPolicy: FirewallPolicy.DROP,
    forwardPolicy: FirewallPolicy.UNSPECIFIED,
    rules: [
      testRule(),
      testRule({
        id: 'web',
        ports: [
          { from: 80, to: 0 },
          { from: 443, to: 0 },
        ],
        sources: [],
        comment: 'Web',
      }),
    ],
    ...overrides,
  });
}

/** A lockout warning: SSH blocked by the default policy. */
export function testWarning(overrides: Init<typeof FirewallWarningSchema> = {}): FirewallWarning {
  return create(FirewallWarningSchema, {
    code: 'ssh_blocked',
    kind: FirewallWarningKind.SSH,
    severity: FirewallWarningSeverity.BLOCKED,
    direction: FirewallDirection.IN,
    protocol: FirewallProtocol.TCP,
    port: 22,
    ruleIndex: -1,
    message: 'SSH (22/tcp) is blocked for every address',
    ...overrides,
  });
}

/** GetFirewall of a connected nftables server. */
export function testState(
  overrides: Init<typeof GetFirewallResponseSchema> = {},
): GetFirewallResponse {
  return create(GetFirewallResponseSchema, {
    serverId: 'srv-1',
    connected: true,
    backend: 'nftables',
    managed: true,
    active: true,
    ruleset: testRuleset(),
    rulesetHash: 'abc123def4567890abc',
    unmanagedRules: ['table inet docker { chain forward { ... } }'],
    observedAt: timestampFromDate(new Date('2026-12-07T11:55:00Z')),
    ...overrides,
  });
}

/** A plan with one added rule and a rendered diff. */
export function testPlan(
  overrides: Init<typeof PlanFirewallResponseSchema> = {},
): PlanFirewallResponse {
  return create(PlanFirewallResponseSchema, {
    ruleset: testRuleset(),
    rulesetHash: 'new-hash',
    currentKnown: true,
    diff: create(FirewallRulesetDiffSchema, {
      added: [
        testRule({
          id: 'dns',
          protocol: FirewallProtocol.UDP,
          ports: [{ from: 53, to: 0 }],
          sources: [],
          comment: 'DNS',
        }),
      ],
      removed: [],
      unchanged: false,
    }),
    warnings: [],
    requiresConfirmation: false,
    backend: 'nftables',
    rendered: 'table inet zenitdeck {\n  chain input {\n  }\n}\n',
    nativeDiff:
      '--- current\n+++ planned\n@@ -1,2 +1,3 @@\n chain input {\n+  udp dport 53 accept\n }\n',
    ...overrides,
  });
}

/** An apply waiting for its confirmation, deadline 60 s after `now`. */
export function testApply(
  overrides: Init<typeof FirewallApplySchema> = {},
  now = new Date(),
): FirewallApply {
  return create(FirewallApplySchema, {
    id: 'apply-1',
    serverId: 'srv-1',
    state: FirewallApplyState.APPLIED,
    rollbackAfterSeconds: 60,
    rollbackDeadline: timestampFromDate(new Date(now.getTime() + 60_000)),
    jobId: 'job-1',
    createdBy: 'admin',
    createdAt: timestampFromDate(now),
    ...overrides,
  });
}

/** A template for tests. */
export function testTemplate(
  overrides: Init<typeof FirewallTemplateSchema> = {},
): FirewallTemplate {
  return create(FirewallTemplateSchema, {
    id: 'tpl-1',
    name: 'webserver',
    description: 'SSH and web',
    ruleset: testRuleset(),
    createdBy: 'admin',
    createdAt: timestampFromDate(new Date('2026-12-01T08:00:00Z')),
    ...overrides,
  });
}
