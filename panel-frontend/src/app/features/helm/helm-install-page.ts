import { ChangeDetectionStrategy, Component, computed, inject, input, linkedSignal, resource, signal } from '@angular/core';
import { RouterLink } from '@angular/router';
import {
  ZAlert,
  ZButton,
  ZCheckbox,
  ZCombobox,
  ZDisclosure,
  ZField,
  ZIcon,
  ZInput,
  ZPageHeader,
  ZPanel,
  ZSelect,
  ZStepper,
  ZToast,
  type ZComboOption,
} from 'zenit-ui';
import { K8sAgentMode, type K8sCluster } from '../../../gen/zenitdeck/api/v1/kubernetes_pb';
import type { HelmPlan } from '../../../gen/zenitdeck/api/v1/helm_pb';
import { Session } from '../../core/auth/session';
import { formatBytes } from '../../core/format';
import { APP_SETTINGS } from '../../core/settings/app-settings';
import { PhCodeEditor } from '../../placeholders/code-editor/code-editor';
import { StepUp, StepUpCanceledError } from '../../shared/step-up/step-up';
import { KubernetesApi } from '../kubernetes/kubernetes-api';
import { JobProgress } from '../updates/job-progress';
import {
  HelmApplyOptionsForm,
  defaultApplyOptions,
  toApplyOptions,
  type ApplyOptionsModel,
} from './apply-options';
import { HelmApi, type InstallInput } from './helm-api';
import { helmError, type HelmErrorView } from './helm-errors';
import { HelmPlanView } from './helm-plan-view';
import { HELM_SETTINGS } from './helm-settings';
import { byteLength, optionalParam } from './helm-view';
import { TEXTE } from '../../i18n/texte';

/** Cluster options: readonly clusters are listed but marked. */
export function clusterOptions(clusters: readonly K8sCluster[]): ZComboOption[] {
  const T = TEXTE.helm.installation;
  return [...clusters]
    .sort((a, b) => a.name.localeCompare(b.name))
    .map((c) => ({
      value: c.id,
      label: c.mode === K8sAgentMode.READONLY ? T.clusterNurLesen(c.name) : c.name,
    }));
}

/** Stable key of the plan inputs; a plan is only valid for the same key. */
export function installKey(input: InstallInput): string {
  return JSON.stringify(input);
}

/**
 * Install wizard (route `helm/install`, query `repositoryId`, `chart`,
 * `version`, `cluster`), four steps with `z-stepper`:
 *
 * 1. Ziel: cluster (not readonly), namespace (optionally created), release
 *    name, chart version.
 * 2. Werte: user values YAML (code editor placeholder), default values of
 *    the chart for reference or as a template.
 * 3. Vorschau: PlanInstall (server side dry run) with the diff per resource.
 * 4. Installation: wait/atomic/timeout, confirmation, InstallRelease with
 *    the plan digest, live job progress.
 *
 * Changing an input after the preview drops the plan, so only a previewed
 * state can be installed (the panel checks the digest again).
 */
