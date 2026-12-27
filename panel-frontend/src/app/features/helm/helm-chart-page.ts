import { ChangeDetectionStrategy, Component, computed, inject, input, linkedSignal, resource, signal } from '@angular/core';
import { RouterLink } from '@angular/router';
import {
  ZAlert,
  ZAlertAction,
  ZBadge,
  ZButton,
  ZField,
  ZIcon,
  ZPageHeader,
  ZPanel,
  ZSelect,
  ZSkeleton,
  ZSpecList,
  ZTabGroup,
  ZTabPanel,
  ZTable,
  ZTableContainer,
  type ZSpecItem,
} from 'zenit-ui';
import type { GetHelmChartResponse } from '../../../gen/zenitdeck/api/v1/helm_pb';
import { Session } from '../../core/auth/session';
import { formatDateTime, toDate } from '../../core/format';
import { APP_SETTINGS } from '../../core/settings/app-settings';
import { PhCodeEditor } from '../../placeholders/code-editor/code-editor';
import { HelmApi } from './helm-api';
import { helmError } from './helm-errors';
import { optionalParam } from './helm-view';
import { TEXTE } from '../../i18n/texte';

/** Facts of a chart version. */
export function chartFacts(c: GetHelmChartResponse): ZSpecItem[] {
  const F = TEXTE.helm.chart.fakten;
  const items: ZSpecItem[] = [];
  if (c.chart) {
    items.push({ term: F.repository, value: c.chart.repositoryName, mono: true });
  }
  items.push({ term: F.version, value: c.version, mono: true });
  if (c.appVersion) {
    items.push({ term: F.appVersion, value: c.appVersion, mono: true });
  }
  if (c.kubeVersion) {
    items.push({ term: F.kubeVersion, value: c.kubeVersion, mono: true });
  }
  if (c.type) {
    items.push({ term: F.typ, value: c.type });
  }
  if (c.home) {
    items.push({ term: F.homepage, value: c.home, mono: true });
  }
  if (c.sources.length > 0) {
    items.push({ term: F.quellen, value: c.sources.join(', '), mono: true });
  }
  if (c.maintainers.length > 0) {
    items.push({ term: F.betreuer, value: c.maintainers.map((m) => m.name).join(', ') });
  }
  if (c.dependencies.length > 0) {
    items.push({ term: F.abhaengigkeiten, value: c.dependencies.join(', '), mono: true });
  }
  if (c.digest) {
    items.push({ term: F.digest, value: c.digest, mono: true });
  }
  return items;
}

/**
 * Chart detail (route `helm/charts/:repositoryId/:chart`, query `version`
 * and `cluster`): versions, metadata, README (as plain text, never as
 * HTML), default values.yaml and "Installieren" (operators), which opens
 * the install wizard `helm/install` with repository, chart, version and
 * cluster as query parameters.
 */
