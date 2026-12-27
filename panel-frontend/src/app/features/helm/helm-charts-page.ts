import {
  ChangeDetectionStrategy,
  Component,
  DestroyRef,
  computed,
  effect,
  inject,
  input,
  resource,
  signal,
  untracked,
} from '@angular/core';
import { Router, RouterLink } from '@angular/router';
import {
  ZAlert,
  ZAlertAction,
  ZBadge,
  ZButton,
  ZCheckbox,
  ZEmptyState,
  ZField,
  ZIcon,
  ZInput,
  ZInputGroup,
  ZPageHeader,
  ZPanel,
  ZSelect,
  ZSkeleton,
  ZTable,
  ZTableContainer,
} from 'zenit-ui';
import { HelmApi } from './helm-api';
import { helmError } from './helm-errors';
import { HELM_SETTINGS } from './helm-settings';
import { optionalParam } from './helm-view';
import { TEXTE } from '../../i18n/texte';

/**
 * Page "Helm-Charts" (route `helm/charts`, query `cluster` preselects the
 * install target, `q` the search): searches the cached indexes of the HTTP
 * repositories (SearchCharts, debounced) and opens a chart of an OCI
 * registry by name (registries cannot be enumerated). A row leads to the
 * chart detail `helm/charts/:repositoryId/:chart`.
 */
@Component({
  selector: 'app-helm-charts-page',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [
    RouterLink,
    ZAlert,
    ZAlertAction,
    ZBadge,
    ZButton,
    ZCheckbox,
    ZEmptyState,
    ZField,
    ZIcon,
    ZInput,
    ZInputGroup,
    ZPageHeader,
    ZPanel,
    ZSelect,
    ZSkeleton,
    ZTable,
    ZTableContainer,
  ],
  template: `
    <div class="z-stack">
      <z-page-header [title]="T.titel" [sub]="subtitle()">
        <a zBtn="secondary" routerLink="/helm/repositories">
          <z-icon name="inventory_2" />{{ T.repositoriesVerwalten }}
        </a>
      </z-page-header>

      @if (repos.hasValue() && repos.value().repositories.length === 0) {
        <z-alert status="info" icon="info">{{ T.keineRepositories }}</z-alert>
      }

      <z-panel [title]="T.suche" headingLevel="2" flush [busy]="charts.isLoading()">
        <div class="z-stack helm-catalog__filters">
          <div class="helm-catalog__row">
            <z-input-group icon="search">
              <input
                zInput
                type="search"
                [attr.aria-label]="T.suche"
                [placeholder]="T.suchePlatzhalter"
                [value]="query()"
                (input)="query.set($any($event.target).value)"
              />
            </z-input-group>
            <z-select size="sm">
              <select
                [attr.aria-label]="T.repository"
                [value]="repositoryId()"
                (change)="repositoryId.set($any($event.target).value)"
              >
                <option value="">{{ T.alleRepositories }}</option>
                @for (r of httpRepos(); track r.id) {
                  <option [value]="r.id">{{ r.name }}</option>
                }
              </select>
            </z-select>
            <z-checkbox [(checked)]="deprecated">{{ T.veraltete }}</z-checkbox>
          </div>
        </div>
        @if (loadError(); as e) {
          <z-alert status="danger" icon="error" [title]="T.ladeFehler">
            {{ e.message }}
            <button zAlertAction zBtn="secondary" size="sm" type="button" (click)="charts.reload()">
              {{ TH.erneutLaden }}
            </button>
          </z-alert>
        } @else if (charts.isLoading() && !charts.hasValue()) {
          <z-table-container [ariaLabel]="T.laedt">
            <table zTable>
              <tbody>
                <tr>
                  <td><z-skeleton width="140px" /></td>
                  <td><z-skeleton width="80px" /></td>
                  <td><z-skeleton width="240px" /></td>
                </tr>
              </tbody>
            </table>
          </z-table-container>
        } @else if (charts.hasValue() && charts.value().charts.length === 0) {
          <z-empty-state [title]="T.leerTitel">{{ T.leerText }}</z-empty-state>
        } @else if (charts.hasValue()) {
          <z-table-container [ariaLabel]="T.region">
            <table zTable>
              <thead>
                <tr>
                  <th>{{ T.spalten.chart }}</th>
                  <th>{{ T.spalten.repository }}</th>
                  <th>{{ T.spalten.version }}</th>
                  <th>{{ T.spalten.appVersion }}</th>
                  <th>{{ T.spalten.beschreibung }}</th>
                </tr>
              </thead>
              <tbody>
                @for (c of charts.value().charts; track c.repositoryId + '/' + c.name) {
                  <tr data-testid="helm-chart-row">
                    <td>
                      <a
                        class="mono-sm"
                        [routerLink]="['/helm/charts', c.repositoryId, c.name]"
                        [queryParams]="cluster() ? { cluster: cluster() } : {}"
                        [attr.aria-label]="T.oeffnen(c.name)"
                        >{{ c.name }}</a
                      >
                      @if (c.deprecated) {
                        <z-badge status="warning">{{ T.veraltet }}</z-badge>
                      }
                    </td>
                    <td class="mono-sm">{{ c.repositoryName }}</td>
                    <td class="mono-sm">{{ c.version }}</td>
                    <td class="mono-sm">{{ c.appVersion || TH.unbekannt }}</td>
                    <td>{{ c.description }}</td>
                  </tr>
                }
              </tbody>
            </table>
          </z-table-container>
        }
      </z-panel>

      @if (ociRepos().length > 0) {
        <z-panel [title]="T.ociTitel" headingLevel="2">
          <form class="z-stack" novalidate (submit)="openOci($event)">
            <p class="body-sm z-muted">{{ T.ociText }}</p>
            <div class="helm-catalog__row">
              <z-field [label]="T.ociRepository" for="helm-oci-repo">
                <z-select>
                  <select
                    id="helm-oci-repo"
                    [value]="ociRepo()"
                    (change)="ociRepo.set($any($event.target).value)"
                  >
                    @for (r of ociRepos(); track r.id) {
                      <option [value]="r.id">{{ r.name }}</option>
                    }
                  </select>
                </z-select>
              </z-field>
              <z-field
                [label]="T.ociChart"
                for="helm-oci-chart"
                [error]="ociChart() && !ociChartValid() ? T.ociChartUngueltig : ''"
              >
                <input
                  zInput
                  mono
                  id="helm-oci-chart"
                  autocomplete="off"
                  spellcheck="false"
                  [value]="ociChart()"
                  (input)="ociChart.set($any($event.target).value)"
                />
              </z-field>
              <button zBtn="secondary" type="submit" [disabled]="!ociChartValid()">
                {{ T.ociOeffnen }}
              </button>
            </div>
          </form>
        </z-panel>
      }
    </div>
  `,
  styles: `
    .helm-catalog__filters {
      padding: var(--space-3) var(--space-4);
    }
    .helm-catalog__row {
      display: flex;
      flex-wrap: wrap;
      align-items: end;
      gap: var(--space-3) var(--space-4);
    }
  `,
})
export class HelmChartsPage {
  /** Cluster the user wants to install into (query `cluster`). */
  readonly cluster = input('', { transform: optionalParam });
  /** Initial search (query `q`). */
  readonly q = input('', { transform: optionalParam });

