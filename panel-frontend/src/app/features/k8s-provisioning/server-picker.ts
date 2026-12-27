import { ChangeDetectionStrategy, Component, computed, input, model } from '@angular/core';
import { ZBadge, ZCheckbox, ZSelect, ZTable, ZTableContainer } from 'zenit-ui';
import {
  NODE_ROLES,
  nextDefaultRole,
  roleText,
  setMemberRole,
  toggleMember,
  type MemberSelection,
  type NodeRole,
  type ServerPickRow,
} from './members-model';
import { TEXTE } from '../../i18n/texte';

/**
 * Table of servers to pick for a cluster, each with its Kubernetes role
 * (control plane or worker). The first picked server becomes control plane,
 * further ones workers; the first control-plane server is marked as init
 * server when `markInit` is set (new clusters). Servers that cannot be
 * picked show why.
 */
@Component({
  selector: 'app-k8s-server-picker',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [ZBadge, ZCheckbox, ZSelect, ZTable, ZTableContainer],
  template: `
    <z-table-container [ariaLabel]="T.serverTabelle">
      <table zTable data-testid="server-picker">
        <thead>
          <tr>
            <th class="z-table__check">
              <span class="z-visually-hidden">{{ T.spalteAuswahl }}</span>
            </th>
            <th>{{ T.spalteServer }}</th>
            <th>{{ T.spalteSystem }}</th>
            <th>{{ T.spalteRessourcen }}</th>
            <th>{{ T.spalteRolle }}</th>
          </tr>
        </thead>
        <tbody>
          @for (row of rows(); track row.id) {
            <tr data-testid="server-row">
              <td>
                <z-checkbox
                  [ariaLabel]="T.auswahl(row.name)"
                  [checked]="isSelected(row.id)"
                  [disabled]="disabled() || row.disabledReason !== ''"
                  (checkedChange)="toggle(row.id, $event)"
                />
              </td>
              <td>
                <span class="z-mono">{{ row.name }}</span>
                @if (row.id === initId()) {
                  <z-badge status="info">{{ T.initServer }}</z-badge>
                }
                @if (row.disabledReason) {
                  <div class="caption z-muted">{{ row.disabledReason }}</div>
                } @else if (row.note) {
                  <div class="caption z-muted">{{ row.note }}</div>
                }
              </td>
              <td class="body-sm">{{ row.system || '–' }}</td>
              <td class="body-sm">{{ row.resources || '–' }}</td>
              <td>
                @if (isSelected(row.id)) {
                  <z-select>
                    <select
                      [attr.aria-label]="T.rolleVon(row.name)"
                      [disabled]="disabled()"
                      (change)="setRole(row.id, $event)"
                    >
                      @for (r of roles; track r) {
                        <option [value]="r" [selected]="roleOf(row.id) === r">
                          {{ roleName(r) }}
                        </option>
                      }
                    </select>
                  </z-select>
                } @else {
                  <span class="z-muted">–</span>
                }
              </td>
            </tr>
          }
        </tbody>
      </table>
    </z-table-container>
  `,
})
export class ServerPicker {
  readonly rows = input.required<readonly ServerPickRow[]>();
  readonly members = model.required<readonly MemberSelection[]>();
  /** Marks the first control-plane server as init server (new clusters). */
  readonly markInit = input(false);
  readonly disabled = input(false);

  protected readonly T = TEXTE.k8sProvisioning.assistent;
  protected readonly roles = NODE_ROLES;

  protected readonly initId = computed(() =>
    this.markInit() ? (this.members().find((m) => m.role === 'control-plane')?.serverId ?? '') : '',
  );

  protected isSelected(id: string): boolean {
    return this.members().some((m) => m.serverId === id);
  }

  protected roleOf(id: string): NodeRole | undefined {
    return this.members().find((m) => m.serverId === id)?.role;
  }

  protected roleName(r: NodeRole): string {
    return roleText(r);
  }

  protected toggle(id: string, selected: boolean): void {
    this.members.update((m) => toggleMember(m, id, selected, nextDefaultRole(m)));
  }

  protected setRole(id: string, event: Event): void {
    const role = (event.target as HTMLSelectElement).value as NodeRole;
    this.members.update((m) => setMemberRole(m, id, role));
  }
}
