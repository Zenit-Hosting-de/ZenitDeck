import {
  ChangeDetectionStrategy,
  Component,
  DestroyRef,
  computed,
  inject,
  input,
  linkedSignal,
  resource,
  signal,
} from '@angular/core';
import { RouterLink } from '@angular/router';
import {
  ZAlert,
  ZAlertAction,
  ZBadge,
  ZButton,
  ZCheckbox,
  ZEmptyState,
  ZIcon,
  ZInput,
  ZInputGroup,
  ZPanel,
  ZPanelActions,
  ZSkeleton,
  ZTable,
  ZTableContainer,
} from 'zenit-ui';
import { Session } from '../../core/auth/session';
import { APP_SETTINGS } from '../../core/settings/app-settings';
import { onVisibleInterval } from '../../core/visibility';
import { HelmApi } from './helm-api';
import { helmError } from './helm-errors';
import { HelmReleaseDetail } from './helm-release-detail';
import { HELM_SETTINGS } from './helm-settings';
import { filterReleaseRows, toReleaseRows } from './helm-view';
import { TEXTE } from '../../i18n/texte';

/**
 * Tab "Helm" of the Kubernetes cluster detail (embed as
 * `<app-helm-releases-tab [clusterId]="id()" [readonly]="readonly" />` in a
 * `z-tab-panel`): the releases the acting user can see (all namespaces),
 * with status, revision, chart and app version; failed and pending ones
 * first. A release opens its detail in place of the table. "Chart
 * installieren" leads to the chart catalog with this cluster preselected.
 */
