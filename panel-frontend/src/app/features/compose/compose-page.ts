import { ChangeDetectionStrategy, Component, DestroyRef, computed, inject, resource, signal } from '@angular/core';
import { RouterLink } from '@angular/router';
import { firstValueFrom } from 'rxjs';
import {
  ZAlert,
  ZAlertAction,
  ZBadge,
  ZButton,
  ZDialog,
  ZEmptyState,
  ZIcon,
  ZPageHeader,
  ZPanel,
  ZPanelActions,
  ZSkeleton,
  ZTable,
  ZTableContainer,
  ZToast,
} from 'zenit-ui';
import type { ComposeDeployment } from '../../../gen/zenitdeck/api/v1/containers_pb';
import { ServerApi } from '../../core/api/server-api';
import { Session } from '../../core/auth/session';
import { formatRelative, toDate } from '../../core/format';
import { APP_SETTINGS } from '../../core/settings/app-settings';
import { onVisibleInterval } from '../../core/visibility';
import { containersError } from '../containers/containers-errors';
import { ComposeApi } from './compose-api';
import { COMPOSE_SETTINGS } from './compose-settings';
import { DeploymentsTable } from './deployments-table';
import { TEXTE } from '../../i18n/texte';

/**
 * Page "Compose-Stacks" (`/compose`): the stacks (name, description,
 * version, privileged flag, target servers, last change) with a link to the
 * editor, "Stack anlegen" for admins, and the deployments of all stacks
 * (state per server, stop for admins).
 */
@Component({
  selector: 'app-compose-page',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [
    DeploymentsTable,
    RouterLink,
    ZAlert,
    ZAlertAction,
    ZBadge,
    ZButton,
    ZEmptyState,
    ZIcon,
    ZPageHeader,
    ZPanel,
    ZPanelActions,
    ZSkeleton,
    ZTable,
    ZTableContainer,
  ],
  template: `
    <div class="z-stack">
      <z-page-header [title]="T.seitenTitel" [sub]="T.seitenUntertitel" />

      @if (stacks.error(); as err) {
        <z-alert status="danger" icon="error" [title]="S.ladeFehler">
          {{ errorText(err) }}
          <button zAlertAction zBtn="secondary" size="sm" type="button" (click)="stacks.reload()">
            {{ S.erneutLaden }}
          </button>
        </z-alert>
      }

      <z-panel [title]="S.tabelle" headingLevel="2" flush [busy]="stacks.isLoading()">
        @if (isAdmin()) {
          <a zPanelActions zBtn="primary" size="sm" routerLink="/compose/new"
            ><z-icon name="add" />{{ S.anlegen }}</a
          >
        }
        <button
          zPanelActions
          zBtn="ghost"
          iconOnly
          size="sm"
          type="button"
          [attr.aria-label]="S.aktualisieren"
          (click)="reload()"
        >
          <z-icon name="refresh" />
        </button>
        @if (!stacks.hasValue() && stacks.isLoading()) {
          <div class="z-stack"><z-skeleton width="70%" /><z-skeleton width="50%" /></div>
        } @else if (stacks.hasValue() && rows().length === 0) {
          <z-empty-state [title]="S.leerTitel">{{ S.leerText }}</z-empty-state>
        } @else if (rows().length > 0) {
          <z-table-container [ariaLabel]="S.tabelleRegion">
            <table zTable>
              <thead>
                <tr>
                  <th>{{ S.spalten.name }}</th>
                  <th>{{ S.spalten.beschreibung }}</th>
                  <th>{{ S.spalten.version }}</th>
                  <th>{{ S.spalten.ziele }}</th>
                  <th>{{ S.spalten.geaendert }}</th>
                </tr>
              </thead>
              <tbody>
                @for (row of rows(); track row.id) {
                  <tr>
                    <td>
                      <a
                        class="z-mono"
                        [routerLink]="['/compose', row.id]"
                        [attr.aria-label]="S.oeffnen(row.name)"
                        >{{ row.name }}</a
                      >
                      @if (row.privileged) {
                        <z-badge status="warning">{{ S.privilegiert }}</z-badge>
                      }
                    </td>
                    <td class="z-muted">{{ row.description }}</td>
                    <td class="z-mono">v{{ row.version }}</td>
                    <td>{{ S.ziele(row.targets) }}</td>
                    <td>{{ row.updated }}</td>
                  </tr>
                }
              </tbody>
            </table>
          </z-table-container>
        }
      </z-panel>

      <z-panel [title]="D.tabelle" headingLevel="2" [busy]="deployments.isLoading()">
        @if (deployments.error(); as err) {
          <z-alert status="danger" icon="error" [title]="D.ladeFehler">{{
            errorText(err)
          }}</z-alert>
        }
        <app-compose-deployments
          [deployments]="deploymentList()"
          [serverNames]="serverNames()"
          [stackVersions]="versions()"
          [canStop]="isAdmin()"
          [busy]="stopping()"
          (stop)="stop($event)"
        />
      </z-panel>
    </div>
  `,
})
export class ComposePage {
  private readonly api = inject(ComposeApi);
  private readonly serverApi = inject(ServerApi);
  private readonly dialog = inject(ZDialog);
  private readonly toast = inject(ZToast);
  private readonly locale = inject(APP_SETTINGS).locale;
  private readonly settings = inject(COMPOSE_SETTINGS);
  protected readonly isAdmin = inject(Session).isAdmin;

