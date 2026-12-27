import {
  ChangeDetectionStrategy,
  Component,
  DestroyRef,
  computed,
  effect,
  inject,
  input,
  signal,
  untracked,
} from '@angular/core';
import { RouterLink } from '@angular/router';
import {
  ZAlert,
  ZAlertAction,
  ZBadge,
  ZButton,
  ZEmptyAction,
  ZEmptyState,
  ZIcon,
  ZPageHeader,
  ZPanel,
  ZPanelActions,
  ZSkeleton,
  ZTable,
  ZTableContainer,
} from 'zenit-ui';
import type { TerminalSession } from '../../../gen/zenitdeck/api/v1/terminal_pb';
import { APP_SETTINGS } from '../../core/settings/app-settings';
import { Session } from '../../core/auth/session';
import { sessionRows } from './session-rows';
import { TerminalApi } from './terminal-api';
import { terminalError, type TerminalErrorView } from './terminal-errors';
import { TERMINAL_SETTINGS } from './terminal-settings';
import { TEXTE } from '../../i18n/texte';

/**
 * Audit page of the web terminal (`audit/terminal-sessions`, optional query
 * parameter `server` filters by server id): all recorded sessions, newest
 * first, with "load more" paging. Admins see every session and get a replay
 * link per row; operators see their own sessions only (the panel filters).
 */
