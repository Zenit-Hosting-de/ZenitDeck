import { ChangeDetectionStrategy, Component, DestroyRef, computed, inject, input, resource } from '@angular/core';
import { RouterLink } from '@angular/router';
import { firstValueFrom } from 'rxjs';
import {
  ZAlert,
  ZAlertAction,
  ZBadge,
  ZButton,
  ZDialog,
  ZIcon,
  ZPanel,
  ZSkeleton,
  ZTable,
  ZTableContainer,
  ZToast,
} from 'zenit-ui';
import { JobState } from '../../../gen/zenitdeck/api/v1/updates_pb';
import { errorMessage } from '../../core/api/errors';
import { formatDateTime, toDate } from '../../core/format';
import { Session } from '../../core/auth/session';
import { APP_SETTINGS } from '../../core/settings/app-settings';
import { onVisibleInterval } from '../../core/visibility';
import { CephPluginStatus } from './ceph-status';
import { ClusterPluginsApi } from './cluster-plugins-api';
import { CLUSTER_PLUGINS_SETTINGS, DEFAULT_CLUSTER_PLUGINS_SETTINGS } from './cluster-plugins-settings';
import { KeepalivedPluginStatus } from './keepalived-status';
import { MemberPlanDialog, type MemberPlanData, type MemberPlanResult } from './member-plan-dialog';
import { PatroniPluginStatus } from './patroni-status';
import type { PlanOperation } from './plan-model';
import { sortMembers, stateView } from './plugin-model';
import { PvePluginStatus } from './pve-status';
import { RedisPluginStatus } from './redis-status';
import { TEXTE } from '../../i18n/texte';

/**
 * Plugin status of one logical cluster (ClusterPluginService.GetPluginStatus):
 * common state, reasons and member health, then the view of the cluster
 * type (Proxmox VE, Ceph, keepalived, Patroni, Redis Sentinel). Loads
 * itself, refreshes every `refreshMs` and after every action of a type
 * view. Embed it into the logical cluster detail page for the types of
 * {@link isPluginClusterType}; see docs/cluster-plugins.md.
 */
@Component({
  selector: 'app-cluster-plugin-status',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [
    CephPluginStatus,
    KeepalivedPluginStatus,
    PatroniPluginStatus,
    PvePluginStatus,
    RedisPluginStatus,
    RouterLink,
    ZAlert,
    ZAlertAction,
    ZBadge,
    ZButton,
    ZIcon,
    ZPanel,
    ZSkeleton,
    ZTable,
    ZTableContainer,
  ],
  template: `
    <section class="z-stack" [attr.aria-label]="T.region" data-testid="cluster-plugin-status">
      @if (plugin.error(); as err) {
        <z-alert status="danger" icon="error" [title]="T.ladeFehler" data-testid="plugin-error">
          {{ message(err) }}
          <button zAlertAction zBtn="secondary" size="sm" type="button" (click)="plugin.reload()">
            {{ T.erneutLaden }}
          </button>
        </z-alert>
      } @else if (!plugin.hasValue()) {
        <div class="z-stack" [attr.aria-label]="T.laedt">
          <z-skeleton width="40%" />
          <z-skeleton width="70%" />
        </div>
      } @else if (status(); as s) {
        <div class="cp-head">
          <z-badge [status]="state().badge" dot data-testid="plugin-state">{{ state().text }}</z-badge>
          @if (observed()) {
            <span class="caption" data-testid="plugin-observed">{{ T.stand(observed()) }}</span>
          }
          <button
            zBtn="ghost"
            size="sm"
            type="button"
            [loading]="plugin.isLoading()"
            (click)="plugin.reload()"
          >
            <z-icon name="refresh" />{{ T.aktualisieren }}
          </button>
          @if (canOperate()) {
            <span class="cp-actions">
              <button
                zBtn="secondary"
                size="sm"
                type="button"
                data-testid="plan-join"
                (click)="plan('join')"
              >
                <z-icon name="add" />{{ T.plan.aufnehmen }}
              </button>
              <button
                zBtn="secondary"
                size="sm"
                type="button"
                data-testid="plan-remove"
                [disabled]="s.members.length === 0"
                (click)="plan('remove')"
              >
                <z-icon name="remove" />{{ T.plan.entfernen }}
              </button>
            </span>
          }
        </div>
        @if (s.reasons.length > 0) {
          <z-alert
            [status]="state().badge === 'danger' ? 'danger' : 'warning'"
            icon="warning"
            [title]="T.gruende"
            data-testid="plugin-reasons"
          >
            @for (r of s.reasons; track $index) {
              <div>{{ r }}</div>
            }
          </z-alert>
        }

        @switch (s.detail.case) {
          @case ('pve') {
            <app-pve-plugin-status [status]="s" />
          }
          @case ('ceph') {
            <app-ceph-plugin-status [status]="s" (changed)="plugin.reload()" />
          }
          @case ('keepalived') {
            <app-keepalived-plugin-status [status]="s" />
          }
          @case ('patroni') {
            <app-patroni-plugin-status [status]="s" (changed)="plugin.reload()" />
          }
          @case ('redis') {
            <app-redis-plugin-status [status]="s" (changed)="plugin.reload()" />
          }
        }

        @if (members().length > 0) {
          <z-panel [title]="T.mitglieder.titel" headingLevel="3" flush>
            <z-table-container [ariaLabel]="T.mitglieder.region">
              <table zTable>
                <thead>
                  <tr>
                    <th>{{ T.mitglieder.server }}</th>
                    <th>{{ T.mitglieder.zustand }}</th>
                    <th>{{ T.mitglieder.hinweise }}</th>
                  </tr>
                </thead>
                <tbody>
                  @for (m of members(); track m.serverId) {
                    <tr data-testid="plugin-member">
                      <td>
                        <a [routerLink]="['/servers', m.serverId]">{{ m.serverName || m.serverId }}</a>
                      </td>
                      <td>
                        <z-badge [status]="m.healthy ? 'success' : 'danger'" dot>
                          {{ m.healthy ? T.mitglieder.ok : T.mitglieder.problem }}
                        </z-badge>
                      </td>
                      <td class="body-sm">{{ m.reasons.join(' · ') || '–' }}</td>
                    </tr>
                  }
                </tbody>
              </table>
            </z-table-container>
          </z-panel>
        }
      }
    </section>
  `,
  styles: `
    .cp-head {
      display: flex;
      flex-wrap: wrap;
      gap: var(--space-3);
      align-items: center;
    }
    .cp-actions {
      display: flex;
      flex-wrap: wrap;
      gap: var(--space-2);
      margin-inline-start: auto;
    }
  `,
})
export class ClusterPluginStatus {
  /** Id of the logical cluster. */
  readonly clusterId = input.required<string>();

