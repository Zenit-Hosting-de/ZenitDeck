import { ChangeDetectionStrategy, Component, computed, inject, input, resource } from '@angular/core';
import {
  ZAlert,
  ZBadge,
  ZButton,
  ZEmptyState,
  ZIcon,
  ZNum,
  ZPanel,
  ZPanelActions,
  ZSkeleton,
  ZTable,
  ZTableContainer,
} from 'zenit-ui';
import { APP_SETTINGS } from '../../core/settings/app-settings';
import { toNetworkRows, toVolumeRows } from './container-rows';
import { ContainersApi } from './containers-api';
import { containersError } from './containers-errors';
import { TEXTE } from '../../i18n/texte';

const VOLUME_IMPORTS = [
  ZAlert,
  ZButton,
  ZEmptyState,
  ZIcon,
  ZNum,
  ZPanel,
  ZPanelActions,
  ZSkeleton,
  ZTable,
  ZTableContainer,
];
const NETWORK_IMPORTS = [
  ZAlert,
  ZBadge,
  ZButton,
  ZEmptyState,
  ZIcon,
  ZNum,
  ZPanel,
  ZPanelActions,
  ZSkeleton,
  ZTable,
  ZTableContainer,
];

/** Volumes of a server, read-only. */
@Component({
  selector: 'app-container-volumes',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: VOLUME_IMPORTS,
  template: `
    @if (volumes.error(); as err) {
      <z-alert status="danger" icon="error" [title]="T.ladeFehler">{{ errorText(err) }}</z-alert>
    }
    <z-panel [title]="T.tabelle" headingLevel="3" flush [busy]="volumes.isLoading()">
      <button
        zPanelActions
        zBtn="ghost"
        iconOnly
        size="sm"
        type="button"
        [attr.aria-label]="TC.aktualisieren"
        (click)="volumes.reload()"
      >
        <z-icon name="refresh" />
      </button>
      @if (!volumes.hasValue() && volumes.isLoading()) {
        <div class="z-stack"><z-skeleton width="70%" /><z-skeleton width="50%" /></div>
      } @else if (volumes.hasValue() && rows().length === 0) {
        <z-empty-state [title]="T.tabelle">{{ T.leer }}</z-empty-state>
      } @else if (rows().length > 0) {
        <z-table-container [ariaLabel]="T.tabelleRegion">
          <table zTable>
            <thead>
              <tr>
                <th>{{ T.spalten.name }}</th>
                <th>{{ T.spalten.treiber }}</th>
                <th>{{ T.spalten.pfad }}</th>
                <th zNum>{{ T.spalten.groesse }}</th>
                <th zNum>{{ T.spalten.nutzung }}</th>
                <th>{{ T.spalten.erstellt }}</th>
              </tr>
            </thead>
            <tbody>
              @for (row of rows(); track row.name) {
                <tr>
                  <td class="z-mono">{{ row.name }}</td>
                  <td>{{ row.driver }}</td>
                  <td class="z-mono">{{ row.mountpoint }}</td>
                  <td zNum>{{ row.size }}</td>
                  <td zNum>{{ row.refs }}</td>
                  <td>{{ row.created }}</td>
                </tr>
              }
            </tbody>
          </table>
        </z-table-container>
      }
    </z-panel>
  `,
})
export class ContainerVolumes {
  readonly serverId = input.required<string>();
  private readonly api = inject(ContainersApi);
  private readonly locale = inject(APP_SETTINGS).locale;
  protected readonly T = TEXTE.container.volumes;
  protected readonly TC = TEXTE.container;
  protected readonly volumes = resource({
    params: () => ({ serverId: this.serverId() }),
    loader: ({ params, abortSignal }) => this.api.listVolumes(params.serverId, abortSignal),
  });
  protected readonly rows = computed(() =>
    this.volumes.hasValue() ? toVolumeRows(this.volumes.value(), new Date(), this.locale) : [],
  );
  protected errorText(err: unknown): string {
    return containersError(err).message;
  }
}

/** Networks of a server, read-only. */
@Component({
  selector: 'app-container-networks',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: NETWORK_IMPORTS,
  template: `
    @if (networks.error(); as err) {
      <z-alert status="danger" icon="error" [title]="T.ladeFehler">{{ errorText(err) }}</z-alert>
    }
    <z-panel [title]="T.tabelle" headingLevel="3" flush [busy]="networks.isLoading()">
      <button
        zPanelActions
        zBtn="ghost"
        iconOnly
        size="sm"
        type="button"
        [attr.aria-label]="TC.aktualisieren"
        (click)="networks.reload()"
      >
        <z-icon name="refresh" />
      </button>
      @if (!networks.hasValue() && networks.isLoading()) {
        <div class="z-stack"><z-skeleton width="70%" /><z-skeleton width="50%" /></div>
      } @else if (networks.hasValue() && rows().length === 0) {
        <z-empty-state [title]="T.tabelle">{{ T.leer }}</z-empty-state>
      } @else if (rows().length > 0) {
        <z-table-container [ariaLabel]="T.tabelleRegion">
          <table zTable>
            <thead>
              <tr>
                <th>{{ T.spalten.name }}</th>
                <th>{{ T.spalten.treiber }}</th>
                <th>{{ T.spalten.bereich }}</th>
                <th>{{ T.spalten.subnetze }}</th>
                <th zNum>{{ T.spalten.container }}</th>
              </tr>
            </thead>
            <tbody>
              @for (row of rows(); track row.id) {
                <tr>
                  <td class="z-mono">
                    {{ row.name }}
                    @if (row.internal) {
                      <z-badge>{{ T.spalten.intern }}</z-badge>
                    }
                  </td>
                  <td>{{ row.driver }}</td>
                  <td>{{ row.scope }}</td>
                  <td class="z-mono">{{ row.subnets }}</td>
                  <td zNum>{{ row.containers }}</td>
                </tr>
              }
            </tbody>
          </table>
        </z-table-container>
      }
    </z-panel>
  `,
})
export class ContainerNetworks {
  readonly serverId = input.required<string>();
  private readonly api = inject(ContainersApi);
  protected readonly T = TEXTE.container.netzwerke;
  protected readonly TC = TEXTE.container;
  protected readonly networks = resource({
    params: () => ({ serverId: this.serverId() }),
    loader: ({ params, abortSignal }) => this.api.listNetworks(params.serverId, abortSignal),
  });
  protected readonly rows = computed(() =>
    this.networks.hasValue() ? toNetworkRows(this.networks.value()) : [],
  );
  protected errorText(err: unknown): string {
    return containersError(err).message;
  }
}
