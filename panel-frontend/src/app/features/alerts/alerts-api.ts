import { Injectable, inject } from '@angular/core';
import type { MessageInitShape } from '@bufbuild/protobuf';
import { timestampFromDate } from '@bufbuild/protobuf/wkt';
import { createClient } from '@connectrpc/connect';
import {
  AlertService,
  type AlertChannelSchema,
  type AlertRuleSchema,
  type Alert,
  type AlertChannel,
  type AlertEvent,
  type AlertRule,
  type AlertSilence,
  type AlertState,
} from '../../../gen/zenitdeck/api/v1/alerts_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';

/** A rule as the dialog builds it (init shape, no `$typeName`). */
export type RuleInit = MessageInitShape<typeof AlertRuleSchema>;
/** A channel as the dialog builds it (init shape, no `$typeName`). */
export type ChannelInit = MessageInitShape<typeof AlertChannelSchema>;

/** Options of {@link AlertsApi.watchAlerts}. */
export interface WatchOptions {
  readonly signal?: AbortSignal;
  /** Called once the panel answered with response headers, i.e. the stream is open. */
  readonly onOpen?: () => void;
}

/** Parameters of {@link AlertsApi.silence}. */
export interface SilenceParams {
  readonly ruleId: string;
  readonly serverId: string;
  readonly until: Date;
  readonly comment: string;
}

/** Result of {@link AlertsApi.testChannel}. */
export interface ChannelTestResult {
  readonly ok: boolean;
  /** Error description of the panel when `ok` is false (contains no secrets). */
  readonly error: string;
}

/** Typed access to `zenitdeck.api.v1.AlertService`. */
@Injectable({ providedIn: 'root' })
export class AlertsApi {
  private readonly client = createClient(AlertService, inject(CONNECT_TRANSPORT));

  /** Alerts in the given states, newest first, at most `limit` (one page). */
  async listAlerts(
    states: readonly AlertState[],
    limit: number,
    signal?: AbortSignal,
  ): Promise<Alert[]> {
    const res = await this.client.listAlerts({ states: [...states], pageSize: limit }, { signal });
    return res.alerts;
  }

  /** Streams alert state changes; ends when the panel closes the stream or `signal` aborts. */
  watchAlerts(options: WatchOptions = {}): AsyncIterable<AlertEvent> {
    return this.client.watchAlerts(
      {},
      { signal: options.signal, onHeader: () => options.onOpen?.() },
    );
  }

  /** Acknowledges an open alert and returns it updated. */
  async acknowledge(alertId: string, comment: string): Promise<Alert | undefined> {
    const res = await this.client.acknowledgeAlert({ alertId, comment });
    return res.alert;
  }

  /** Silences the notifications of a rule and/or a server until `until`. */
  async silence(params: SilenceParams): Promise<AlertSilence | undefined> {
    const res = await this.client.silenceAlerts({
      ruleId: params.ruleId,
      serverId: params.serverId,
      until: timestampFromDate(params.until),
      comment: params.comment,
    });
    return res.silence;
  }

  /** Active silences. */
  async listSilences(signal?: AbortSignal): Promise<AlertSilence[]> {
    const res = await this.client.listSilences({ includeExpired: false }, { signal });
    return res.silences;
  }

  /** Ends a silence immediately. */
  async deleteSilence(id: string): Promise<void> {
    await this.client.deleteSilence({ id });
  }

  async listRules(signal?: AbortSignal): Promise<AlertRule[]> {
    const res = await this.client.listRules({}, { signal });
    return res.rules;
  }

  async createRule(rule: RuleInit): Promise<AlertRule | undefined> {
    const res = await this.client.createRule({ rule });
    return res.rule;
  }

  async updateRule(rule: RuleInit): Promise<AlertRule | undefined> {
    const res = await this.client.updateRule({ rule });
    return res.rule;
  }

  async deleteRule(id: string): Promise<void> {
    await this.client.deleteRule({ id });
  }

  async listChannels(signal?: AbortSignal): Promise<AlertChannel[]> {
    const res = await this.client.listChannels({}, { signal });
    return res.channels;
  }

  async createChannel(channel: ChannelInit): Promise<AlertChannel | undefined> {
    const res = await this.client.createChannel({ channel });
    return res.channel;
  }

  async updateChannel(channel: ChannelInit): Promise<AlertChannel | undefined> {
    const res = await this.client.updateChannel({ channel });
    return res.channel;
  }

  async deleteChannel(id: string): Promise<void> {
    await this.client.deleteChannel({ id });
  }

  /** Sends a test message through a channel. */
  async testChannel(channelId: string): Promise<ChannelTestResult> {
    const res = await this.client.testChannel({ channelId });
    return { ok: res.ok, error: res.error };
  }
}
