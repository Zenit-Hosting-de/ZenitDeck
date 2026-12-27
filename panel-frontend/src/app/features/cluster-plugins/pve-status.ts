import { ChangeDetectionStrategy, Component, computed, input } from '@angular/core';
import { RouterLink } from '@angular/router';
import {
  ZBadge,
  ZEmptyState,
  ZMetric,
  ZMetrics,
  ZNum,
  ZPanel,
  ZPanelActions,
  ZTable,
  ZTableContainer,
} from 'zenit-ui';
import type { PluginStatus, PveStatus } from '../../../gen/zenitdeck/api/v1/clusterplugins_pb';
import { serverNames, sortPveNodes } from './plugin-model';
import { TEXTE } from '../../i18n/texte';

/**
 * Proxmox VE view: quorum summary and the corosync node list. Read-only;
 * node removal is a cluster plan (RemoveMembers), not an action here.
 */
@Component({
  selector: 'app-pve-plugin-status',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [RouterLink, ZBadge, ZEmptyState, ZMetric, ZMetrics, ZNum, ZPanel, ZPanelActions, ZTable, ZTableContainer],
  template: `
    @if (pve(); as p) {
      <div class="z-stack">
        <z-panel flush>
          <z-metrics data-testid="pve-summary">
            <z-metric
              [label]="L.quorum"
              [value]="p.quorate ? L.quorate : L.nichtQuorate"
              [sub]="L.benoetigt(p.quorum)"
            />
            <z-metric [label]="L.stimmen" [value]="L.stimmenWert(p.totalVotes, p.expectedVotes)" />
            <z-metric [label]="L.toleranz" [value]="L.toleranzWert(p.toleratedFailures)" />
          </z-metrics>
        </z-panel>
        <z-panel [title]="L.nodes" headingLevel="3" flush>
          <z-badge zPanelActions [status]="p.quorate ? 'success' : 'danger'" dot data-testid="pve-quorum">
            {{ p.quorate ? L.quorate : L.nichtQuorate }}
          </z-badge>
          @if (nodes().length === 0) {
            <z-empty-state [title]="L.keineNodes" />
          } @else {
            <z-table-container [ariaLabel]="L.nodesRegion">
              <table zTable>
                <thead>
                  <tr>
                    <th>{{ L.spalten.name }}</th>
                    <th zNum>{{ L.spalten.id }}</th>
                    <th>{{ L.spalten.status }}</th>
                    <th>{{ L.spalten.ip }}</th>
                    <th zNum>{{ L.spalten.stimmen }}</th>
                    <th>{{ L.spalten.server }}</th>
                  </tr>
                </thead>
                <tbody>
                  @for (n of nodes(); track n.name) {
                    <tr data-testid="pve-node">
                      <td class="z-mono">{{ n.name }}</td>
                      <td zNum>{{ n.nodeId }}</td>
                      <td>
                        <z-badge [status]="n.online ? 'success' : 'danger'" dot>
                          {{ n.online ? L.online : L.offline }}
                        </z-badge>
                      </td>
                      <td class="z-mono">{{ n.ip || '–' }}</td>
                      <td zNum>{{ n.votes }}</td>
                      <td>
                        @if (n.serverId) {
                          <a [routerLink]="['/servers', n.serverId]">{{ names().get(n.serverId) ?? n.serverId }}</a>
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
export class PvePluginStatus {
  /** Status of a cluster of type "proxmox" (GetPluginStatus). */
  readonly status = input.required<PluginStatus>();

  protected readonly L = TEXTE.clusterPlugins.pve;
  protected readonly pve = computed<PveStatus | undefined>(() => {
    const d = this.status().detail;
    return d.case === 'pve' ? d.value : undefined;
  });
  protected readonly nodes = computed(() => sortPveNodes(this.pve()?.nodes ?? []));
  protected readonly names = computed(() => serverNames(this.status().members));
}
