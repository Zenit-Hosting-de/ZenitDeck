import { ChangeDetectionStrategy, Component, computed, inject, input, output } from '@angular/core';
import { RouterLink } from '@angular/router';
import { firstValueFrom } from 'rxjs';
import {
  ZBadge,
  ZButton,
  ZDialog,
  ZEmptyState,
  ZNum,
  ZPanel,
  ZTable,
  ZTableContainer,
  ZToast,
} from 'zenit-ui';
import type { PluginStatus, RedisSentinelStatus } from '../../../gen/zenitdeck/api/v1/clusterplugins_pb';
import { Session } from '../../core/auth/session';
import type { PluginActionResult } from './cluster-plugins-api';
import { CLUSTER_PLUGINS_SETTINGS } from './cluster-plugins-settings';
import { hostPort, redisMasterBadge } from './plugin-model';
import { RedisFailoverDialog, type RedisFailoverData } from './redis-failover-dialog';
import { TEXTE } from '../../i18n/texte';

/**
 * Redis Sentinel view: the monitored masters with replicas, sentinels and
 * quorum, a forced failover per master (role operator, typed cluster name)
 * and the Sentinel instance per member. Emits `changed` after a failover.
 */
@Component({
  selector: 'app-redis-plugin-status',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [RouterLink, ZBadge, ZButton, ZEmptyState, ZNum, ZPanel, ZTable, ZTableContainer],
  template: `
    @if (redis(); as r) {
      <div class="z-stack">
        <z-panel [title]="L.masters" headingLevel="3" flush>
          @if (r.masters.length === 0) {
            <z-empty-state [title]="L.keineMaster" />
          } @else {
            <z-table-container [ariaLabel]="L.mastersRegion">
              <table zTable>
                <thead>
                  <tr>
                    <th>{{ L.spalten.name }}</th>
                    <th>{{ L.spalten.adresse }}</th>
                    <th zNum>{{ L.spalten.replikate }}</th>
                    <th zNum>{{ L.spalten.sentinels }}</th>
                    <th>{{ L.spalten.quorum }}</th>
                    <th>{{ L.spalten.flags }}</th>
                    @if (canOperate()) {
                      <th><span class="z-visually-hidden">{{ L.spalten.aktionen }}</span></th>
                    }
                  </tr>
                </thead>
                <tbody>
                  @for (m of r.masters; track m.name) {
                    <tr data-testid="redis-master">
                      <td class="z-mono">{{ m.name }}</td>
                      <td class="z-mono">
                        <z-badge [status]="badge(m)" dot>{{ hostPort(m.ip, m.port) }}</z-badge>
                      </td>
                      <td zNum>{{ m.numReplicas }}</td>
                      <td zNum>{{ m.numOtherSentinels + 1 }}</td>
                      <td>
                        {{ L.quorumWert(m.quorum) }}
                        @if (!m.quorumOk) {
                          <div class="caption">{{ m.quorumMessage || L.quorumFehlt }}</div>
                        }
                      </td>
                      <td class="z-mono">{{ m.flags.join(',') || '–' }}</td>
                      @if (canOperate()) {
                        <td>
                          @if (valid(m.name)) {
                            <button
                              zBtn="secondary"
                              size="sm"
                              type="button"
                              [attr.aria-label]="L.aktionFailover(m.name)"
                              (click)="failover(m.name)"
                            >
                              {{ L.failover }}
                            </button>
                          }
                        </td>
                      }
                    </tr>
                  }
                </tbody>
              </table>
            </z-table-container>
          }
        </z-panel>
        <z-panel [title]="L.sentinelsTitel" headingLevel="3" flush>
          <z-table-container [ariaLabel]="L.sentinelsRegion">
            <table zTable>
              <thead>
                <tr>
                  <th>{{ L.sspalten.server }}</th>
                  <th>{{ L.sspalten.erreichbar }}</th>
                  <th zNum>{{ L.sspalten.masters }}</th>
                  <th>{{ L.sspalten.fehler }}</th>
                </tr>
              </thead>
              <tbody>
                @for (s of r.sentinels; track s.serverId) {
                  <tr data-testid="redis-sentinel">
                    <td>
                      <a [routerLink]="['/servers', s.serverId]">{{ s.serverName || s.serverId }}</a>
                    </td>
                    <td>
                      <z-badge [status]="s.reachable ? 'success' : 'danger'" dot>
                        {{ s.reachable ? L.erreichbar : L.nichtErreichbar }}
                      </z-badge>
                    </td>
                    <td zNum>{{ s.masters }}</td>
                    <td class="caption">{{ s.error || '–' }}</td>
                  </tr>
                }
              </tbody>
            </table>
          </z-table-container>
        </z-panel>
      </div>
    }
  `,
})
export class RedisPluginStatus {
  /** Status of a cluster of type "ha-redis-sentinel" (GetPluginStatus). */
  readonly status = input.required<PluginStatus>();
  /** Emitted after a successful failover. */
  readonly changed = output<PluginActionResult>();

  private readonly dialog = inject(ZDialog);
  private readonly toast = inject(ZToast);
  private readonly masterPattern = new RegExp(inject(CLUSTER_PLUGINS_SETTINGS).redisMasterPattern);
  protected readonly canOperate = inject(Session).canOperate;

  protected readonly L = TEXTE.clusterPlugins.redis;
  protected readonly badge = redisMasterBadge;
  protected readonly hostPort = hostPort;
  protected readonly redis = computed<RedisSentinelStatus | undefined>(() => {
    const d = this.status().detail;
    return d.case === 'redis' ? d.value : undefined;
  });

  protected valid(name: string): boolean {
    return this.masterPattern.test(name);
  }

  protected async failover(masterName: string): Promise<void> {
    const ref = this.dialog.open<PluginActionResult, RedisFailoverData>(RedisFailoverDialog, {
      data: { clusterId: this.status().clusterId, clusterName: this.status().clusterName, masterName },
    });
    const res = await firstValueFrom(ref.closed, { defaultValue: undefined });
    if (res) {
      this.toast.success(this.L.erfolg(res.message));
      this.changed.emit(res);
    }
  }
}
