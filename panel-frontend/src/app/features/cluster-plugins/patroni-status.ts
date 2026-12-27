import { ChangeDetectionStrategy, Component, computed, inject, input, output } from '@angular/core';
import { RouterLink } from '@angular/router';
import { firstValueFrom } from 'rxjs';
import {
  ZAlert,
  ZBadge,
  ZButton,
  ZDialog,
  ZEmptyState,
  ZIcon,
  ZMetric,
  ZMetrics,
  ZNum,
  ZPanel,
  ZPanelActions,
  ZTable,
  ZTableContainer,
  ZToast,
} from 'zenit-ui';
import type { PatroniStatus, PluginStatus } from '../../../gen/zenitdeck/api/v1/clusterplugins_pb';
import { Session } from '../../core/auth/session';
import { formatBytes } from '../../core/format';
import { APP_SETTINGS } from '../../core/settings/app-settings';
import type { PluginActionResult } from './cluster-plugins-api';
import { CLUSTER_PLUGINS_SETTINGS } from './cluster-plugins-settings';
import { PatroniSwitchoverDialog, type PatroniSwitchoverData } from './patroni-switchover-dialog';
import { hostPort, patroniCandidates, patroniStateBadge, serverNames, sortPatroniMembers } from './plugin-model';
import { TEXTE } from '../../i18n/texte';

/**
 * Patroni view: scope, leader, pause state and the members table; role
 * operator opens the switchover/failover dialog (typed cluster name).
 * Emits `changed` after a successful switchover.
 */
@Component({
  selector: 'app-patroni-plugin-status',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [
    RouterLink,
    ZAlert,
    ZBadge,
    ZButton,
    ZEmptyState,
    ZIcon,
    ZMetric,
    ZMetrics,
    ZNum,
    ZPanel,
    ZPanelActions,
    ZTable,
    ZTableContainer,
  ],
  template: `
    @if (patroni(); as p) {
      <div class="z-stack">
        @if (p.paused) {
          <z-alert status="warning" icon="pause_circle" data-testid="patroni-paused">{{ L.pausiert }}</z-alert>
        }
        <z-panel flush>
          <z-metrics data-testid="patroni-summary">
            <z-metric [label]="L.scope" [value]="p.scope || '–'" />
            <z-metric [label]="L.leader" [value]="p.leader || L.keinLeader" />
          </z-metrics>
        </z-panel>
        <z-panel [title]="T.mitglieder.titel" headingLevel="3" flush>
          @if (canOperate() && rows().length > 1) {
            <button zPanelActions zBtn="secondary" size="sm" type="button" (click)="switchover()">
              <z-icon name="swap_horiz" />{{ p.leader ? L.switchover : L.failover }}
            </button>
          }
          @if (rows().length === 0) {
            <z-empty-state [title]="L.keineMitglieder" />
          } @else {
            <z-table-container [ariaLabel]="L.mitgliederRegion">
              <table zTable>
                <thead>
                  <tr>
                    <th>{{ L.spalten.name }}</th>
                    <th>{{ L.spalten.rolle }}</th>
                    <th>{{ L.spalten.zustand }}</th>
                    <th>{{ L.spalten.host }}</th>
                    <th zNum>{{ L.spalten.timeline }}</th>
                    <th zNum>{{ L.spalten.lag }}</th>
                    <th>{{ L.spalten.server }}</th>
                  </tr>
                </thead>
                <tbody>
                  @for (r of rows(); track r.member.name) {
                    <tr data-testid="patroni-member">
                      <td class="z-mono">{{ r.member.name }}</td>
                      <td>{{ r.member.role }}</td>
                      <td><z-badge [status]="r.badge" dot>{{ r.member.state || '–' }}</z-badge></td>
                      <td class="z-mono">{{ hostPort(r.member.host, r.member.port) }}</td>
                      <td zNum>{{ r.member.timeline }}</td>
                      <td zNum>{{ r.lag }}</td>
                      <td>
                        @if (r.member.serverId) {
                          <a [routerLink]="['/servers', r.member.serverId]">{{
                            names().get(r.member.serverId) ?? r.member.serverId
                          }}</a>
                        } @else {
                          –
                        }
                      </td>
                    </tr>
                  }
                </tbody>
              </table>
            </z-table-container>
          }
        </z-panel>
      </div>
    }
  `,
})
export class PatroniPluginStatus {
  /** Status of a cluster of type "ha-patroni" (GetPluginStatus). */
  readonly status = input.required<PluginStatus>();
  /** Emitted after a successful switchover/failover. */
  readonly changed = output<PluginActionResult>();

  private readonly dialog = inject(ZDialog);
  private readonly toast = inject(ZToast);
  private readonly locale = inject(APP_SETTINGS).locale;
  private readonly lagWarn = inject(CLUSTER_PLUGINS_SETTINGS).patroniLagWarnBytes;
  protected readonly canOperate = inject(Session).canOperate;

  protected readonly T = TEXTE.clusterPlugins;
  protected readonly L = TEXTE.clusterPlugins.patroni;
  protected readonly hostPort = hostPort;
  protected readonly patroni = computed<PatroniStatus | undefined>(() => {
    const d = this.status().detail;
    return d.case === 'patroni' ? d.value : undefined;
  });
  protected readonly names = computed(() => serverNames(this.status().members));
  protected readonly rows = computed(() => {
    const p = this.patroni();
    if (!p) {
      return [];
    }
    return sortPatroniMembers(p).map((member) => ({
      member,
      badge: patroniStateBadge(member, p.leader, this.lagWarn),
      lag: member.name === p.leader ? '–' : formatBytes(member.lagBytes, this.locale),
    }));
  });

  protected async switchover(): Promise<void> {
    const p = this.patroni();
    if (!p) {
      return;
    }
    const ref = this.dialog.open<PluginActionResult, PatroniSwitchoverData>(PatroniSwitchoverDialog, {
      data: {
        clusterId: this.status().clusterId,
        clusterName: this.status().clusterName,
        candidates: patroniCandidates(p),
        hasLeader: p.leader !== '',
      },
    });
    const res = await firstValueFrom(ref.closed, { defaultValue: undefined });
    if (res) {
      this.toast.success(this.L.erfolg(res.message));
      this.changed.emit(res);
    }
  }
}
