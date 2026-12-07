import { create, type MessageInitShape } from '@bufbuild/protobuf';
import { timestampFromDate } from '@bufbuild/protobuf/wkt';
import {
  AlertChannelSchema,
  AlertEventSchema,
  AlertEventType,
  AlertMetric,
  AlertOperator,
  AlertRuleSchema,
  AlertSchema,
  AlertSeverity,
  AlertSilenceSchema,
  AlertSmtpSecurity,
  AlertState,
  type Alert,
  type AlertChannel,
  type AlertEvent,
  type AlertRule,
  type AlertSilence,
} from '../../../gen/zenitdeck/api/v1/alerts_pb';

/** Reference time of the fixtures. */
export const T0 = new Date('2026-12-07T12:00:00Z');

/** `T0` plus `minutes`, as protobuf timestamp. */
export function at(minutes: number) {
  return timestampFromDate(new Date(T0.getTime() + minutes * 60_000));
}

/** A firing critical CPU alert for tests; `overrides` replaces top-level fields. */
export function testAlert(overrides: MessageInitShape<typeof AlertSchema> = {}): Alert {
  return create(AlertSchema, {
    id: 'a1',
    ruleId: 'r-cpu',
    ruleName: 'CPU hoch',
    serverId: 'srv-1',
    serverName: 'web-01',
    state: AlertState.FIRING,
    severity: AlertSeverity.CRITICAL,
    fingerprint: 'r-cpu/srv-1',
    value: 97.5,
    startedAt: at(-10),
    firingAt: at(-5),
    ...overrides,
  } as MessageInitShape<typeof AlertSchema>);
}

/** An event for {@link testAlert}. */
export function testEvent(type: AlertEventType, alert: Alert): AlertEvent {
  return create(AlertEventSchema, { type, alert, time: at(0) });
}

/** A CPU rule (> 90 % for 300 s) for tests. */
export function testRule(overrides: MessageInitShape<typeof AlertRuleSchema> = {}): AlertRule {
  return create(AlertRuleSchema, {
    id: 'r-cpu',
    name: 'CPU hoch',
    scope: { selector: { case: 'allServers', value: true } },
    condition: {
      kind: {
        case: 'metric',
        value: {
          metric: AlertMetric.CPU,
          operator: AlertOperator.GT,
          threshold: 90,
          forSeconds: 300,
        },
      },
    },
    severity: AlertSeverity.CRITICAL,
    channelIds: ['ch-mail'],
    repeatIntervalSeconds: 3600,
    enabled: true,
    sendResolved: true,
    ...overrides,
  } as MessageInitShape<typeof AlertRuleSchema>);
}

/** An SMTP channel with a stored password. */
export function testSmtpChannel(
  overrides: MessageInitShape<typeof AlertChannelSchema> = {},
): AlertChannel {
  return create(AlertChannelSchema, {
    id: 'ch-mail',
    name: 'Ops-Mail',
    enabled: true,
    config: {
      case: 'smtp',
      value: {
        host: 'mail.example.org',
        port: 587,
        security: AlertSmtpSecurity.STARTTLS,
        username: 'zenitdeck',
        hasPassword: true,
        from: 'zenitdeck@example.org',
        to: ['ops@example.org'],
      },
    },
    ...overrides,
  } as MessageInitShape<typeof AlertChannelSchema>);
}

/** A Discord channel with a stored webhook. */
export function testDiscordChannel(): AlertChannel {
  return create(AlertChannelSchema, {
    id: 'ch-discord',
    name: 'Discord #alerts',
    enabled: true,
    config: { case: 'discord', value: { hasWebhookUrl: true } },
  });
}

/** A silence for tests, active from `T0 - 1 min` to `T0 + 60 min` by default. */
export function testSilence(
  overrides: MessageInitShape<typeof AlertSilenceSchema> = {},
): AlertSilence {
  return create(AlertSilenceSchema, {
    id: 's1',
    ruleId: 'r-cpu',
    serverId: 'srv-1',
    startsAt: at(-1),
    endsAt: at(60),
    comment: 'Wartung DB',
    createdBy: 'ada',
    ...overrides,
  } as MessageInitShape<typeof AlertSilenceSchema>);
}
