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
import { firstValueFrom } from 'rxjs';
import {
  ZAlert,
  ZAlertAction,
  ZBadge,
  ZButton,
  ZDialog,
  ZEmptyState,
  ZIcon,
  ZNum,
  ZPageHeader,
  ZPanel,
  ZSkeleton,
  ZTable,
  ZTableContainer,
  ZToast,
} from 'zenit-ui';
import { Role } from '../../../gen/zenitdeck/api/v1/auth_pb';
import type { Playbook, PlaybookRun } from '../../../gen/zenitdeck/api/v1/playbooks_pb';
import { Session } from '../../core/auth/session';
import { formatDateTime, toDate } from '../../core/format';
import { APP_SETTINGS } from '../../core/settings/app-settings';
import { apiError, apiErrorText } from '../rollouts/api-errors';
import { kindText, runStatusView } from './playbook-model';
import { PlaybooksApi } from './playbooks-api';
import { PLAYBOOKS_SETTINGS } from './playbooks-settings';
import { TEXTE } from '../../i18n/texte';

/**
 * Page "Playbooks" (`/playbooks`): built-in and own playbooks with run, edit
 * and delete, and the run history below. Run needs the operator role, edit and
 * delete the admin role (the panel enforces both anyway).
 */
@Component({
  selector: 'app-playbooks-page',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [
    RouterLink,
    ZAlert,
    ZAlertAction,
    ZBadge,
    ZButton,
    ZEmptyState,
    ZIcon,
    ZNum,
    ZPageHeader,
    ZPanel,
    ZSkeleton,
    ZTable,
    ZTableContainer,
  ],
  template: `
    <div class="z-stack">
      <z-page-header [title]="T.titel" [sub]="T.untertitel">
        @if (isAdmin()) {
          <a zBtn="primary" routerLink="/playbooks/new" data-testid="playbook-new">
            <z-icon name="add" />{{ T.neu }}
          </a>
        }
      </z-page-header>

      @if (loadError(); as e) {
        <z-alert status="danger" icon="error" [title]="T.ladeFehlerTitel">
          {{ e }}
          <button zAlertAction zBtn="secondary" size="sm" type="button" (click)="playbooks.reload()">
            {{ T.erneutLaden }}
          </button>
        </z-alert>
      }

      <z-panel [title]="T.titel" headingLevel="2" [flush]="rows().length > 0" [busy]="playbooks.isLoading()">
        @if (playbooks.isLoading() && !playbooks.hasValue()) {
          <div class="z-stack" [attr.aria-label]="T.laedt">
            @for (r of skeleton; track r) {
              <z-skeleton width="320px" />
            }
          </div>
        } @else {
          <z-table-container [ariaLabel]="T.tabelle">
            <table zTable>
              <thead>
                <tr>
                  <th>{{ T.spalten.titel }}</th>
                  <th>{{ T.spalten.art }}</th>
                  <th>{{ T.spalten.schritte }}</th>
                  <th>{{ T.spalten.aktionen }}</th>
                  <th><span class="z-visually-hidden">{{ T.spalten.aktionen }}</span></th>
                </tr>
              </thead>
              <tbody>
                @for (row of rows(); track row.playbook.id) {
                  <tr data-testid="playbook-row">
                    <td>
                      <div class="pb-title">
                        <span data-testid="playbook-title">{{ row.playbook.title }}</span>
                        <span class="z-mono pb-muted">{{ row.playbook.name }}</span>
                      </div>
                    </td>
                    <td>
                      <div class="pb-badges">
                        @if (row.playbook.builtin) {
                          <z-badge status="info" data-testid="builtin-badge">{{ T.eingebaut }}</z-badge>
                        }
                        @if (row.playbook.destructive) {
                          <z-badge status="warning">{{ T.destruktiv }}</z-badge>
                        }
                      </div>
                    </td>
                    <td class="z-mono">{{ T.schritte(row.playbook.stepCount) }}</td>
                    <td>{{ row.kinds }}</td>
                    <td>
                      <div class="pb-actions">
                        @if (canRun()) {
                          <a
                            zBtn="secondary"
                            size="sm"
                            data-testid="playbook-run"
                            [routerLink]="['/playbooks', row.playbook.id, 'run']"
                            [attr.aria-label]="T.ausfuehren(row.playbook.title)"
                          >
                            {{ T.ausfuehrenKurz }}
                          </a>
                        }
                        <a
                          zBtn="ghost"
                          iconOnly
                          size="sm"
                          [routerLink]="['/playbooks', row.playbook.id, 'edit']"
                          [attr.aria-label]="
                            isAdmin() && !row.playbook.builtin
                              ? T.bearbeiten(row.playbook.title)
                              : T.ansehen(row.playbook.title)
                          "
                        >
                          <z-icon [name]="isAdmin() && !row.playbook.builtin ? 'edit' : 'visibility'" />
                        </a>
                        @if (isAdmin() && !row.playbook.builtin) {
                          <button
                            zBtn="ghost"
                            iconOnly
                            size="sm"
                            type="button"
                            data-testid="playbook-delete"
                            [attr.aria-label]="T.loeschen(row.playbook.title)"
                            (click)="remove(row.playbook)"
                          >
                            <z-icon name="delete" />
                          </button>
                        }
                      </div>
                    </td>
                  </tr>
                }
              </tbody>
            </table>
          </z-table-container>
          @if (ownCount() === 0) {
            <z-empty-state [title]="T.leerTitel">{{ T.leerText }}</z-empty-state>
          }
        }
      </z-panel>

      <z-panel [title]="V.panel" headingLevel="2" [flush]="runRows().length > 0" [busy]="runs.isLoading()">
        @if (runs.isLoading() && !runs.hasValue()) {
          <div class="z-stack" [attr.aria-label]="V.laedt">
            @for (r of skeleton; track r) {
              <z-skeleton width="320px" />
            }
          </div>
        } @else if (runRows().length === 0) {
          <z-empty-state [title]="V.leerTitel">{{ V.leerText }}</z-empty-state>
        } @else {
          <z-table-container [ariaLabel]="V.tabelle">
            <table zTable>
              <thead>
                <tr>
                  <th>{{ V.spalten.playbook }}</th>
                  <th>{{ V.spalten.status }}</th>
                  <th zNum>{{ V.spalten.server }}</th>
                  <th>{{ V.spalten.gestartet }}</th>
                  <th>{{ V.spalten.von }}</th>
                </tr>
              </thead>
              <tbody>
                @for (row of runRows(); track row.run.id) {
                  <tr data-testid="run-row">
                    <td>
                      <a
                        [routerLink]="['/playbooks/runs', row.run.id]"
                        [attr.aria-label]="V.details(row.run.playbookName)"
                        >{{ row.run.playbookName }}</a
                      >
                    </td>
                    <td><z-badge [status]="row.status.badge" dot>{{ row.status.text }}</z-badge></td>
                    <td zNum>{{ row.run.serverCount }}</td>
                    <td class="z-mono">{{ row.started }}</td>
                    <td>{{ row.run.createdBy }}</td>
                  </tr>
                }
              </tbody>
            </table>
          </z-table-container>
        }
      </z-panel>
    </div>
  `,
  styles: `
    .pb-title {
      display: grid;
      gap: var(--space-1);
    }
    .pb-muted {
      color: var(--text-muted);
    }
    .pb-badges,
    .pb-actions {
      display: flex;
      gap: var(--space-1);
      flex-wrap: wrap;
    }
    .pb-actions {
      justify-content: flex-end;
      white-space: nowrap;
    }
  `,
})
export class PlaybooksPage {
  private readonly api = inject(PlaybooksApi);
  private readonly session = inject(Session);
  private readonly dialog = inject(ZDialog);
  private readonly toast = inject(ZToast);
  private readonly locale = inject(APP_SETTINGS).locale;
  private readonly settings = inject(PLAYBOOKS_SETTINGS);

