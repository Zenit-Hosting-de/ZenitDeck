import { CdkMenuTrigger } from '@angular/cdk/menu';
import { ChangeDetectionStrategy, Component, computed, inject, resource, signal } from '@angular/core';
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
  ZSkeleton,
  ZTable,
  ZTableContainer,
  ZToast,
  ZTooltip,
  Z_MENU,
} from 'zenit-ui';
import type { HelmRepository } from '../../../gen/zenitdeck/api/v1/helm_pb';
import { Session } from '../../core/auth/session';
import { APP_SETTINGS } from '../../core/settings/app-settings';
import { HelmApi } from './helm-api';
import { helmError, helmErrorText } from './helm-errors';
import { HelmJobDialog, type HelmJobDialogData } from './helm-job-dialog';
import { repositoryIndexView } from './helm-view';
import {
  RepositoryDialog,
  type RepositoryDialogData,
  type RepositoryDialogResult,
} from './repository-dialog';
import { TEXTE } from '../../i18n/texte';

/**
 * Page "Helm-Repositories" (route `helm/repositories`): HTTP chart
 * repositories and OCI registries with index state. Everyone signed in sees
 * the list; admins add, edit, refresh and delete repositories (delete needs
 * the typed name).
 */
@Component({
  selector: 'app-helm-repositories-page',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [
    CdkMenuTrigger,
    RouterLink,
    ZAlert,
    ZAlertAction,
    ZBadge,
    ZButton,
    ZEmptyState,
    ZIcon,
    ZPageHeader,
    ZPanel,
    ZSkeleton,
    ZTable,
    ZTableContainer,
    ZTooltip,
    Z_MENU,
  ],
  template: `
    <div class="z-stack">
      <z-page-header [title]="T.titel" [sub]="subtitle()">
        <a zBtn="secondary" routerLink="/helm/charts"><z-icon name="search" />{{ T.charts }}</a>
        @if (isAdmin()) {
          <button zBtn="primary" type="button" (click)="add()">
            <z-icon name="add" />{{ T.hinzufuegen }}
          </button>
        }
      </z-page-header>

      @if (loadError(); as e) {
        <z-alert status="danger" icon="error" [title]="T.ladeFehler">
          {{ e.message }}
          <button zAlertAction zBtn="secondary" size="sm" type="button" (click)="repos.reload()">
            {{ TH.erneutLaden }}
          </button>
        </z-alert>
      }
      @if (!isAdmin()) {
        <p class="body-sm z-muted">{{ T.nurAdmin }}</p>
      }

      <z-panel [title]="T.tabelle" headingLevel="2" flush [busy]="repos.isLoading()">
        <button
          zPanelActions
          zBtn="ghost"
          iconOnly
          size="sm"
          type="button"
          [attr.aria-label]="TH.neuLaden"
          [zTooltip]="TH.neuLaden"
          (click)="repos.reload()"
        >
          <z-icon name="refresh" />
        </button>
        @if (repos.isLoading() && !repos.hasValue()) {
          <z-table-container [ariaLabel]="T.laedt">
            <table zTable>
              <tbody>
                <tr>
                  <td><z-skeleton width="120px" /></td>
                  <td><z-skeleton width="240px" /></td>
                  <td><z-skeleton width="80px" /></td>
                </tr>
              </tbody>
            </table>
          </z-table-container>
        } @else if (repos.hasValue() && list().length === 0) {
          <z-empty-state [title]="T.leerTitel">{{
            isAdmin() ? T.leerText : T.leerTextLeser
          }}</z-empty-state>
        } @else if (list().length > 0) {
          <z-table-container [ariaLabel]="T.region">
            <table zTable>
              <thead>
                <tr>
                  <th>{{ T.spalten.name }}</th>
                  <th>{{ T.spalten.url }}</th>
                  <th>{{ T.spalten.art }}</th>
                  <th>{{ T.spalten.index }}</th>
                  <th>{{ T.spalten.charts }}</th>
                  <th>{{ T.spalten.zugang }}</th>
                  @if (isAdmin()) {
                    <th>
                      <span class="z-visually-hidden">{{ T.spalten.aktionen }}</span>
                    </th>
                  }
                </tr>
              </thead>
              <tbody>
                @for (repo of list(); track repo.id) {
                  <tr data-testid="helm-repo-row">
                    <td class="mono-sm">{{ repo.name }}</td>
                    <td class="mono-sm">{{ repo.url }}</td>
                    <td>{{ repo.oci ? T.oci : T.http }}</td>
                    <td>
                      <z-badge
                        [status]="indexView(repo).badge"
                        dot
                        [zTooltip]="repo.indexError || indexView(repo).text"
                        >{{ indexView(repo).text }}</z-badge
                      >
                      @if (repo.indexError) {
                        <span class="caption mono-sm z-muted">{{ repo.indexError }}</span>
                      }
                    </td>
                    <td class="mono-sm">
                      {{
                        repo.oci ? TH.unbekannt : T.chartsWert(repo.chartCount, repo.versionCount)
                      }}
                    </td>
                    <td>{{ repo.hasCredentials ? T.mitZugang(repo.username) : T.ohneZugang }}</td>
                    @if (isAdmin()) {
                      <td>
                        <button
                          zBtn="ghost"
                          iconOnly
                          size="sm"
                          type="button"
                          [attr.aria-label]="T.weitereAktionen(repo.name)"
                          [loading]="busy() === repo.id"
                          [cdkMenuTriggerFor]="menu"
                        >
                          <z-icon name="more_vert" />
                        </button>
                        <ng-template #menu>
                          <z-menu>
                            <button zMenuItem icon="edit" (triggered)="edit(repo)">
                              {{ T.bearbeiten }}
                            </button>
                            @if (!repo.oci) {
                              <button zMenuItem icon="sync" (triggered)="refresh(repo)">
                                {{ T.aktualisieren }}
                              </button>
                            }
                            <z-menu-separator />
                            <button zMenuItem icon="delete" danger (triggered)="remove(repo)">
                              {{ T.loeschen }}
                            </button>
                          </z-menu>
                        </ng-template>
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
  `,
})
export class HelmRepositoriesPage {
  private readonly api = inject(HelmApi);
  private readonly dialog = inject(ZDialog);
  private readonly toast = inject(ZToast);
  private readonly locale = inject(APP_SETTINGS).locale;
  protected readonly isAdmin = inject(Session).isAdmin;

