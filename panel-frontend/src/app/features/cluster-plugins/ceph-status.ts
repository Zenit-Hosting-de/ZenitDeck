import { ChangeDetectionStrategy, Component, computed, inject, input, output } from '@angular/core';
import { firstValueFrom } from 'rxjs';
import {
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
  ZDialog,
  ZToast,
} from 'zenit-ui';
import {
  CephOsdOp,
  type CephStatus,
  type PluginStatus,
} from '../../../gen/zenitdeck/api/v1/clusterplugins_pb';
import { Session } from '../../core/auth/session';
import { APP_SETTINGS } from '../../core/settings/app-settings';
import { formatNumber } from '../../core/format';
import type { PluginActionResult } from './cluster-plugins-api';
import { OsdActionDialog, type OsdActionData } from './osd-action-dialog';
import { cephCapacity, cephHealthBadge, osdRows, type OsdRow } from './plugin-model';
import { TEXTE } from '../../i18n/texte';

/**
 * Ceph view: health, monitors, OSD/PG summary, health checks and the OSD
 * table with out/in (role operator) and purge (role admin, typed name and
 * fresh TOTP). Emits `changed` after a successful action so the host
 * reloads the status.
 */
@Component({
  selector: 'app-ceph-plugin-status',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [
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
    @if (ceph(); as c) {
      <div class="z-stack">
        <z-panel flush>
          <z-metrics data-testid="ceph-summary">
            <z-metric [label]="L.health" [value]="c.health || '–'" />
            <z-metric [label]="L.mons" [value]="L.monsWert(c.quorumNames.length, c.mons)" />
            <z-metric [label]="L.osds" [value]="L.osdsWert(c.osdsUp, c.osdsIn, c.osdsTotal)" />
            <z-metric [label]="L.speicher" [value]="capacity().text" [percent]="capacity().percent" />
            <z-metric [label]="L.pgs" [value]="pgs()" [sub]="pgStates()" />
          </z-metrics>
        </z-panel>

        @if (c.checks.length > 0) {
          <z-panel [title]="L.checks" headingLevel="3">
            <z-badge zPanelActions [status]="healthBadge()" dot data-testid="ceph-health">{{ c.health }}</z-badge>
            <ul class="cp-checks">
              @for (check of c.checks; track check.code) {
                <li data-testid="ceph-check">
                  <z-badge [status]="checkBadge(check.severity)">{{ check.code }}</z-badge>
                  <span class="body-sm">{{ check.summary }}</span>
                </li>
              }
            </ul>
          </z-panel>
        }

        <z-panel [title]="L.osdTabelle" headingLevel="3" flush>
          @if (rows().length === 0) {
            <z-empty-state [title]="L.keineOsds" />
          } @else {
            <z-table-container [ariaLabel]="L.osdRegion">
              <table zTable>
                <thead>
                  <tr>
                    <th>{{ L.spalten.osd }}</th>
                    <th>{{ L.spalten.host }}</th>
                    <th>{{ L.spalten.klasse }}</th>
                    <th>{{ L.spalten.status }}</th>
                    <th zNum>{{ L.spalten.gewicht }}</th>
                    @if (canOperate()) {
                      <th><span class="z-visually-hidden">{{ L.spalten.aktionen }}</span></th>
                    }
                  </tr>
                </thead>
                <tbody>
                  @for (row of rows(); track row.osd.id) {
                    <tr data-testid="ceph-osd">
                      <td class="z-mono">{{ row.name }}</td>
                      <td class="z-mono">{{ row.osd.host || '–' }}</td>
                      <td>{{ row.osd.deviceClass || '–' }}</td>
                      <td><z-badge [status]="row.badge" dot>{{ row.status }}</z-badge></td>
                      <td zNum>{{ row.weight }}</td>
                      @if (canOperate()) {
                        <td class="cp-actions">
                          @if (row.canOut) {
                            <button
                              zBtn="secondary"
                              size="sm"
                              type="button"
                              [attr.aria-label]="L.aktionOut(row.name)"
                              (click)="act(row, Op.OUT)"
                            >
                              {{ L.out_ }}
                            </button>
                          }
                          @if (row.canIn) {
                            <button
                              zBtn="secondary"
                              size="sm"
                              type="button"
                              [attr.aria-label]="L.aktionIn(row.name)"
                              (click)="act(row, Op.IN)"
                            >
                              {{ L.in_ }}
                            </button>
                          }
                          @if (isAdmin() && row.canPurge) {
                            <button
                              zBtn="danger"
                              size="sm"
                              type="button"
                              [attr.aria-label]="L.aktionPurge(row.name)"
                              (click)="act(row, Op.PURGE)"
                            >
                              <z-icon name="delete" />{{ L.purge }}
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
      </div>
    }
  `,
  styles: `
    .cp-checks {
      display: grid;
      gap: var(--space-2);
      margin: 0;
      padding: 0;
      list-style: none;
    }
    .cp-checks li {
      display: flex;
      gap: var(--space-2);
      align-items: baseline;
    }
    .cp-actions {
      display: flex;
      gap: var(--space-2);
      justify-content: flex-end;
    }
  `,
})
export class CephPluginStatus {
  /** Status of a cluster of type "ceph" (GetPluginStatus). */
  readonly status = input.required<PluginStatus>();
  /** Emitted after a successful OSD action. */
  readonly changed = output<PluginActionResult>();

  private readonly dialog = inject(ZDialog);
  private readonly toast = inject(ZToast);
  private readonly session = inject(Session);
  private readonly locale = inject(APP_SETTINGS).locale;

  protected readonly L = TEXTE.clusterPlugins.ceph;
  protected readonly Op = CephOsdOp;
  protected readonly canOperate = this.session.canOperate;
  protected readonly isAdmin = this.session.isAdmin;

  protected readonly ceph = computed<CephStatus | undefined>(() => {
    const d = this.status().detail;
    return d.case === 'ceph' ? d.value : undefined;
  });
  protected readonly rows = computed(() => osdRows(this.ceph()?.osds ?? [], this.locale));
  protected readonly healthBadge = computed(() => cephHealthBadge(this.ceph()?.health ?? ''));
  protected readonly capacity = computed(() => {
    const c = this.ceph();
    return c ? cephCapacity(c.bytesUsed, c.bytesTotal, this.locale) : { text: '–', percent: undefined };
  });
  protected readonly pgs = computed(() => formatNumber(Number(this.ceph()?.pgsTotal ?? 0n), this.locale));
  protected readonly pgStates = computed(() =>
    (this.ceph()?.pgStates ?? [])
      .map((s) => `${formatNumber(Number(s.count), this.locale)} ${s.state}`)
      .join(' · '),
  );

  protected checkBadge(severity: string) {
    return cephHealthBadge(severity);
  }

  protected async act(row: OsdRow, op: CephOsdOp): Promise<void> {
    const ref = this.dialog.open<PluginActionResult, OsdActionData>(OsdActionDialog, {
      data: {
        clusterId: this.status().clusterId,
        osdId: row.osd.id,
        osdName: row.name,
        op,
        isOut: !row.osd.in,
      },
    });
    const res = await firstValueFrom(ref.closed, { defaultValue: undefined });
    if (res) {
      this.toast.success(this.L.erfolg(res.message));
      this.changed.emit(res);
    }
  }
}
