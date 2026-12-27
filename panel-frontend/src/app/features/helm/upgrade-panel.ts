import {
  ChangeDetectionStrategy,
  Component,
  computed,
  inject,
  input,
  linkedSignal,
  output,
  resource,
  signal,
} from '@angular/core';
import { ZAlert, ZButton, ZField, ZIcon, ZPanel, ZSelect, ZToast } from 'zenit-ui';
import { Role } from '../../../gen/zenitdeck/api/v1/auth_pb';
import type { HelmPlan } from '../../../gen/zenitdeck/api/v1/helm_pb';
import { Session } from '../../core/auth/session';
import { formatBytes } from '../../core/format';
import { APP_SETTINGS } from '../../core/settings/app-settings';
import { PhCodeEditor } from '../../placeholders/code-editor/code-editor';
import { StepUp, StepUpCanceledError } from '../../shared/step-up/step-up';
import {
  HelmApplyOptionsForm,
  defaultApplyOptions,
  toApplyOptions,
  type ApplyOptionsModel,
} from './apply-options';
import { HelmApi, type ReleaseRef, type UpgradeInput } from './helm-api';
import { helmError, helmErrorText, type HelmErrorView } from './helm-errors';
import { HelmPlanView } from './helm-plan-view';
import { HELM_SETTINGS } from './helm-settings';
import { byteLength } from './helm-view';
import { TEXTE } from '../../i18n/texte';

/**
 * Upgrade of a release, inline in the release detail: repository (preset
 * when the release was installed through ZenitDeck), chart version, the
 * complete values of the new revision (empty, or the previous values loaded
 * on request, which is audited), PlanUpgrade with diff, options and
 * UpgradeRelease with the plan digest. Emits the job id once started.
 */
@Component({
  selector: 'app-helm-upgrade-panel',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [
    HelmApplyOptionsForm,
    HelmPlanView,
    PhCodeEditor,
    ZAlert,
    ZButton,
    ZField,
    ZIcon,
    ZPanel,
    ZSelect,
  ],
  template: `
    <z-panel [title]="T.titel(release().name)" headingLevel="3">
      <div class="z-stack">
        <p class="body-sm z-muted">{{ T.text }}</p>
        @if (error(); as e) {
          <z-alert
            status="danger"
            icon="error"
            [title]="errorTitle()"
            data-testid="helm-upgrade-error"
          >
            {{ e.message }}
            @if (e.detail) {
              <span class="mono-sm">{{ e.detail }}</span>
            }
          </z-alert>
        }
        @if (!repositoryId()) {
          <p class="body-sm">{{ T.keinRepository }}</p>
        }
        <div class="helm-upgrade__row">
          <z-field [label]="T.repository" for="helm-upgrade-repo">
            <z-select>
              <select
                id="helm-upgrade-repo"
                [value]="repo()"
                (change)="repo.set($any($event.target).value)"
              >
                <option value="">{{ T.repositoryPlatzhalter }}</option>
                @for (
                  r of repositories.hasValue() ? repositories.value().repositories : [];
                  track r.id
                ) {
                  <option [value]="r.id">{{ r.name }}</option>
                }
              </select>
            </z-select>
          </z-field>
          <z-field [label]="TI.version" for="helm-upgrade-version">
            <z-select>
              <select
                id="helm-upgrade-version"
                [value]="version()"
                (change)="version.set($any($event.target).value)"
              >
                @for (v of versions(); track v) {
                  <option [value]="v">{{ v }}</option>
                }
              </select>
            </z-select>
          </z-field>
        </div>
        @if (canReadValues()) {
          <div class="z-cluster">
            <button
              zBtn="secondary"
              size="sm"
              type="button"
              [loading]="loadingValues()"
              (click)="loadValues()"
            >
              <z-icon name="history" />{{ T.werteLaden }}
            </button>
            <span class="caption z-subtle">{{ TR.werteHinweis }}</span>
          </div>
        }
        <app-ph-code-editor
          [label]="TI.werte"
          [hint]="TI.werteHinweis"
          [error]="tooLarge() ? TI.werteZuGross(maxText) : ''"
          [rows]="settings.valuesEditorRows"
          [statusText]="TI.editorStatus"
          [(value)]="values"
        />
        <div class="z-cluster">
          <button
            zBtn="secondary"
            type="button"
            [loading]="planning()"
            [disabled]="!repo() || tooLarge()"
            (click)="computePlan()"
          >
            <z-icon name="difference" />{{ TI.planen }}
          </button>
          <button zBtn="ghost" type="button" (click)="canceled.emit()">{{ T.abbrechen }}</button>
        </div>
        @if (plan(); as p) {
          <app-helm-plan-view [plan]="p" />
          <app-helm-apply-options [(value)]="options" />
          <div class="z-cluster">
            <button
              zBtn="primary"
              type="button"
              [loading]="starting()"
              [disabled]="!applyOptions()"
              (click)="start()"
            >
              <z-icon name="upgrade" />{{ T.bestaetigen }}
            </button>
          </div>
        }
      </div>
    </z-panel>
  `,
  styles: `
    .helm-upgrade__row {
      display: flex;
      flex-wrap: wrap;
      gap: var(--space-3) var(--space-4);
    }
  `,
})
export class HelmUpgradePanel {
  readonly release = input.required<ReleaseRef>();
  readonly chart = input.required<string>();
  readonly currentVersion = input('');
  /** Repository from the release label; empty when installed elsewhere. */
  readonly repositoryId = input('');
  /** Emits the job id once the upgrade started. */
  readonly started = output<string>();
  readonly canceled = output<void>();