  private readonly api = inject(HelmApi);
  private readonly router = inject(Router);
  private readonly settings = inject(HELM_SETTINGS);

  protected readonly T = TEXTE.helm.katalog;
  protected readonly TH = TEXTE.helm;
  private readonly chartPattern = new RegExp(this.settings.chartNamePattern);

  protected readonly query = signal('');
  private readonly debounced = signal('');
  protected readonly repositoryId = signal('');
  protected readonly deprecated = signal(false);
  protected readonly ociRepo = signal('');
  protected readonly ociChart = signal('');

  protected readonly repos = resource({
    loader: ({ abortSignal }) => this.api.listRepositories(abortSignal),
  });
  protected readonly httpRepos = computed(() =>
    this.repos.hasValue() ? this.repos.value().repositories.filter((r) => !r.oci) : [],
  );
  protected readonly ociRepos = computed(() =>
    this.repos.hasValue() ? this.repos.value().repositories.filter((r) => r.oci) : [],
  );

  protected readonly charts = resource({
    params: () => ({
      query: this.debounced(),
      repositoryId: this.repositoryId(),
      deprecated: this.deprecated(),
    }),
    loader: ({ params, abortSignal }) =>
      this.api.searchCharts(
        params.query,
        params.repositoryId,
        params.deprecated,
        this.settings.searchLimit,
        abortSignal,
      ),
  });

  protected readonly subtitle = computed(() =>
    this.charts.hasValue()
      ? this.T.untertitel(this.charts.value().charts.length, this.charts.value().truncated)
      : '',
  );
  protected readonly loadError = computed(() => {
    const err = this.charts.error();
    return err ? helmError(err) : undefined;
  });
  protected readonly ociChartValid = computed(
    () => this.ociRepo() !== '' && this.chartPattern.test(this.ociChart().trim()),
  );

  constructor() {
    effect(() => {
      const q = this.q();
      untracked(() => {
        this.query.set(q);
        this.debounced.set(q.trim());
      });
    });
    let timer: ReturnType<typeof setTimeout> | undefined;
    effect(() => {
      const q = this.query().trim();
      clearTimeout(timer);
      timer = setTimeout(() => this.debounced.set(q), this.settings.searchDebounceMs);
    });
    effect(() => {
      const first = this.ociRepos()[0]?.id ?? '';
      untracked(() => {
        if (!this.ociRepos().some((r) => r.id === this.ociRepo())) {
          this.ociRepo.set(first);
        }
      });
    });
    inject(DestroyRef).onDestroy(() => clearTimeout(timer));
  }

  protected openOci(event: Event): void {
    event.preventDefault();
    if (!this.ociChartValid()) {
      return;
    }
    void this.router.navigate(['/helm/charts', this.ociRepo(), this.ociChart().trim()], {
      queryParams: this.cluster() ? { cluster: this.cluster() } : {},
    });
  }
}