  private readonly api = inject(ClusterPluginsApi);
  private readonly settings = inject(CLUSTER_PLUGINS_SETTINGS);
  private readonly locale = inject(APP_SETTINGS).locale;
  private readonly dialog = inject(ZDialog);
  private readonly toast = inject(ZToast);
  private readonly session = inject(Session);
  protected readonly canOperate = this.session.canOperate;

  protected readonly T = TEXTE.clusterPlugins;
  protected readonly plugin = resource({
    params: () => ({ id: this.clusterId() }),
    loader: ({ params, abortSignal }) => this.api.getStatus(params.id, abortSignal),
  });
  protected readonly status = computed(() => (this.plugin.hasValue() ? this.plugin.value() : undefined));
  protected readonly state = computed(() => stateView(this.status()?.state ?? 0));
  protected readonly members = computed(() => sortMembers(this.status()?.members ?? []));
  protected readonly observed = computed(() => {
    const d = toDate(this.status()?.observedAt);
    return d ? formatDateTime(d, this.locale) : '';
  });

  constructor() {
    onVisibleInterval(
      this.settings.refreshMs,
      () => {
        if (!this.plugin.isLoading()) {
          this.plugin.reload();
        }
      },
      { destroyRef: inject(DestroyRef) },
    );
  }

  protected message(err: unknown): string {
    return errorMessage(err);
  }

  /** Opens the membership plan dialog (join servers or remove members). */
  protected async plan(operation: PlanOperation): Promise<void> {
    const s = this.status();
    if (!s) {
      return;
    }
    const ref = this.dialog.open<MemberPlanResult, MemberPlanData>(MemberPlanDialog, {
      data: {
        clusterId: s.clusterId || this.clusterId(),
        clusterName: s.clusterName,
        operation,
        members: s.members.map((m) => ({ serverId: m.serverId, serverName: m.serverName })),
        isAdmin: this.session.isAdmin(),
      },
    });
    const res = await firstValueFrom(ref.closed, { defaultValue: undefined });
    if (!res) {
      return;
    }
    if (res.state === JobState.SUCCEEDED) {
      this.toast.success(this.T.plan.erfolg);
    } else if (res.state === undefined) {
      this.toast.info(this.T.plan.laeuftWeiter);
    }
    this.plugin.reload();
  }
}

/** True if the cluster type (logical_clusters.type) has a plugin status. */
export function isPluginClusterType(
  type: string,
  types: readonly string[] = DEFAULT_CLUSTER_PLUGINS_SETTINGS.pluginTypes,
): boolean {
  return types.includes(type);
}
