import { Injectable, inject } from '@angular/core';
import { timestampFromDate } from '@bufbuild/protobuf/wkt';
import { createClient } from '@connectrpc/connect';
import type { MetricSample } from '../../../gen/zenitdeck/agent/v1/metrics_pb';
import {
  MetricField,
  MetricsService,
  type Series,
  type WatchLatestResponse,
} from '../../../gen/zenitdeck/api/v1/metrics_pb';
import { CONNECT_TRANSPORT } from './transport';

/** Parameters of {@link MetricsApi.queryRange}. */
export interface RangeParams {
  readonly serverId: string;
  readonly from: Date;
  readonly to: Date;
  /** Bucket width in seconds; 0 lets the panel choose. */
  readonly stepSeconds?: number;
  /** Requested fields; empty asks for all of them. */
  readonly fields: readonly MetricField[];
  /** Adds one used-percent series per mountpoint. */
  readonly includeDisks: boolean;
}

/** Options of {@link MetricsApi.watchLatest}. */
export interface WatchOptions {
  readonly signal?: AbortSignal;
  /** Called once the panel answered with response headers, i.e. the stream is open. */
  readonly onOpen?: () => void;
}

/** Typed access to `zenitdeck.api.v1.MetricsService`. */
@Injectable({ providedIn: 'root' })
export class MetricsApi {
  private readonly client = createClient(MetricsService, inject(CONNECT_TRANSPORT));

  /** Latest sample per server; empty `serverIds` asks for all servers. */
  async getLatest(serverIds: readonly string[], signal?: AbortSignal): Promise<Map<string, MetricSample>> {
    const res = await this.client.getLatest({ serverIds: [...serverIds] }, { signal });
    return new Map(Object.entries(res.latest));
  }

  /** Time series of one server between `from` and `to`. */
  async queryRange(params: RangeParams, signal?: AbortSignal): Promise<Series[]> {
    const res = await this.client.queryRange(
      {
        serverId: params.serverId,
        from: timestampFromDate(params.from),
        to: timestampFromDate(params.to),
        stepSeconds: params.stepSeconds ?? 0,
        fields: [...params.fields],
        includeDisks: params.includeDisks,
      },
      { signal },
    );
    return res.series;
  }

  /**
   * Streams every new sample of the given servers (all servers when empty),
   * starting with the current latest values. Ends when the panel closes the
   * stream or `options.signal` aborts.
   */
  watchLatest(serverIds: readonly string[], options: WatchOptions = {}): AsyncIterable<WatchLatestResponse> {
    return this.client.watchLatest(
      { serverIds: [...serverIds] },
      { signal: options.signal, onHeader: () => options.onOpen?.() },
    );
  }
}