@Component({
  selector: 'app-helm-install-page',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [
    HelmApplyOptionsForm,
    HelmPlanView,
    JobProgress,
    PhCodeEditor,
    RouterLink,
    ZAlert,
    ZButton,
    ZCheckbox,
    ZCombobox,
    ZDisclosure,
    ZField,
    ZIcon,
    ZInput,
    ZPageHeader,
    ZPanel,
    ZSelect,
    ZStepper,
  ],
  template: `
    <div class="z-stack">
      <z-page-header [title]="T.titel(chart() || '…')">
        <a
          zBtn="ghost"
          [routerLink]="chart() ? ['/helm/charts', repositoryId(), chart()] : ['/helm/charts']"
          [queryParams]="cluster() ? { cluster: cluster() } : {}"
        >
          <z-icon name="arrow_back" />{{ TC.zurueck }}
        </a>
      </z-page-header>

      @if (!repositoryId() || !chart()) {
        <z-alert status="warning" icon="warning">{{ T.fehlendesChart }}</z-alert>
      } @else if (!session.canWrite()) {
        <z-alert status="neutral" icon="lock">{{ TF.keineBerechtigung }}</z-alert>
      } @else {
        <z-stepper [steps]="steps" [current]="step()" />

        @if (error(); as e) {
          <z-alert
            status="danger"
            icon="error"
            [title]="errorTitle()"
            data-testid="helm-install-error"
          >
            {{ e.message }}
            @if (e.detail) {
              <span class="mono-sm">{{ e.detail }}</span>
            }
          </z-alert>
        }

        @switch (step()) {
          @case (0) {
            <z-panel [title]="steps[0]" headingLevel="2">
              <form id="helm-install-target" class="z-stack" novalidate (submit)="next($event)">
                <z-field
                  [label]="T.cluster"
                  for="helm-install-cluster"
                  [error]="touched() && !clusterOk() ? T.clusterFehlt : ''"
                >
                  <z-combobox
                    inputId="helm-install-cluster"
                    [options]="clusterChoices()"
                    [placeholder]="T.clusterPlatzhalter"
                    [emptyText]="T.clusterLeer"
                    [(value)]="clusterId"
                  />
                </z-field>
                <z-field
                  [label]="T.namespace"
                  for="helm-install-namespace"
                  [hint]="T.namespaceHinweis"
                  [error]="touched() && !namespaceOk() ? T.namespaceUngueltig : ''"
                >
                  <input
                    zInput
                    mono
                    id="helm-install-namespace"
                    autocomplete="off"
                    spellcheck="false"
                    [value]="namespace()"
                    (input)="namespace.set($any($event.target).value)"
                  />
                </z-field>
                <z-checkbox [(checked)]="createNamespace">{{ T.namespaceAnlegen }}</z-checkbox>
                <z-field
                  [label]="T.release"
                  for="helm-install-release"
                  [hint]="T.releaseHinweis"
                  [error]="touched() && !releaseOk() ? T.releaseUngueltig : ''"
                >
                  <input
                    zInput
                    mono
                    id="helm-install-release"
                    autocomplete="off"
                    spellcheck="false"
                    [value]="releaseName()"
                    (input)="releaseName.set($any($event.target).value)"
                  />
                </z-field>
                <z-field [label]="T.version" for="helm-install-version">
                  <z-select>
                    <select
                      id="helm-install-version"
                      [value]="chartVersion()"
                      (change)="chartVersion.set($any($event.target).value)"
                    >
                      @for (v of versions(); track v) {
                        <option [value]="v">{{ v }}</option>
                      }
                    </select>
                  </z-select>
                </z-field>
                <div class="z-cluster">
                  <button zBtn="primary" type="submit">{{ TH.weiter }}</button>
                </div>
              </form>
            </z-panel>
          }
          @case (1) {
            <z-panel [title]="steps[1]" headingLevel="2">
              <div class="z-stack">
                <app-ph-code-editor
                  [label]="T.werte"
                  [hint]="T.werteHinweis"
                  [error]="valuesTooLarge() ? T.werteZuGross(maxValuesText) : ''"
                  [rows]="settings.valuesEditorRows"
                  [statusText]="statusText"
                  [(value)]="valuesYaml"
                />
                @if (chartInfo.hasValue() && chartInfo.value().valuesYaml) {
                  <z-disclosure [title]="T.standardwerte">
                    <div class="z-stack">
                      <app-ph-code-editor
                        readonly
                        [label]="T.standardwerte"
                        [value]="chartInfo.value().valuesYaml"
                      />
                      <div class="z-cluster">
                        <button zBtn="secondary" size="sm" type="button" (click)="useDefaults()">
                          {{ T.standardwerteUebernehmen }}
                        </button>
                      </div>
                    </div>
                  </z-disclosure>
                }
                <div class="z-cluster">
                  <button zBtn="ghost" type="button" (click)="step.set(0)">{{ TH.zurueck }}</button>
                  <button
                    zBtn="primary"
                    type="button"
                    [loading]="planning()"
                    [disabled]="valuesTooLarge()"
                    (click)="computePlan()"
                  >
                    <z-icon name="difference" />{{ T.planen }}
                  </button>
                </div>
              </div>
            </z-panel>
          }
          @case (2) {
            <z-panel [title]="TP.titel" headingLevel="2">
              <div class="z-stack">
                @if (plan(); as p) {
                  <app-helm-plan-view [plan]="p" />
                } @else {
                  <z-alert status="info" icon="info">{{ TP.veraltet }}</z-alert>
                }
                <div class="z-cluster">
                  <button zBtn="ghost" type="button" (click)="step.set(1)">{{ TH.zurueck }}</button>
                  <button zBtn="primary" type="button" [disabled]="!plan()" (click)="step.set(3)">
                    {{ TH.weiter }}
                  </button>
                </div>
              </div>
            </z-panel>
          }
          @default {
            <z-panel [title]="steps[3]" headingLevel="2">
              <div class="z-stack">
                @if (jobId(); as id) {
                  <app-job-progress [jobId]="id" [canWrite]="true" [closable]="false" />
                  <div class="z-cluster">
                    <a zBtn="secondary" [routerLink]="['/kubernetes', clusterId()]">
                      {{ T.zuDenReleases }}
                    </a>
                  </div>
                } @else {
                  <app-helm-apply-options [(value)]="options" />
                  <p class="body-sm" data-testid="helm-install-summary">
                    {{ T.bestaetigung(releaseName().trim(), namespace().trim(), clusterName()) }}
                  </p>
                  <div class="z-cluster">
                    <button zBtn="ghost" type="button" (click)="step.set(2)">
                      {{ TH.zurueck }}
                    </button>
                    <button
                      zBtn="primary"
                      type="button"
                      [loading]="installing()"
                      [disabled]="!plan() || !applyOptions()"
                      (click)="install()"
                    >
                      <z-icon name="rocket_launch" />{{ T.bestaetigen }}
                    </button>
                  </div>
                }
              </div>
            </z-panel>
          }
        }
      }
    </div>
  `,
})
export class HelmInstallPage {
  /** Query parameters (withComponentInputBinding). */
  readonly repositoryId = input('', { transform: optionalParam });
  readonly chart = input('', { transform: optionalParam });
  readonly version = input('', { transform: optionalParam });
  readonly cluster = input('', { transform: optionalParam });

