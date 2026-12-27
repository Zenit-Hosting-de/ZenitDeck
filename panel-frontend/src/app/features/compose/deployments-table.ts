import { ChangeDetectionStrategy, Component, computed, inject, input, output } from '@angular/core';
import { ZBadge, ZButton, ZIcon, ZTable, ZTableContainer, ZTooltip } from 'zenit-ui';
import type { ComposeDeployment } from '../../../gen/zenitdeck/api/v1/containers_pb';
import { formatDateTime, toDate } from '../../core/format';
import { APP_SETTINGS } from '../../core/settings/app-settings';
import { deploymentStateView } from './compose-model';
import { TEXTE } from '../../i18n/texte';

/** One row of {@link DeploymentsTable}. */
interface DeploymentRow {
  readonly id: string;
  readonly deployment: ComposeDeployment;
  readonly stack: string;
  readonly server: string;
  readonly state: { text: string; badge: ReturnType<typeof deploymentStateView>['badge'] };
  readonly version: string;
  readonly outdated: boolean;
  readonly last: string;
  readonly by: string;
  readonly error: string;
  readonly stoppable: boolean;
}

/**
 * Table of Compose deployments (stack, server, state, version, last deploy,
 * error). With `canStop` each running deployment gets a "stop" button; the
 * caller confirms and calls StopStack.
 */
@Component({
  selector: 'app-compose-deployments',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [ZBadge, ZButton, ZIcon, ZTable, ZTableContainer, ZTooltip],
  template: `
    @if (rows().length === 0) {
      <p class="body-sm z-subtle">{{ T.leer }}</p>
    } @else {
      <z-table-container [ariaLabel]="T.tabelleRegion">
        <table zTable>
          <thead>
            <tr>
              @if (showStack()) {
                <th>{{ T.spalten.stack }}</th>
              }
              <th>{{ T.spalten.server }}</th>
              <th>{{ T.spalten.zustand }}</th>
              <th>{{ T.spalten.version }}</th>
              <th>{{ T.spalten.zuletzt }}</th>
              <th>{{ T.spalten.von }}</th>
              <th>{{ T.spalten.fehler }}</th>
              @if (canStop()) {
                <th>
                  <span class="z-visually-hidden">{{ T.spalten.aktionen }}</span>
                </th>
              }
            </tr>
          </thead>
          <tbody>
            @for (row of rows(); track row.id) {
              <tr>
                @if (showStack()) {
                  <td class="z-mono">{{ row.stack }}</td>
                }
                <td>{{ row.server }}</td>
                <td>
                  <z-badge [status]="row.state.badge" dot>{{ row.state.text }}</z-badge>
                </td>
                <td class="z-mono">
                  {{ row.version }}
                  @if (row.outdated) {
                    <z-badge status="warning">{{ T.veraltet }}</z-badge>
                  }
                </td>
                <td>{{ row.last }}</td>
                <td>{{ row.by }}</td>
                <td class="mono-sm">{{ row.error }}</td>
                @if (canStop()) {
                  <td>
                    @if (row.stoppable) {
                      <button
                        zBtn="ghost"
                        iconOnly
                        size="sm"
                        type="button"
                        [attr.aria-label]="T.stoppen(row.stack, row.server)"
                        [zTooltip]="T.stoppen(row.stack, row.server)"
                        [loading]="busy() === row.id"
                        (click)="stop.emit(row.deployment)"
                      >
                        <z-icon name="stop" />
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
  `,
})
export class DeploymentsTable {
  readonly deployments = input.required<readonly ComposeDeployment[]>();
  /** Server id → name; ids are shown for unknown servers. */
  readonly serverNames = input<ReadonlyMap<string, string>>(new Map());
  /** Current version per stack id, to flag outdated deployments. */
  readonly stackVersions = input<ReadonlyMap<string, number>>(new Map());
  readonly showStack = input(true);
  readonly canStop = input(false);
  /** Id of the deployment with a stop in flight. */
  readonly busy = input<string | undefined>(undefined);
  readonly stop = output<ComposeDeployment>();

  private readonly locale = inject(APP_SETTINGS).locale;
  protected readonly T = TEXTE.compose.deployments;

  protected readonly rows = computed<DeploymentRow[]>(() => {
    const names = this.serverNames();
    const versions = this.stackVersions();
    return [...this.deployments()]
      .sort(
        (a, b) => a.stackName.localeCompare(b.stackName) || a.serverId.localeCompare(b.serverId),
      )
      .map((d) => {
        const last = toDate(d.lastDeployedAt);
        const current = versions.get(d.stackId);
        const state = d.state.toLowerCase();
        return {
          id: d.id,
          deployment: d,
          stack: d.stackName || d.stackId,
          server: names.get(d.serverId) ?? d.serverId,
          state: deploymentStateView(d.state),
          version: d.stackVersion ? `v${d.stackVersion}` : '–',
          outdated:
            current !== undefined &&
            d.stackVersion > 0 &&
            d.stackVersion < current &&
            state === 'deployed',
          last: last && last.getTime() > 0 ? formatDateTime(last, this.locale) : '–',
          by: d.deployedBy || '–',
          error: d.error,
          stoppable: state === 'deployed' || state === 'failed',
        };
      });
  });
}
