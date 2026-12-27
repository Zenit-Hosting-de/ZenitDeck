import { ChangeDetectionStrategy, Component, computed, input } from '@angular/core';
import { RouterLink } from '@angular/router';
import { ZBadge, ZEmptyState, ZNum, ZPanel, ZTable, ZTableContainer } from 'zenit-ui';
import type { KeepalivedStatus, PluginStatus } from '../../../gen/zenitdeck/api/v1/clusterplugins_pb';
import { serverNames, sortKeepalivedMembers, vipRows } from './plugin-model';
import { TEXTE } from '../../i18n/texte';

/**
 * keepalived view: every VIP with its holder (none or several = problem)
 * and the VIP state per member (agent, service, priority, held VIPs).
 * Read-only.
 */
@Component({
  selector: 'app-keepalived-plugin-status',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [RouterLink, ZBadge, ZEmptyState, ZNum, ZPanel, ZTable, ZTableContainer],
  template: `
    @if (keepalived(); as k) {
      <div class="z-stack">
        <z-panel [title]="L.vips" headingLevel="3" flush>
          @if (vips().length === 0) {
            <z-empty-state [title]="L.keineVips" />
          } @else {
            <z-table-container [ariaLabel]="L.vipsRegion">
              <table zTable>
                <thead>
                  <tr>
                    <th>{{ L.spalten.adresse }}</th>
                    <th>{{ L.spalten.instanz }}</th>
                    <th zNum>{{ L.spalten.vrid }}</th>
                    <th>{{ L.spalten.interface }}</th>
                    <th>{{ L.spalten.halter }}</th>
                  </tr>
                </thead>
                <tbody>
                  @for (v of vips(); track v.instance + v.address) {
                    <tr data-testid="keepalived-vip">
                      <td class="z-mono">{{ v.address }}</td>
                      <td class="z-mono">{{ v.instance }}</td>
                      <td zNum>{{ v.vrid }}</td>
                      <td class="z-mono">{{ v.iface }}</td>
                      <td>
                        <z-badge [status]="v.badge" dot>{{ v.holders }}</z-badge>
                        @if (v.problem && v.problem !== v.holders) {
                          <span class="caption"> {{ v.problem }}</span>
                        }
                      </td>
                    </tr>
                  }
                </tbody>
              </table>
            </z-table-container>
          }
        </z-panel>
        <z-panel [title]="L.mitgliederTitel" headingLevel="3" flush>
          <z-table-container [ariaLabel]="L.mitgliederRegion">
            <table zTable>
              <thead>
                <tr>
                  <th>{{ L.mspalten.server }}</th>
                  <th>{{ L.mspalten.erreichbar }}</th>
                  <th>{{ L.mspalten.dienst }}</th>
                  <th zNum>{{ L.mspalten.prioritaet }}</th>
                  <th>{{ L.mspalten.vips }}</th>
                </tr>
              </thead>
              <tbody>
                @for (m of members(); track m.serverId) {
                  <tr data-testid="keepalived-member">
                    <td>
                      <a [routerLink]="['/servers', m.serverId]">{{ m.serverName || m.serverId }}</a>
                      @if (m.error) {
                        <div class="caption">{{ m.error }}</div>
                      }
                    </td>
                    <td>
                      <z-badge [status]="m.reachable ? 'success' : 'danger'" dot>
                        {{ m.reachable ? L.erreichbar : L.nichtErreichbar }}
                      </z-badge>
                    </td>
                    <td>
                      <z-badge [status]="m.serviceActive ? 'success' : 'danger'" dot>
                        {{ m.serviceActive ? L.aktiv : L.inaktiv }}
                      </z-badge>
                    </td>
                    <td zNum>{{ m.priority }}</td>
                    <td class="z-mono">{{ m.heldVips.length > 0 ? m.heldVips.join(', ') : L.keine }}</td>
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
export class KeepalivedPluginStatus {
  /** Status of a cluster of type "ha-keepalived" (GetPluginStatus). */
  readonly status = input.required<PluginStatus>();

  protected readonly L = TEXTE.clusterPlugins.keepalived;
  protected readonly keepalived = computed<KeepalivedStatus | undefined>(() => {
    const d = this.status().detail;
    return d.case === 'keepalived' ? d.value : undefined;
  });
  private readonly names = computed(() => {
    const map = new Map(serverNames(this.status().members));
    for (const m of this.keepalived()?.members ?? []) {
      if (m.serverName) {
        map.set(m.serverId, m.serverName);
      }
    }
    return map;
  });
  protected readonly vips = computed(() => {
    const k = this.keepalived();
    return k ? vipRows(k, this.names()) : [];
  });
  protected readonly members = computed(() => sortKeepalivedMembers(this.keepalived()?.members ?? []));
}