  private readonly api = inject(HelmApi);
  private readonly kubernetes = inject(KubernetesApi);
  private readonly stepUp = inject(StepUp);
  private readonly toast = inject(ZToast);
  protected readonly session = inject(Session);
  protected readonly settings = inject(HELM_SETTINGS);

  protected readonly T = TEXTE.helm.installation;
  protected readonly TC = TEXTE.helm.chart;
  protected readonly TP = TEXTE.helm.plan;
  protected readonly TF = TEXTE.helm.fehler;
  protected readonly TH = TEXTE.helm;
  protected readonly steps = [...TEXTE.helm.installation.schritte];
  protected readonly statusText = TEXTE.helm.installation.editorStatus;
  protected readonly maxValuesText = formatBytes(
    this.settings.maxValuesBytes,
    inject(APP_SETTINGS).locale,
  );
  private readonly namespacePattern = new RegExp(this.settings.namespacePattern);
  private readonly releasePattern = new RegExp(this.settings.releaseNamePattern);

  protected readonly step = signal(0);
  protected readonly touched = signal(false);
  protected readonly clusterId = linkedSignal(() => this.cluster());
  protected readonly namespace = signal(this.settings.defaultNamespace);
  protected readonly createNamespace = signal(false);
  protected readonly releaseName = linkedSignal(() => this.chart().toLowerCase().slice(0, 53));
  protected readonly chartVersion = linkedSignal(() => this.version());
  protected readonly valuesYaml = signal('');
  protected readonly options = signal<ApplyOptionsModel>(defaultApplyOptions(this.settings.apply));

  protected readonly planning = signal(false);
  protected readonly installing = signal(false);
  protected readonly error = signal<HelmErrorView | undefined>(undefined);
  protected readonly errorTitle = signal('');
  protected readonly jobId = signal('');
  private readonly planned = signal<{ key: string; plan: HelmPlan } | undefined>(undefined);