  protected readonly T = TEXTE.playbooks;
  protected readonly V = TEXTE.playbooks.verlauf;
  protected readonly skeleton = [0, 1, 2];

  private readonly role = computed(() => this.session.user()?.role ?? Role.UNSPECIFIED);
  protected readonly canRun = computed(() => this.role() >= Role.OPERATOR);
  protected readonly isAdmin = computed(() => this.role() >= Role.ADMIN);

  protected readonly playbooks = resource({
    loader: ({ abortSignal }) => this.api.listPlaybooks(abortSignal),
  });
  protected readonly runs = resource({
    loader: ({ abortSignal }) => this.api.listRuns('', this.settings.runsPageSize, abortSignal),
  });

  protected readonly rows = computed(() => {
    if (!this.playbooks.hasValue()) {
      return [];
    }
    return [...this.playbooks.value().playbooks]
      .sort((a, b) => Number(b.builtin) - Number(a.builtin) || a.title.localeCompare(b.title))
      .map((playbook) => ({ playbook, kinds: playbook.actionKinds.map(kindText).join(', ') }));
  });
  protected readonly ownCount = computed(() => this.rows().filter((r) => !r.playbook.builtin).length);

  protected readonly runRows = computed(() => {
    if (!this.runs.hasValue()) {
      return [];
    }
    return this.runs.value().map((run: PlaybookRun) => {
      const started = toDate(run.startedAt) ?? toDate(run.createdAt);
      return {
        run,
        status: runStatusView(run.status),
        started: started ? formatDateTime(started, this.locale) : '–',
      };
    });
  });

  protected readonly loadError = computed(() => {
    const err = this.playbooks.error();
    return err ? apiErrorText(err) : undefined;
  });

  protected readonly deleting = signal('');

  constructor() {
    const ms = this.settings.runsRefreshMs;
    if (ms > 0) {
      const timer = setInterval(() => this.runs.reload(), ms);
      inject(DestroyRef).onDestroy(() => clearInterval(timer));
    }
  }

  protected async remove(p: Playbook): Promise<void> {
    const ok = await firstValueFrom(
      this.dialog.confirm({
        title: this.T.loeschenTitel,
        body: this.T.loeschenText(p.title),
        confirmLabel: this.T.loeschenBestaetigen,
        cancelLabel: this.T.abbrechen,
        danger: true,
      }),
    );
    if (!ok) {
      return;
    }
    this.deleting.set(p.id);
    try {
      await this.api.deletePlaybook(p.id);
      this.toast.success(this.T.geloescht(p.title));
      this.playbooks.reload();
    } catch (err) {
      this.toast.error(apiError(err).message);
    } finally {
      this.deleting.set('');
    }
  }
}
