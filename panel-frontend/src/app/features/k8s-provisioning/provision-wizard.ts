import { ChangeDetectionStrategy, Component, computed, effect, inject, resource, signal, untracked } from '@angular/core';
import { RouterLink } from '@angular/router';
import { firstValueFrom } from 'rxjs';
import {
  ZAlert,
  ZAlertAction,
  ZButton,
  ZDialog,
  ZEmptyState,
  ZField,
  ZIcon,
  ZInput,
  ZOptionGroup,
  ZPageHeader,
  ZPanel,
  ZSelect,
  ZSkeleton,
  ZToast,
  ZWizard,
  ZWizardActions,
  ZWizardStep,
  type ZOption,
  type ZWizardState,
} from 'zenit-ui';
import type {
  ProvDistribution,
  ProvPlan,
  ProvRun,
} from '../../../gen/zenitdeck/api/v1/provisioning_pb';
import { ServerApi } from '../../core/api/server-api';
import { Session } from '../../core/auth/session';
import { APP_SETTINGS } from '../../core/settings/app-settings';
import {
  buildConfig,
  defaultValues,
  parseConfigSchema,
  validateValues,
  type SchemaField,
  type SchemaValues,
} from './config-schema';
import { K8S_PROVISIONING_SETTINGS } from './k8s-provisioning-settings';
import { checkSelection, toServerPickRows, type MemberSelection } from './members-model';
import { preflightView, type PreflightView } from './plan-model';
import { PlanPreview } from './plan-preview';
import { PreflightResults } from './preflight-results';
import { ProvisioningApi } from './provisioning-api';
import { provisioningError, type ProvisioningErrorView } from './provisioning-errors';
import { RunProgress } from './run-progress';
import { SchemaForm } from './schema-form';
import { ServerPicker } from './server-picker';
import { TEXTE } from '../../i18n/texte';

/** Cluster names accepted by the panel (provisioning.clusterNameRe). */
export const CLUSTER_NAME_PATTERN = /^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$/;

/** Steps of the wizard, 1-based like the step numbers of `z-wizard`. */
export type WizardStep = 1 | 2 | 3 | 4;

/** State of wizard step `step` while `current` is open. */
export function wizardState(step: WizardStep, current: WizardStep): ZWizardState {
  return step < current ? 'done' : step === current ? 'current' : 'locked';
}

/** Error of the cluster name ('' = fine). */
export function clusterNameError(name: string): string {
  const A = TEXTE.k8sProvisioning.assistent;
  const n = name.trim();
  if (n === '') {
    return A.nameFehlt;
  }
  return CLUSTER_NAME_PATTERN.test(n) ? '' : A.nameFormat;
}

/** Version preselected for a distribution: its default, else the newest. */
export function defaultVersion(d: ProvDistribution | undefined): string {
  if (!d) {
    return '';
  }
  return d.defaultVersion && d.versions.includes(d.defaultVersion)
    ? d.defaultVersion
    : (d.versions[0] ?? '');
}

/** True if a configuration enables the S3 snapshot target (credentials needed). */
export function wantsS3(config: Readonly<Record<string, unknown>>): boolean {
  const snaps = config['etcd_snapshots'];
  return typeof snaps === 'object' && snaps !== null && 's3' in snaps;
}

/**
 * Wizard "Cluster aufsetzen" (route `/kubernetes/new`): name, distribution
 * and version (GetDistributions), servers with their roles, the
 * configuration form generated from the JSON schema of the distribution
 * (CNI, networks, ingress, storage class, etcd snapshot schedule and S3
 * target with write-only credentials), then the preflight per server and
 * the plan preview (steps per batch, warnings, destructive badge). After the
 * confirmation the page follows the run live (steps plus job log).
 * Creating clusters needs the admin role; the panel enforces it.
 */
@Component({
  selector: 'app-k8s-provision-wizard',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [
    RouterLink,
    PlanPreview,
    PreflightResults,
    RunProgress,
    SchemaForm,
    ServerPicker,
    ZAlert,
    ZAlertAction,
    ZButton,
    ZEmptyState,
    ZField,
    ZIcon,
    ZInput,
    ZOptionGroup,
    ZPageHeader,
    ZPanel,
    ZSelect,
    ZSkeleton,
    ZWizard,
    ZWizardActions,
    ZWizardStep,
  ],
  templateUrl: './provision-wizard.html',
  styles: `
    .k8s-s3 {
      border: 0;
      margin: 0;
      padding: 0;
    }
  `,
})
export class ProvisionWizard {
  private readonly api = inject(ProvisioningApi);
  private readonly servers = inject(ServerApi);
  private readonly dialog = inject(ZDialog);
  private readonly toast = inject(ZToast);
  private readonly locale = inject(APP_SETTINGS).locale;
  protected readonly settings = inject(K8S_PROVISIONING_SETTINGS);
  protected readonly isAdmin = inject(Session).isAdmin;
  protected readonly canWrite = inject(Session).canWrite;