  protected readonly T = TEXTE.helm.repositories;
  protected readonly TH = TEXTE.helm;
  protected readonly busy = signal('');

  protected readonly repos = resource({
    loader: ({ abortSignal }) => this.api.listRepositories(abortSignal),
  });
  protected readonly list = computed(() =>
    this.repos.hasValue()
      ? [...this.repos.value().repositories].sort((a, b) => a.name.localeCompare(b.name))
      : [],
  );
  protected readonly subtitle = computed(() =>
    this.repos.hasValue() ? this.T.untertitel(this.list().length) : '',
  );
  protected readonly loadError = computed(() => {
    const err = this.repos.error();
    return err ? helmError(err) : undefined;
  });

  protected indexView(repo: HelmRepository) {
    return repositoryIndexView(repo, this.locale);
  }

  async add(): Promise<void> {
    await this.openDialog(undefined);
  }

  async edit(repo: HelmRepository): Promise<void> {
    await this.openDialog(repo);
  }

  async refresh(repo: HelmRepository): Promise<void> {
    this.busy.set(repo.id);
    try {
      const jobId = await this.api.refreshRepository(repo.id);
      this.toast.success(this.T.aktualisierungGestartet(repo.name));
      const ref = this.dialog.open<unknown, HelmJobDialogData>(HelmJobDialog, {
        data: { title: TEXTE.updates.auftragArten['helm.index_refresh'], jobId },
      });
      await firstValueFrom(ref.closed, { defaultValue: undefined });
      this.repos.reload();
    } catch (err) {
      this.toast.error(helmErrorText(err), { title: this.T.aktualisierenFehler });
    } finally {
      this.busy.set('');
    }
  }

  async remove(repo: HelmRepository): Promise<void> {
    const confirmed = await firstValueFrom(
      this.dialog.confirm({
        title: this.T.loeschenTitel(repo.name),
        body: this.T.loeschenText,
        confirmLabel: this.T.loeschenBestaetigen,
        cancelLabel: TEXTE.helm.abbrechen,
        danger: true,
        requireText: repo.name,
        requireLabel: this.T.loeschenEingabe(repo.name),
      }),
      { defaultValue: false },
    );
    if (!confirmed) {
      return;
    }
    this.busy.set(repo.id);
    try {
      await this.api.deleteRepository(repo.id, repo.name);
      this.toast.success(this.T.geloescht(repo.name));
      this.repos.reload();
    } catch (err) {
      this.toast.error(helmErrorText(err), { title: this.T.loeschenFehler });
    } finally {
      this.busy.set('');
    }
  }

  private async openDialog(repository: HelmRepository | undefined): Promise<void> {
    const value = this.repos.hasValue() ? this.repos.value() : undefined;
    const ref = this.dialog.open<RepositoryDialogResult, RepositoryDialogData>(RepositoryDialog, {
      data: {
        repository,
        ociEnabled: value?.ociEnabled ?? false,
        httpAllowed: value?.httpAllowed ?? false,
      },
    });
    const saved = await firstValueFrom(ref.closed, { defaultValue: undefined });
    if (saved) {
      this.repos.reload();
    }
  }
}