  private readonly api = inject(HelmApi);
  private readonly session = inject(Session);
  private readonly stepUp = inject(StepUp);
  private readonly toast = inject(ZToast);
  protected readonly settings = inject(HELM_SETTINGS);

  protected readonly canReadValues = computed(() => this.session.user()?.role === Role.ADMIN);

  protected readonly T = TEXTE.helm.upgrade;
  protected readonly TI = TEXTE.helm.installation;
  protected readonly TR = TEXTE.helm.release;
  protected readonly maxText = formatBytes(
    this.settings.maxValuesBytes,
    inject(APP_SETTINGS).locale,
  );

  protected readonly repo = linkedSignal(() => this.repositoryId());
  protected readonly version = linkedSignal(() => this.currentVersion());
  protected readonly values = signal('');
  protected readonly options = signal<ApplyOptionsModel>(defaultApplyOptions(this.settings.apply));
  protected readonly loadingValues = signal(false);
  protected readonly planning = signal(false);
  protected readonly starting = signal(false);
  protected readonly error = signal<HelmErrorView | undefined>(undefined);
  protected readonly errorTitle = signal('');
  private readonly planned = signal<{ key: string; plan: HelmPlan } | undefined>(undefined);

  protected readonly repositories = resource({
    loader: ({ abortSignal }) => this.api.listRepositories(abortSignal),
  });
  protected readonly chartInfo = resource({
    params: () =>
      this.repo() ? { repositoryId: this.repo(), chart: this.chart(), version: '' } : undefined,
    loader: ({ params, abortSignal }) => this.api.getChart(params, abortSignal),
  });
  protected readonly versions = computed(() => {
    const list = this.chartInfo.hasValue()
      ? this.chartInfo.value().versions.map((v) => v.version)
      : [];
    const v = this.version();
    return v && !list.includes(v) ? [v, ...list] : list;
  });
  protected readonly tooLarge = computed(
    () => byteLength(this.values()) > this.settings.maxValuesBytes,
  );
  protected readonly input = computed<UpgradeInput>(() => ({
    clusterId: this.release().clusterId,
    namespace: this.release().namespace,
    releaseName: this.release().name,
    chart: { repositoryId: this.repo(), chart: this.chart(), version: this.version() },
    valuesYaml: this.values(),
  }));
  protected readonly plan = computed(() => {
    const p = this.planned();
    return p && p.key === JSON.stringify(this.input()) ? p.plan : undefined;
  });
  protected readonly applyOptions = computed(() =>
    toApplyOptions(this.options(), this.settings.apply.timeoutMaxSeconds),
  );

  /** Loads the user supplied values of the deployed revision (audited). */
  async loadValues(): Promise<void> {
    if (!this.canReadValues()) {
      return;
    }
    this.loadingValues.set(true);
    try {
      const res = await this.stepUp.run(() => this.api.getRelease(this.release(), 0, true));
      this.values.set(res.valuesYaml);
      this.toast.info(this.T.werteGeladen);
    } catch (err) {
      if (!(err instanceof StepUpCanceledError)) {
        this.toast.error(helmErrorText(err), { title: this.TR.werteFehler });
      }
    } finally {
      this.loadingValues.set(false);
    }
  }

  async computePlan(): Promise<void> {
    const input = this.input();
    this.planning.set(true);
    this.error.set(undefined);
    try {
      const plan = await this.api.planUpgrade(input);
      this.planned.set({ key: JSON.stringify(input), plan });
    } catch (err) {
      this.errorTitle.set(this.TI.planFehler);
      this.error.set(helmError(err));
    } finally {
      this.planning.set(false);
    }
  }

  async start(): Promise<void> {
    const plan = this.plan();
    const options = this.applyOptions();
    if (!plan || !options) {
      return;
    }
    this.starting.set(true);
    this.error.set(undefined);
    try {
      const id = await this.stepUp.run(() =>
        this.api.upgrade(this.input(), plan.planDigest, options),
      );
      this.toast.success(this.T.gestartet(this.release().name));
      this.started.emit(id);
    } catch (err) {
      if (!(err instanceof StepUpCanceledError)) {
        this.errorTitle.set(this.T.startFehler);
        this.error.set(helmError(err));
      }
    } finally {
      this.starting.set(false);
    }
  }
}