  protected readonly TEXTE = TEXTE.k8sProvisioning;
  protected readonly A = TEXTE.k8sProvisioning.assistent;
  protected readonly S = TEXTE.k8sProvisioning.server;
  protected readonly skeletonRows = [0, 1, 2];

  protected readonly distributions = resource({
    loader: ({ abortSignal }) => this.api.getDistributions(abortSignal),
  });
  protected readonly serverList = resource({
    loader: ({ abortSignal }) => this.servers.listServers({}, abortSignal),
  });

  protected readonly step = signal<WizardStep>(1);
  protected readonly name = signal('');
  protected readonly distName = signal('');
  protected readonly version = signal('');
  protected readonly members = signal<readonly MemberSelection[]>([]);
  protected readonly values = signal<SchemaValues>({});
  protected readonly s3AccessKey = signal('');
  protected readonly s3SecretKey = signal('');
  /** Set after "Weiter" was pressed on the step, to show every error. */
  protected readonly submitted = signal<ReadonlySet<WizardStep>>(new Set());

  protected readonly preflight = signal<PreflightView | undefined>(undefined);
  protected readonly plan = signal<ProvPlan | undefined>(undefined);
  protected readonly planning = signal(false);
  protected readonly planError = signal<ProvisioningErrorView | undefined>(undefined);
  protected readonly starting = signal(false);
  /** The started run; the page then shows its progress instead of the wizard. */
  protected readonly run = signal<ProvRun | undefined>(undefined);

  protected readonly distList = computed(() =>
    this.distributions.hasValue() ? this.distributions.value() : [],
  );
  protected readonly enabledDists = computed(() =>
    this.distList().filter((d) => d.versions.length > 0),
  );
  protected readonly dist = computed(() => this.distList().find((d) => d.name === this.distName()));

  protected readonly distOptions = computed<ZOption[]>(() =>
    this.distList().map((d) => ({
      value: d.name,
      title: d.name === 'rke2' ? 'RKE2' : d.name,
      description: this.A.distributionen[d.name] ?? '',
      disabled: d.versions.length === 0,
      disabledReason: d.versions.length === 0 ? this.A.nichtFreigegeben : undefined,
    })),
  );

  /** Fields of the configuration form; empty if the schema cannot be read. */
  protected readonly fields = computed<SchemaField[]>(() => {
    const d = this.dist();
    if (!d?.configSchemaJson) {
      return [];
    }
    try {
      return parseConfigSchema(d.configSchemaJson, ['version']);
    } catch {
      return [];
    }
  });

  protected readonly schemaErrors = computed(() => validateValues(this.fields(), this.values()));

  protected readonly config = computed(() =>
    buildConfig(this.fields(), this.values(), { version: this.version() }),
  );
  protected readonly needsS3 = computed(() => wantsS3(this.config()));

  protected readonly nameError = computed(() => clusterNameError(this.name()));

  protected readonly pickRows = computed(() =>
    toServerPickRows(
      this.serverList.hasValue() ? this.serverList.value() : [],
      new Set(),
      this.locale,
    ),
  );
  protected readonly serverNames = computed(
    () => new Map(this.pickRows().map((r) => [r.id, r.name] as const)),
  );
  protected readonly selection = computed(() =>
    checkSelection(this.members(), this.settings.maxNodes),
  );

  protected readonly s3Error = computed(() =>
    this.needsS3() && (this.s3AccessKey().trim() === '' || this.s3SecretKey().trim() === '')
      ? this.A.s3Fehlt
      : '',
  );

  protected readonly summaries = computed(() => {
    const cps = this.members().filter((m) => m.role === 'control-plane').length;
    const cni = this.values()['cni'];
    return {
      1: this.name()
        ? this.A.zusammenfassung.grundlagen(this.name(), this.distName(), this.version())
        : '',
      2:
        this.members().length > 0
          ? this.A.zusammenfassung.server(cps, this.members().length - cps)
          : '',
      3:
        this.fields().length > 0
          ? this.A.zusammenfassung.konfiguration(typeof cni === 'string' ? cni : '')
          : '',
    };
  });