@Component({
  selector: 'app-helm-chart-page',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [
    PhCodeEditor,
    RouterLink,
    ZAlert,
    ZAlertAction,
    ZBadge,
    ZButton,
    ZField,
    ZIcon,
    ZPageHeader,
    ZPanel,
    ZSelect,
    ZSkeleton,
    ZSpecList,
    ZTabGroup,
    ZTabPanel,
    ZTable,
    ZTableContainer,
  ],
  template: `
    <div class="z-stack">
      <z-page-header [title]="chart()" [sub]="subtitle()">
        <a
          zBtn="ghost"
          routerLink="/helm/charts"
          [queryParams]="cluster() ? { cluster: cluster() } : {}"
        >
          <z-icon name="arrow_back" />{{ T.zurueck }}
        </a>
        @if (canInstall()) {
          <a
            zBtn="primary"
            routerLink="/helm/install"
            data-testid="helm-install-link"
            [queryParams]="installParams()"
          >
            <z-icon name="download" />{{ T.installieren }}
          </a>
        }
      </z-page-header>

      @if (loadError(); as e) {
        <z-alert status="danger" icon="error" [title]="T.ladeFehler">
          {{ e.message }}
          @if (e.detail) {
            <span class="mono-sm">{{ e.detail }}</span>
          }
          <button zAlertAction zBtn="secondary" size="sm" type="button" (click)="info.reload()">
            {{ TH.erneutLaden }}
          </button>
        </z-alert>
      }

      @if (info.hasValue()) {
        @let c = info.value();
        @if (c.chart?.deprecated) {
          <z-alert status="warning" icon="warning">{{ T.veraltet }}</z-alert>
        }
        @if (c.type === 'library') {
          <z-alert status="info" icon="info">{{ T.bibliothek }}</z-alert>
        }
        <z-panel
          [title]="c.chart?.description || chart()"
          headingLevel="2"
          [busy]="info.isLoading()"
        >
          <div class="z-stack">
            <z-field [label]="T.version" for="helm-chart-version">
              <z-select>
                <select
                  id="helm-chart-version"
                  [value]="selectedVersion() || c.version"
                  (change)="selectedVersion.set($any($event.target).value)"
                >
                  @for (v of c.versions; track v.version) {
                    <option [value]="v.version">{{ v.version }}</option>
                  }
                </select>
              </z-select>
            </z-field>
            <z-spec-list [items]="facts()" />
          </div>
        </z-panel>

        <z-tab-group [ariaLabel]="T.ansichten" [(value)]="tab">
          <z-tab-panel value="readme" [label]="T.tabs.readme">
            @if (c.readmeTruncated) {
              <p class="caption z-subtle">{{ T.gekuerzt }}</p>
            }
            <app-ph-code-editor
              readonly
              language="text"
              [label]="T.readme(chart())"
              [value]="c.readme"
              [emptyText]="T.readmeLeer"
            />
          </z-tab-panel>
          <z-tab-panel value="values" [label]="T.tabs.werte">
            @if (c.valuesTruncated) {
              <p class="caption z-subtle">{{ T.gekuerzt }}</p>
            }
            <app-ph-code-editor
              readonly
              [label]="T.werte(chart())"
              [value]="c.valuesYaml"
              [emptyText]="T.werteLeer"
            />
          </z-tab-panel>
          <z-tab-panel value="versions" [label]="T.tabs.versionen">
            <z-table-container [ariaLabel]="T.versionenRegion">
              <table zTable>
                <thead>
                  <tr>
                    <th>{{ T.versionenSpalten.version }}</th>
                    <th>{{ T.versionenSpalten.appVersion }}</th>
                    <th>{{ T.versionenSpalten.erstellt }}</th>
                    <th>{{ T.versionenSpalten.kube }}</th>
                  </tr>
                </thead>
                <tbody>
                  @for (v of c.versions; track v.version) {
                    <tr data-testid="helm-version-row">
                      <td class="mono-sm">
                        {{ v.version }}
                        @if (v.deprecated) {
                          <z-badge status="warning">{{ TK.veraltet }}</z-badge>
                        }
                      </td>
                      <td class="mono-sm">{{ v.appVersion || TH.unbekannt }}</td>
                      <td>{{ created(v.createdAt) }}</td>
                      <td class="mono-sm">{{ v.kubeVersion || TH.unbekannt }}</td>
                    </tr>
                  }
                </tbody>
              </table>
            </z-table-container>
          </z-tab-panel>
        </z-tab-group>
      } @else if (info.isLoading()) {
        <z-panel [title]="T.laedt" headingLevel="2" busy>
          <z-skeleton width="60%" />
        </z-panel>
      }
    </div>
  `,
})
export class HelmChartPage {
  readonly repositoryId = input.required<string>();
  readonly chart = input.required<string>();
  /** Query `version`; empty: latest stable. */
  readonly version = input('', { transform: optionalParam });
  /** Query `cluster`: install target to pass on. */
  readonly cluster = input('', { transform: optionalParam });

  private readonly api = inject(HelmApi);
  private readonly session = inject(Session);
  private readonly locale = inject(APP_SETTINGS).locale;

  protected readonly T = TEXTE.helm.chart;
  protected readonly TK = TEXTE.helm.katalog;
  protected readonly TH = TEXTE.helm;
  protected readonly tab = signal('readme');
  /** Version shown; follows the route until the user picks one. */
  protected readonly selectedVersion = linkedSignal(() => this.version());

  protected readonly info = resource({
    params: () => ({
      repositoryId: this.repositoryId(),
      chart: this.chart(),
      version: this.selectedVersion(),
    }),
    loader: ({ params, abortSignal }) => this.api.getChart(params, abortSignal),
  });

  protected readonly facts = computed(() =>
    this.info.hasValue() ? chartFacts(this.info.value()) : [],
  );
  protected readonly subtitle = computed(() =>
    this.info.hasValue()
      ? `${this.info.value().chart?.repositoryName ?? ''} · ${this.info.value().version}`
      : '',
  );
  protected readonly canInstall = computed(
    () => this.session.canWrite() && this.info.hasValue() && this.info.value().type !== 'library',
  );
  protected readonly installParams = computed(() => ({
    repositoryId: this.repositoryId(),
    chart: this.chart(),
    version: this.info.hasValue() ? this.info.value().version : this.selectedVersion(),
    ...(this.cluster() ? { cluster: this.cluster() } : {}),
  }));
  protected readonly loadError = computed(() => {
    const err = this.info.error();
    return err ? helmError(err) : undefined;
  });

  protected created(ts: Parameters<typeof toDate>[0]): string {
    const d = toDate(ts);
    return d ? formatDateTime(d, this.locale) : TEXTE.helm.unbekannt;
  }
}