  protected readonly T = TEXTE.compose;
  protected readonly S = TEXTE.compose.stacks;
  protected readonly D = TEXTE.compose.deployments;
  protected readonly stopping = signal<string | undefined>(undefined);

  protected readonly stacks = resource({
    loader: ({ abortSignal }) => this.api.listStacks(abortSignal),
  });
  protected readonly deployments = resource({
    loader: ({ abortSignal }) => this.api.listDeployments({}, abortSignal),
  });
  private readonly servers = resource({
    loader: ({ abortSignal }) => this.serverApi.listServers({}, abortSignal),
  });

  protected readonly rows = computed(() => {
    const now = new Date();
    return (this.stacks.hasValue() ? this.stacks.value() : [])
      .map((s) => {
        const updated = toDate(s.updatedAt);
        return {
          id: s.id,
          name: s.name,
          description: s.description,
          version: s.version,
          privileged: s.privileged,
          targets: s.targetServerIds.length,
          updated: updated ? formatRelative(updated, now, this.locale) : '',
        };
      })
      .sort((a, b) => a.name.localeCompare(b.name));
  });
  protected readonly versions = computed(
    () =>
      new Map((this.stacks.hasValue() ? this.stacks.value() : []).map((s) => [s.id, s.version])),
  );
  protected readonly serverNames = computed(
    () =>
      new Map(
        (this.servers.hasValue() ? this.servers.value() : []).map((s) => [s.id, s.name || s.id]),
      ),
  );
  protected readonly deploymentList = computed(() =>
    this.deployments.hasValue() ? this.deployments.value() : [],
  );

  constructor() {
    if (this.settings.listRefreshMs > 0) {
      onVisibleInterval(
        this.settings.listRefreshMs,
        () => {
          if (!this.deployments.isLoading()) {
            this.deployments.reload();
          }
        },
        { destroyRef: inject(DestroyRef) },
      );
    }
  }

  protected reload(): void {
    this.stacks.reload();
    this.deployments.reload();
  }

  protected errorText(err: unknown): string {
    return containersError(err).message;
  }

  async stop(d: ComposeDeployment): Promise<void> {
    const server = this.serverNames().get(d.serverId) ?? d.serverId;
    const stack = d.stackName || d.stackId;
    const ok = await firstValueFrom(
      this.dialog.confirm({
        title: this.D.stoppenTitel(stack, server),
        body: this.D.stoppenText,
        confirmLabel: this.D.stoppenKnopf,
        cancelLabel: this.D.abbrechen,
        danger: true,
      }),
      { defaultValue: false },
    );
    if (!ok) {
      return;
    }
    this.stopping.set(d.id);
    try {
      await this.api.stop(d.stackId, d.serverId);
      this.toast.success(this.D.gestoppt(stack, server));
      this.deployments.reload();
    } catch (err) {
      const v = containersError(err);
      this.toast.error(v.detail ? `${v.message} (${v.detail})` : v.message, {
        title: this.D.stoppenFehler(stack),
      });
    } finally {
      this.stopping.set(undefined);
    }
  }
}