  constructor() {
    // Preselect the first enabled distribution once they are loaded.
    effect(() => {
      const enabled = this.enabledDists();
      untracked(() => {
        if (enabled.length > 0 && !this.distName()) {
          this.selectDist(enabled[0].name);
        }
      });
    });
  }

  protected state(step: WizardStep): ZWizardState {
    return wizardState(step, this.step());
  }

  protected shown(step: WizardStep): boolean {
    return this.submitted().has(step);
  }

  protected selectDist(name: string): void {
    if (name === this.distName()) {
      return;
    }
    this.distName.set(name);
    const d = this.distList().find((x) => x.name === name);
    this.version.set(defaultVersion(d));
    this.values.set(defaultValues(this.fields()));
    this.resetPlan();
  }

  protected goTo(step: WizardStep): void {
    this.step.set(step);
  }

  /** Validates the current step and opens the next one. */
  protected next(from: WizardStep): void {
    this.submitted.update((s) => new Set([...s, from]));
    const ok =
      from === 1
        ? this.nameError() === '' && this.version() !== ''
        : from === 2
          ? this.selection().errors.length === 0
          : Object.keys(this.schemaErrors()).length === 0 && this.s3Error() === '';
    if (!ok) {
      return;
    }
    this.resetPlan();
    this.step.set((from + 1) as WizardStep);
    if (from === 3) {
      void this.check();
    }
  }

  protected inputValue(event: Event): string {
    return (event.target as HTMLInputElement).value;
  }

  protected setVersion(event: Event): void {
    this.version.set((event.target as HTMLSelectElement).value);
    this.resetPlan();
  }

  private resetPlan(): void {
    this.preflight.set(undefined);
    this.plan.set(undefined);
    this.planError.set(undefined);
  }

  /** Runs the preflight and, if nothing blocks, stores the plan. */
  protected async check(): Promise<void> {
    if (this.planning()) {
      return;
    }
    this.resetPlan();
    this.planning.set(true);
    try {
      const report = await this.api.preflight(this.distName(), this.config(), this.members());
      const view = report ? preflightView(report, this.serverNames()) : undefined;
      this.preflight.set(view);
      if (view && !view.ok) {
        return;
      }
      const res = await this.api.planCreate({
        name: this.name().trim(),
        distribution: this.distName(),
        config: this.config(),
        members: this.members(),
        s3: this.needsS3()
          ? { accessKey: this.s3AccessKey().trim(), secretKey: this.s3SecretKey().trim() }
          : undefined,
      });
      if (res.report) {
        this.preflight.set(preflightView(res.report, this.serverNames()));
      }
      this.plan.set(res.plan);
    } catch (err) {
      this.planError.set(provisioningError(err));
    } finally {
      this.planning.set(false);
    }
  }

  /** Confirms the plan after a last question and follows the run. */
  protected async confirm(): Promise<void> {
    const plan = this.plan();
    if (!plan || this.starting()) {
      return;
    }
    const ok = await firstValueFrom(
      this.dialog.confirm({
        title: this.A.bestaetigenTitel(plan.clusterName || this.name()),
        body: this.A.bestaetigenText(this.members().length),
        confirmLabel: this.A.bestaetigen,
        cancelLabel: this.A.abbrechen,
      }),
      { defaultValue: false },
    );
    if (!ok) {
      return;
    }
    this.starting.set(true);
    try {
      const run = await this.api.createCluster(plan.runId);
      this.run.set(run);
      this.toast.success(this.A.gestartet);
    } catch (err) {
      const view = provisioningError(err);
      this.planError.set(view);
      if (view.kind === 'expired') {
        this.plan.set(undefined);
      }
    } finally {
      this.starting.set(false);
    }
  }

  /** Back to an empty wizard (after a finished run). */
  protected restart(): void {
    this.run.set(undefined);
    this.resetPlan();
    this.name.set('');
    this.members.set([]);
    this.values.set(defaultValues(this.fields()));
    this.s3AccessKey.set('');
    this.s3SecretKey.set('');
    this.submitted.set(new Set());
    this.step.set(1);
  }

  protected clusterLink(): string[] {
    const id = this.run()?.plan?.clusterId;
    return id ? [this.settings.kubernetesPath, id] : [this.settings.kubernetesPath];
  }
}
