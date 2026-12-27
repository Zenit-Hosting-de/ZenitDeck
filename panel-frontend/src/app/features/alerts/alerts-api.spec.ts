import { TestBed } from '@angular/core/testing';
import { createRouterTransport } from '@connectrpc/connect';
import { toDate } from '../../core/format';
import {
  AlertEventType,
  AlertMetric,
  AlertOperator,
  AlertService,
  AlertSeverity,
  AlertState,
  type AlertEvent,
} from '../../../gen/zenitdeck/api/v1/alerts_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { AlertsApi, type ChannelInit, type RuleInit } from './alerts-api';
import { T0, testAlert, testDiscordChannel, testEvent, testRule, testSilence } from './testing';

function setup() {
  const captured: Record<string, unknown> = {};
  const alert = testAlert();
  const rule = testRule();
  const channel = testDiscordChannel();
  const silence = testSilence();
  const event = testEvent(AlertEventType.FIRING, alert);

  const transport = createRouterTransport((router) =>
    router.service(AlertService, {
      listAlerts: (req, ctx) => {
        captured['listAlerts'] = { states: req.states, pageSize: req.pageSize, aborted: ctx.signal.aborted };
        return { alerts: [alert] };
      },
      async *watchAlerts(_req, ctx) {
        captured['watchAborted'] = ctx.signal.aborted;
        yield event;
      },
      acknowledgeAlert: (req) => {
        captured['acknowledge'] = { alertId: req.alertId, comment: req.comment };
        return { alert };
      },
      silenceAlerts: (req) => {
        captured['silence'] = {
          ruleId: req.ruleId,
          serverId: req.serverId,
          until: req.until,
          comment: req.comment,
        };
        return { silence };
      },
      listSilences: (req, ctx) => {
        captured['listSilences'] = {
          includeExpired: req.includeExpired,
          aborted: ctx.signal.aborted,
        };
        return { silences: [silence] };
      },
      deleteSilence: (req) => {
        captured['deleteSilence'] = req.id;
        return {};
      },
      listRules: (_req, ctx) => {
        captured['listRules'] = { aborted: ctx.signal.aborted };
        return { rules: [rule] };
      },
      createRule: (req) => {
        captured['createRule'] = req.rule;
        return { rule };
      },
      updateRule: (req) => {
        captured['updateRule'] = req.rule;
        return { rule };
      },
      deleteRule: (req) => {
        captured['deleteRule'] = req.id;
        return {};
      },
      listChannels: (_req, ctx) => {
        captured['listChannels'] = { aborted: ctx.signal.aborted };
        return { channels: [channel] };
      },
      createChannel: (req) => {
        captured['createChannel'] = req.channel;
        return { channel };
      },
      updateChannel: (req) => {
        captured['updateChannel'] = req.channel;
        return { channel };
      },
      deleteChannel: (req) => {
        captured['deleteChannel'] = req.id;
        return {};
      },
      testChannel: (req) => {
        captured['testChannel'] = req.channelId;
        return { ok: false, error: '535 invalid credentials' };
      },
    }),
  );

  TestBed.configureTestingModule({
    providers: [{ provide: CONNECT_TRANSPORT, useValue: transport }],
  });
  return { api: TestBed.inject(AlertsApi), captured, alert, rule, channel, silence, event };
}

describe('AlertsApi', () => {
  it('lists alerts with cloned states and pageSize', async () => {
    const { api, captured, alert } = setup();
    const states = [AlertState.FIRING, AlertState.PENDING];
    const controller = new AbortController();
    const res = await api.listAlerts(states, 42, controller.signal);
    expect(res).toEqual([alert]);
    expect(captured['listAlerts']).toEqual({
      states: [AlertState.FIRING, AlertState.PENDING],
      pageSize: 42,
      aborted: false,
    });
  });

  it('streams alerts and calls onOpen when response headers arrive', async () => {
    const { api, event } = setup();
    const onOpen = vi.fn();
    const received: AlertEvent[] = [];
    for await (const item of api.watchAlerts({ onOpen })) {
      received.push(item);
    }
    expect(onOpen).toHaveBeenCalledTimes(1);
    expect(received).toEqual([event]);
  });

  it('supports watchAlerts with default options', async () => {
    const { api, event } = setup();
    const received: AlertEvent[] = [];
    for await (const item of api.watchAlerts()) {
      received.push(item);
    }
    expect(received).toEqual([event]);
  });

  it('acknowledges an alert and returns the updated alert', async () => {
    const { api, captured, alert } = setup();
    expect(await api.acknowledge('a1', 'ich schaue')).toEqual(alert);
    expect(captured['acknowledge']).toEqual({ alertId: 'a1', comment: 'ich schaue' });
  });

  it('creates, lists (non-expired only), and deletes silences', async () => {
    const { api, captured, silence } = setup();
    const res = await api.silence({
      ruleId: 'r-cpu',
      serverId: 'srv-1',
      until: T0,
      comment: 'Wartung',
    });
    expect(res).toEqual(silence);
    const req = captured['silence'] as {
      ruleId: string;
      serverId: string;
      until: Parameters<typeof toDate>[0];
      comment: string;
    };
    expect(req.ruleId).toBe('r-cpu');
    expect(req.serverId).toBe('srv-1');
    expect(req.comment).toBe('Wartung');
    expect(toDate(req.until)?.getTime()).toBe(T0.getTime());

    expect(await api.listSilences()).toEqual([silence]);
    expect(captured['listSilences']).toEqual({ includeExpired: false, aborted: false });

    await api.deleteSilence('s1');
    expect(captured['deleteSilence']).toBe('s1');
  });

  it('manages rules via list, create, update, and delete', async () => {
    const { api, captured, rule } = setup();
    const init: RuleInit = {
      id: '',
      name: 'CPU',
      scope: { selector: { case: 'allServers', value: true } },
      condition: {
        kind: {
          case: 'metric',
          value: { metric: AlertMetric.CPU, operator: AlertOperator.GT, threshold: 90, forSeconds: 60 },
        },
      },
      severity: AlertSeverity.WARNING,
      enabled: true,
    };
    expect(await api.listRules()).toEqual([rule]);
    expect(await api.createRule(init)).toEqual(rule);
    expect(await api.updateRule({ ...init, id: 'r-cpu' })).toEqual(rule);
    await api.deleteRule('r-cpu');

    expect((captured['createRule'] as { name: string }).name).toBe('CPU');
    expect((captured['updateRule'] as { id: string }).id).toBe('r-cpu');
    expect(captured['deleteRule']).toBe('r-cpu');
  });

  it('manages channels and returns test results without dropping error text', async () => {
    const { api, captured, channel } = setup();
    const init: ChannelInit = {
      id: '',
      name: 'Discord',
      enabled: true,
      config: { case: 'discord', value: { webhookUrl: 'https://discord.com/api/webhooks/1/abc' } },
    };
    expect(await api.listChannels()).toEqual([channel]);
    expect(await api.createChannel(init)).toEqual(channel);
    expect(await api.updateChannel({ ...init, id: 'ch-discord' })).toEqual(channel);
    await api.deleteChannel('ch-discord');

    expect(await api.testChannel('ch-discord')).toEqual({
      ok: false,
      error: '535 invalid credentials',
    });
    expect((captured['createChannel'] as { name: string }).name).toBe('Discord');
    expect((captured['updateChannel'] as { id: string }).id).toBe('ch-discord');
    expect(captured['deleteChannel']).toBe('ch-discord');
    expect(captured['testChannel']).toBe('ch-discord');
  });
});