@Component({
  selector: 'app-helm-releases-tab',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [
    HelmReleaseDetail,
    RouterLink,
    ZAlert,
    ZAlertAction,
    ZBadge,
    ZButton,
    ZCheckbox,
    ZEmptyState,
    ZIcon,
    ZInput,
    ZInputGroup,
    ZPanel,
    ZPanelActions,
    ZSkeleton,
    ZTable,
    ZTableContainer,
  ],
  template: `
    @if (selected(); as s) {
      <app-helm-release-detail
        [clusterId]="clusterId()"
        [namespace]="s.namespace"
        [name]="s.name"
        [canChange]="canChange()"
        (back)="close()"
      />
    } @else {
      <div class="z-stack">
        @if (readonly()) {
          <z-alert status="neutral" icon="visibility">{{ T.nurLesen }}</z-alert>
        }
        @if (loadError(); as e) {
          <z-alert status="danger" icon="error" [title]="T.ladeFehler">
            {{ e.message }}
            @if (e.detail) {
              <span class="mono-sm">{{ e.detail }}</span>
            }
            <button
              zAlertAction
              zBtn="secondary"
              size="sm"
              type="button"
              (click)="releases.reload()"
            >
              {{ TH.erneutLaden }}
            </button>
          </z-alert>
        }
        @if (truncated()) {
          <z-alert status="warning" icon="warning">{{ T.gekuerzt }}</z-alert>
        }
        <z-panel
          [title]="subtitle() || T.titel"
          headingLevel="3"
          flush
          [busy]="releases.isLoading()"
        >
          <ng-container zPanelActions>
            <z-input-group icon="search">
              <input
                zInput
                type="search"
                [attr.aria-label]="T.filter"
                [placeholder]="T.filterPlatzhalter"
                [value]="filter()"
                (input)="filter.set($any($event.target).value)"
              />
            </z-input-group>
            <z-checkbox [(checked)]="allStates">{{ T.alleZustaende }}</z-checkbox>
            @if (canChange()) {
              <a
                zBtn="primary"
                size="sm"
                routerLink="/helm/charts"
                [queryParams]="{ cluster: clusterId() }"
                data-testid="helm-install-chart"
              >
                <z-icon name="add" />{{ T.installieren }}
              </a>
            }
            <button
              zBtn="ghost"
              iconOnly
              size="sm"
              type="button"
              [attr.aria-label]="TH.neuLaden"
              [loading]="releases.isLoading()"
              (click)="releases.reload()"
            >
              <z-icon name="refresh" />
            </button>
          </ng-container>
          @if (releases.isLoading() && !releases.hasValue()) {
            <z-table-container [ariaLabel]="T.laedt">
              <table zTable>
                <tbody>
                  @for (r of skeletonRows; track r) {
                    <tr>
                      <td><z-skeleton width="120px" /></td>
                      <td><z-skeleton width="80px" /></td>
                      <td><z-skeleton width="96px" /></td>
                    </tr>
                  }
                </tbody>
              </table>
            </z-table-container>
          } @else if (releases.hasValue() && rows().length === 0) {
            <z-empty-state [title]="T.leerTitel">{{ T.leerText }}</z-empty-state>
          } @else if (rows().length > 0 && visibleRows().length === 0) {
            <z-empty-state [title]="T.keinTreffer" />
          } @else if (visibleRows().length > 0) {
            <z-table-container [ariaLabel]="T.region">
              <table zTable>
                <thead>
                  <tr>
                    <th>{{ T.spalten.name }}</th>
                    <th>{{ T.spalten.namespace }}</th>
                    <th>{{ T.spalten.status }}</th>
                    <th>{{ T.spalten.revision }}</th>
                    <th>{{ T.spalten.chart }}</th>
                    <th>{{ T.spalten.appVersion }}</th>
                    <th>{{ T.spalten.aktualisiert }}</th>
                  </tr>
                </thead>
                <tbody>
                  @for (row of visibleRows(); track row.key) {
                    <tr data-testid="helm-release-row">
                      <td>
                        <button
                          zBtn="ghost"
                          size="sm"
                          type="button"
                          class="mono-sm"
                          [attr.aria-label]="T.oeffnen(row.name)"
                          (click)="open(row.namespace, row.name)"
                        >
                          {{ row.name }}
                        </button>
                      </td>
                      <td class="mono-sm">{{ row.namespace }}</td>
                      <td>
                        <z-badge [status]="row.status.badge" dot>{{ row.status.text }}</z-badge>
                      </td>
                      <td class="mono-sm">{{ row.revision }}</td>
                      <td class="mono-sm">{{ row.chart }}</td>
                      <td class="mono-sm">{{ row.appVersion || TH.unbekannt }}</td>
                      <td>{{ row.updated }}</td>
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
export class HelmReleasesTab {
  /** Id of the Kubernetes cluster. */
  readonly clusterId = input.required<string>();
  /** True when the cluster was imported in mode readonly (no writes offered). */
  readonly readonly = input(false);

  private readonly api = inject(HelmApi);
  private readonly session = inject(Session);
  private readonly settings = inject(HELM_SETTINGS);
  private readonly locale = inject(APP_SETTINGS).locale;

  protected readonly T = TEXTE.helm.releases;
  protected readonly TH = TEXTE.helm;
  protected readonly skeletonRows = [1, 2, 3];
  protected readonly filter = signal('');
  protected readonly allStates = signal(false);
  /** Release shown in the detail; reset when the cluster changes. */
  protected readonly selected = linkedSignal<
    string,
    { namespace: string; name: string } | undefined
  >({
    source: this.clusterId,
    computation: () => undefined,
  });

  protected readonly releases = resource({
    params: () => ({ clusterId: this.clusterId(), allStates: this.allStates() }),
    loader: ({ params, abortSignal }) =>
      this.api.listReleases(params.clusterId, '', params.allStates, abortSignal),
  });

  protected readonly canChange = computed(() => this.session.canWrite() && !this.readonly());
  protected readonly rows = computed(() =>
    this.releases.hasValue() ? toReleaseRows(this.releases.value().releases, this.locale) : [],
  );
  protected readonly visibleRows = computed(() => filterReleaseRows(this.rows(), this.filter()));
  protected readonly truncated = computed(
    () => this.releases.hasValue() && this.releases.value().truncated,
  );
  protected readonly subtitle = computed(() => {
    const rows = this.rows();
    return rows.length > 0
      ? this.T.untertitel(rows.length, rows.filter((r) => r.status.badge === 'danger').length)
      : '';
  });
  protected readonly loadError = computed(() => {
    const err = this.releases.error();
    return err ? helmError(err) : undefined;
  });

  constructor() {
    onVisibleInterval(
      this.settings.releasesRefreshMs,
      () => {
        if (!this.releases.isLoading() && !this.selected()) {
          this.releases.reload();
        }
      },
      { destroyRef: inject(DestroyRef) },
    );
  }

  protected open(namespace: string, name: string): void {
    this.selected.set({ namespace, name });
  }

  protected close(): void {
    this.selected.set(undefined);
    this.releases.reload();
  }
}