@Component({
  selector: 'app-terminal-sessions-page',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [
    RouterLink,
    ZAlert,
    ZAlertAction,
    ZBadge,
    ZButton,
    ZEmptyAction,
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
      <z-page-header [title]="S.titel" [sub]="subtitle()" />
      @if (error(); as e) {
        <z-alert status="danger" icon="error" [title]="S.ladeFehlerTitel">
          {{ e.message }}
          <button zAlertAction zBtn="secondary" size="sm" type="button" (click)="reload()">
            {{ S.erneutLaden }}
          </button>
        </z-alert>
      }
      <z-panel
        [title]="S.tabelle"
        headingLevel="2"
        flush
        [busy]="loading()"
        [attr.aria-label]="loading() ? S.laedt : null"
      >
        <ng-container zPanelActions>
          @if (server()) {
            <a zBtn="ghost" size="sm" routerLink="/audit/terminal-sessions">{{
              S.filterAufheben
            }}</a>
          }
          <button
            zBtn="ghost"
            iconOnly
            size="sm"
            type="button"
            [attr.aria-label]="S.neuLaden"
            (click)="reload()"
          >
            <z-icon name="refresh" />
          </button>
        </ng-container>
        @if (loading() && rows().length === 0) {
          <z-table-container [ariaLabel]="S.tabelleRegion">
            <table zTable>
              <tbody>
                @for (row of skeletonRows; track row) {
                  <tr>
                    <td><z-skeleton width="140px" /></td>
                    <td><z-skeleton width="80px" /></td>
                    <td><z-skeleton width="120px" /></td>
                    <td><z-skeleton width="120px" /></td>
                  </tr>
                }
              </tbody>
            </table>
          </z-table-container>
        } @else if (rows().length === 0 && !error()) {
          <z-empty-state [title]="S.leerTitel">
            {{ S.leerText }}
            @if (server()) {
              <a zEmptyAction zBtn="secondary" routerLink="/audit/terminal-sessions">{{
                S.filterAufheben
              }}</a>
            }
          </z-empty-state>
        } @else if (rows().length > 0) {
          <z-table-container [ariaLabel]="S.tabelleRegion">
            <table zTable>
              <thead>
                <tr>
                  <th>{{ S.spalten.beginn }}</th>
                  <th>{{ S.spalten.dauer }}</th>
                  <th>{{ S.spalten.benutzer }}</th>
                  <th>{{ S.spalten.server }}</th>
                  <th>{{ S.spalten.konto }}</th>
                  <th>{{ S.spalten.client }}</th>
                  <th>{{ S.spalten.ende }}</th>
                  <th>{{ S.spalten.aufzeichnung }}</th>
                  @if (isAdmin()) {
                    <th>{{ S.spalten.aktionen }}</th>
                  }
                </tr>
              </thead>
              <tbody>
                @for (row of rows(); track row.id) {
                  <tr data-testid="session-row">
                    <td class="z-mono">
                      <time [attr.datetime]="row.startedIso">{{ row.startedText }}</time>
                    </td>
                    <td class="z-mono">{{ row.durationText }}</td>
                    <td>{{ row.username }}</td>
                    <td>
                      <a [routerLink]="['/servers', row.serverId]">{{ row.serverName }}</a>
                    </td>
                    <td class="z-mono">{{ row.loginUser }}</td>
                    <td class="z-mono z-muted">{{ row.clientIp }}</td>
                    <td>
                      @if (row.running) {
                        <z-badge status="success" dot>{{ S.laeuft }}</z-badge>
                      } @else {
                        {{ row.endText }}
                      }
                    </td>
                    <td class="z-mono">
                      <span [attr.title]="row.bytesText">{{ row.recordingText }}</span>
                      @if (row.truncated) {
                        <z-badge status="warning">{{ S.gekappt }}</z-badge>
                      }
                    </td>
                    @if (isAdmin()) {
                      <td>
                        <a
                          zBtn="ghost"
                          size="sm"
                          [routerLink]="['/audit/terminal-sessions', row.id]"
                          [attr.aria-label]="row.replayLabel"
                        >
                          <z-icon name="play_arrow" />{{ S.abspielen }}
                        </a>
                      </td>
                    }
                  </tr>
                }
              </tbody>
            </table>
          </z-table-container>
        }
      </z-panel>
      @if (nextPageToken()) {
        <div class="z-cluster">
          <button zBtn="secondary" type="button" [loading]="loading()" (click)="loadMore()">
            {{ S.mehrLaden }}
          </button>
        </div>
      }
    </div>
  `,
})
export class TerminalSessionsPage {
  /** Optional server filter from the query parameter `server`. */
  readonly server = input<string | undefined>(undefined);

  private readonly api = inject(TerminalApi);
  private readonly session = inject(Session);
  private readonly settings = inject(TERMINAL_SETTINGS);
  private readonly locale = inject(APP_SETTINGS).locale;

  protected readonly S = TEXTE.terminal.sitzungen;
  protected readonly skeletonRows = [1, 2, 3];

  private readonly sessions = signal<readonly TerminalSession[]>([]);
  protected readonly nextPageToken = signal('');
  protected readonly loading = signal(false);
  protected readonly error = signal<TerminalErrorView | undefined>(undefined);

  protected readonly isAdmin = this.session.isAdmin;
  protected readonly rows = computed(() => sessionRows(this.sessions(), this.locale, new Date()));
  protected readonly subtitle = computed(() => {
    const filter = this.server();
    if (!filter) {
      return this.S.untertitel;
    }
    const match = this.sessions().find((s) => s.serverId === filter);
    return this.S.untertitelServer(match?.serverName || filter);
  });

  private controller: AbortController | undefined;

  constructor() {
    effect(() => {
      this.server();
      untracked(() => void this.reload());
    });
    inject(DestroyRef).onDestroy(() => this.controller?.abort());
  }

  /** Loads the first page again. */
  protected reload(): Promise<void> {
    this.sessions.set([]);
    this.nextPageToken.set('');
    return this.load('');
  }

  protected loadMore(): Promise<void> {
    return this.load(this.nextPageToken());
  }

  private async load(pageToken: string): Promise<void> {
    this.controller?.abort();
    const controller = new AbortController();
    this.controller = controller;
    this.loading.set(true);
    this.error.set(undefined);
    try {
      const res = await this.api.listSessions(
        { serverId: this.server() ?? '', pageSize: this.settings.sessionsPageSize, pageToken },
        controller.signal,
      );
      if (controller.signal.aborted) {
        return;
      }
      this.sessions.update((list) => (pageToken ? [...list, ...res.sessions] : res.sessions));
      this.nextPageToken.set(res.nextPageToken);
    } catch (err) {
      if (!controller.signal.aborted) {
        this.error.set(terminalError(err));
      }
    } finally {
      if (this.controller === controller) {
        this.loading.set(false);
      }
    }
  }
}
