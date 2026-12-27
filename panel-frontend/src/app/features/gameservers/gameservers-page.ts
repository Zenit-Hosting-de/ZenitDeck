import {
  ChangeDetectionStrategy,
  Component,
  DestroyRef,
  computed,
  inject,
  resource,
  signal,
} from '@angular/core';
import { RouterLink } from '@angular/router';
import {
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
  ZToast,
} from 'zenit-ui';
import { Session } from '../../core/auth/session';
import { onVisibleInterval } from '../../core/visibility';
import { JobProgress } from '../updates/job-progress';
import { GameserversApi } from './gameservers-api';
import { gameserversError, gameserversErrorText } from './gameservers-errors';
import { instanceBadge, playersText, portsText } from './gameservers-model';
import { GAMESERVERS_SETTINGS } from './gameservers-settings';
import { TEXTE } from '../../i18n/texte';

/**
 * Page "Gameserver" (`/gameservers`): every instance with game, server,
 * status, players, ports and version, "Gameserver anlegen" and "Updates
 * prüfen" (a job comparing installed and latest builds) for operators.
 * The list refreshes itself and asks the agents for the live status.
 */
@Component({
  selector: 'app-gameservers-page',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [
    JobProgress,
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

      @if (instances.error(); as err) {
        <z-alert status="danger" icon="error" [title]="L.ladeFehler">
          {{ errorText(err) }}
          <button
            zAlertAction
            zBtn="secondary"
            size="sm"
            type="button"
            (click)="instances.reload()"
          >
            {{ L.erneutLaden }}
          </button>
        </z-alert>
      }

      @if (checkJob(); as job) {
        <app-job-progress
          [jobId]="job"
          [canWrite]="canOperate()"
          (finished)="instances.reload()"
          (closed)="checkJob.set('')"
        />
      }

      <z-panel [title]="L.tabelle" headingLevel="2" flush [busy]="instances.isLoading()">
        <ng-container zPanelActions>
          @if (canOperate()) {
            <a zBtn="primary" size="sm" routerLink="/gameservers/new"
              ><z-icon name="add" />{{ L.anlegen }}</a
            >
            <button
              zBtn="secondary"
              size="sm"
              type="button"
              [loading]="checking()"
              (click)="checkUpdates()"
            >
              <z-icon name="update" />{{ L.updatesPruefen }}
            </button>
          }
          <button
            zBtn="ghost"
            iconOnly
            size="sm"
            type="button"
            [attr.aria-label]="L.aktualisieren"
            (click)="instances.reload()"
          >
            <z-icon name="refresh" />
          </button>
        </ng-container>
        @if (!instances.hasValue() && instances.isLoading()) {
          <div class="z-stack"><z-skeleton width="70%" /><z-skeleton width="50%" /></div>
        } @else if (instances.hasValue() && rows().length === 0) {
          <z-empty-state [title]="L.leerTitel">
            {{ L.leerText }}
            @if (canOperate()) {
              <a zEmptyAction zBtn="secondary" routerLink="/gameservers/new">{{ L.anlegen }}</a>
            }
          </z-empty-state>
        } @else if (rows().length > 0) {
          <z-table-container [ariaLabel]="L.tabelleRegion">
            <table zTable>
              <thead>
                <tr>
                  <th>{{ L.spalten.name }}</th>
                  <th>{{ L.spalten.spiel }}</th>
                  <th>{{ L.spalten.server }}</th>
                  <th>{{ L.spalten.status }}</th>
                  <th>{{ L.spalten.spieler }}</th>
                  <th>{{ L.spalten.ports }}</th>
                  <th>{{ L.spalten.version }}</th>
                </tr>
              </thead>
              <tbody>
                @for (row of rows(); track row.id) {
                  <tr [attr.data-testid]="'gameserver-row-' + row.name">
                    <td>
                      <a
                        class="z-mono"
                        [routerLink]="['/gameservers', row.id]"
                        [attr.aria-label]="L.oeffnen(row.name)"
                        >{{ row.name }}</a
                      >
                    </td>
                    <td>{{ row.game }}</td>
                    <td>{{ row.server }}</td>
                    <td>
                      <div class="z-cluster">
                        <z-badge [status]="row.badge.badge" dot>{{ row.badge.text }}</z-badge>
                        @if (!row.connected) {
                          <z-badge status="danger">{{ L.getrennt }}</z-badge>
                        }
                        @if (row.update) {
                          <z-badge status="info">{{ L.updateVerfuegbar }}</z-badge>
                        }
                      </div>
                    </td>
                    <td class="z-mono">{{ row.players }}</td>
                    <td class="z-mono">{{ row.ports }}</td>
                    <td class="z-mono">{{ row.version }}</td>
                  </tr>
                }
              </tbody>
            </table>
          </z-table-container>
        }
      </z-panel>
    </div>
  `,
})
export class GameserversPage {
  private readonly api = inject(GameserversApi);
  private readonly toast = inject(ZToast);
  private readonly settings = inject(GAMESERVERS_SETTINGS);
  protected readonly canOperate = inject(Session).canOperate;

  protected readonly T = TEXTE.gameserver;
  protected readonly L = TEXTE.gameserver.liste;
  protected readonly checking = signal(false);
  protected readonly checkJob = signal('');

  private refresh = false;
  protected readonly instances = resource({
    loader: ({ abortSignal }) => {
      const refresh = this.refresh;
      this.refresh = true;
      return this.api.listInstances(refresh, abortSignal);
    },
  });

  protected readonly rows = computed(() =>
    (this.instances.hasValue() ? this.instances.value() : [])
      .map((i) => ({
        id: i.id,
        name: i.name,
        game: i.templateName || i.templateId,
        server: i.serverName || i.serverId,
        badge: instanceBadge(i),
        connected: i.serverConnected,
        update: i.updateAvailable,
        players: playersText(i),
        ports: portsText(i.ports),
        version: i.installedBuild || i.gameVersion,
      }))
      .sort((a, b) => a.name.localeCompare(b.name) || a.server.localeCompare(b.server)),
  );

  constructor() {
    if (this.settings.listRefreshMs > 0) {
      onVisibleInterval(
        this.settings.listRefreshMs,
        () => {
          if (!this.instances.isLoading()) {
            this.instances.reload();
          }
        },
        { destroyRef: inject(DestroyRef) },
      );
    }
  }

  protected errorText(err: unknown): string {
    return gameserversError(err).message;
  }

  async checkUpdates(): Promise<void> {
    this.checking.set(true);
    try {
      this.checkJob.set(await this.api.checkUpdates());
    } catch (err) {
      this.toast.error(gameserversErrorText(err), { title: this.L.updatesPruefenFehler });
    } finally {
      this.checking.set(false);
    }
  }
}