  protected readonly clusters = resource({
    loader: ({ abortSignal }) => this.kubernetes.listClusters(abortSignal),
  });
  protected readonly chartInfo = resource({
    params: () =>
      this.repositoryId() && this.chart()
        ? { repositoryId: this.repositoryId(), chart: this.chart(), version: this.version() }
        : undefined,
    loader: ({ params, abortSignal }) => this.api.getChart(params, abortSignal),
  });

  protected readonly clusterChoices = computed(() =>
    this.clusters.hasValue() ? clusterOptions(this.clusters.value()) : [],
  );
  private readonly selectedCluster = computed(() =>
    this.clusters.hasValue()
      ? this.clusters.value().find((c) => c.id === this.clusterId())
      : undefined,
  );
  protected readonly clusterName = computed(() => this.selectedCluster()?.name ?? this.clusterId());
  protected readonly versions = computed(() => {
    const list = this.chartInfo.hasValue()
      ? this.chartInfo.value().versions.map((v) => v.version)
      : [];
    const chosen =
      this.chartVersion() || (this.chartInfo.hasValue() ? this.chartInfo.value().version : '');
    return chosen && !list.includes(chosen) ? [chosen, ...list] : list;
  });
  protected readonly clusterOk = computed(() => {
    const c = this.selectedCluster();
    return c !== undefined && c.mode !== K8sAgentMode.READONLY;
  });
  protected readonly namespaceOk = computed(() =>
    this.namespacePattern.test(this.namespace().trim()),
  );
  protected readonly releaseOk = computed(() =>
    this.releasePattern.test(this.releaseName().trim()),
  );
  protected readonly valuesTooLarge = computed(
    () => byteLength(this.valuesYaml()) > this.settings.maxValuesBytes,
  );

  protected readonly input = computed<InstallInput>(() => ({
    clusterId: this.clusterId(),
    namespace: this.namespace().trim(),
    releaseName: this.releaseName().trim(),
    chart: {
      repositoryId: this.repositoryId(),
      chart: this.chart(),
      version:
        this.chartVersion() || (this.chartInfo.hasValue() ? this.chartInfo.value().version : ''),
    },
    valuesYaml: this.valuesYaml(),
    createNamespace: this.createNamespace(),
  }));
  /** The plan, as long as the inputs did not change since it was computed. */
  protected readonly plan = computed(() => {
    const p = this.planned();
    return p && p.key === installKey(this.input()) ? p.plan : undefined;
  });
  protected readonly applyOptions = computed(() =>
    toApplyOptions(this.options(), this.settings.apply.timeoutMaxSeconds),
  );

  protected next(event: Event): void {
    event.preventDefault();
    this.touched.set(true);
    if (this.clusterOk() && this.namespaceOk() && this.releaseOk()) {
      this.error.set(undefined);
      this.step.set(1);
    }
  }

  protected useDefaults(): void {
    if (this.chartInfo.hasValue()) {
      this.valuesYaml.set(this.chartInfo.value().valuesYaml);
    }
  }

  async computePlan(): Promise<void> {
    const input = this.input();
    this.planning.set(true);
    this.error.set(undefined);
    try {
      const plan = await this.api.planInstall(input);
      this.planned.set({ key: installKey(input), plan });
      this.step.set(2);
    } catch (err) {
      this.errorTitle.set(this.T.planFehler);
      this.error.set(helmError(err));
    } finally {
      this.planning.set(false);
    }
  }

  async install(): Promise<void> {
    const plan = this.plan();
    const options = this.applyOptions();
    if (!plan || !options) {
      return;
    }
    this.installing.set(true);
    this.error.set(undefined);
    try {
      const id = await this.stepUp.run(() =>
        this.api.install(this.input(), plan.planDigest, options),
      );
      this.toast.success(this.T.gestartet(this.input().releaseName));
      this.jobId.set(id);
    } catch (err) {
      if (!(err instanceof StepUpCanceledError)) {
        this.errorTitle.set(this.T.startFehler);
        this.error.set(helmError(err));
      }
    } finally {
      this.installing.set(false);
    }
  }
}
