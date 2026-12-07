import { Injectable, inject } from '@angular/core';
import { timestampFromDate } from '@bufbuild/protobuf/wkt';
import { createClient } from '@connectrpc/connect';
import {
  K8sMetricField,
  K8sMetricScope,
  K8sMonitoringService,
  type K8sClusterHealth,
  type ListK8sProblemsResponse,
  type QueryK8sClusterMetricsResponse,
  type WatchK8sClusterHealthResponse,
} from '../../../gen/zenitdeck/api/v1/k8smonitoring_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';

/** Parameters of {@link K8sMonitoringApi.queryMetrics}. */
export interface MetricsQuery {
  readonly clusterId: string;
  readonly from: Date;
  readonly to: Date;
  readonly scope: K8sMetricScope;
  readonly fields: readonly K8sMetricField[];
  /** Node names or "<namespace>/<pod>"; empty: all. */
  readonly objects?: readonly string[];
  /** 0: panel chooses. */
  readonly stepSeconds?: number;
}

/** Typed access to `zenitdeck.api.v1.K8sMonitoringService`. */
@Injectable({ providedIn: 'root' })
export class K8sMonitoringApi {
  private readonly client = createClient(K8sMonitoringService, inject(CONNECT_TRANSPORT));

  async getHealth(clusterId: string, signal?: AbortSignal): Promise<K8sClusterHealth> {
    const res = await this.client.getClusterHealth({ clusterId }, { signal });
    if (!res.health) {
      throw new Error(`GetClusterHealth returned no health for ${clusterId}`);
    }
    return res.health;
  }

  listProblems(clusterId: string, signal?: AbortSignal): Promise<ListK8sProblemsResponse> {
    return this.client.listProblems({ clusterId, minSeverity: '', kinds: [] }, { signal });
  }

  queryMetrics(q: MetricsQuery, signal?: AbortSignal): Promise<QueryK8sClusterMetricsResponse> {
    return this.client.queryClusterMetrics(
      {
        clusterId: q.clusterId,
        from: timestampFromDate(q.from),
        to: timestampFromDate(q.to),
        stepSeconds: q.stepSeconds ?? 0,
        scope: q.scope,
        objects: [...(q.objects ?? [])],
        fields: [...q.fields],
      },
      { signal },
    );
  }

  /** Server stream of the cluster health; `onOpen` fires when the response headers arrive. */
  watchHealth(
    clusterId: string,
    options: { signal: AbortSignal; onOpen: () => void },
  ): AsyncIterable<WatchK8sClusterHealthResponse> {
    return this.client.watchClusterHealth(
      { clusterId },
      { signal: options.signal, onHeader: () => options.onOpen() },
    );
  }
}
