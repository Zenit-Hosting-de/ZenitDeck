import { DialogRef } from '@angular/cdk/dialog';
import {
  ChangeDetectionStrategy,
  Component,
  DestroyRef,
  computed,
  inject,
  resource,
  signal,
} from '@angular/core';
import { takeUntilDestroyed } from '@angular/core/rxjs-interop';
import { FormField, form, maxLength, pattern, required, submit } from '@angular/forms/signals';
import { RouterLink } from '@angular/router';
import {
  ZAlert,
  ZAlertAction,
  ZBadge,
  ZButton,
  ZDialogActions,
  ZDialogLayout,
  ZField,
  ZInput,
  ZOptionGroup,
  ZStepper,
  ZToast,
  type ZOption,
} from 'zenit-ui';
import {
  K8sAgentMode,
  type CreateK8sImportResponse,
  type K8sCluster,
} from '../../../gen/zenitdeck/api/v1/kubernetes_pb';
import { formatDateTime, formatRelative, toDate } from '../../core/format';
import { APP_SETTINGS } from '../../core/settings/app-settings';
import { onVisibleInterval } from '../../core/visibility';
import { PhCodeBlock } from '../../placeholders/code-block/code-block';
import { fieldError } from '../../shared/forms';
import { StepUp, StepUpCanceledError } from '../../shared/step-up/step-up';
import { apiErrorText } from '../rollouts/api-errors';
import { agentRegistered } from './k8s-view';
import { KubernetesApi } from './kubernetes-api';
import { KUBERNETES_SETTINGS } from './kubernetes-settings';
import { TEXTE } from '../../i18n/texte';

/** Form model of the first step. */
export interface ImportModel {
  name: string;
  /** "full" or "readonly"; a string because it binds to the option group. */
  mode: string;
}

/** Where the import stands once the manifest exists. */
export type ImportState = 'waiting' | 'connected' | 'expired';

const MODES: Readonly<Record<string, K8sAgentMode>> = {
  full: K8sAgentMode.FULL,
  readonly: K8sAgentMode.READONLY,
};

/**
 * Wizard "Cluster importieren" (ARCHITECTURE.md 4.2) in a dialog with three
 * steps: name and agent mode (with an explanation of both modes), then the
 * `kubectl apply` command with copy action and the manifest address for a
 * review, then the confirmation once the cluster agent registered. While the
 * import token is valid it polls GetCluster every `importPollMs` and reports
 * the state in a polite live region. Closes with the id of the created
 * cluster, or `undefined` when none was created.
 */
@Component({
  selector: 'app-k8s-import-dialog',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [
    FormField,
    PhCodeBlock,
    RouterLink,
    ZAlert,
    ZAlertAction,
    ZBadge,
    ZButton,
    ZDialogActions,
    ZDialogLayout,
    ZField,
    ZInput,
    ZOptionGroup,
    ZStepper,
  ],
  templateUrl: './import-dialog.html',
})
export class ImportDialog {
  private readonly ref = inject<DialogRef<string | undefined>>(DialogRef);
  private readonly api = inject(KubernetesApi);
  private readonly stepUp = inject(StepUp);
  private readonly toast = inject(ZToast);
  private readonly settings = inject(KUBERNETES_SETTINGS);
  private readonly locale = inject(APP_SETTINGS).locale;

  protected readonly T = TEXTE.kubernetes.import;
  protected readonly steps = [...TEXTE.kubernetes.import.schritte];
  protected readonly fieldError = fieldError;
  protected readonly modeOptions: ZOption[] = [
    {
      value: 'full',
      title: this.T.modusFull,
      description: this.T.modusFullText,
      badge: this.T.empfohlen,
    },
    { value: 'readonly', title: this.T.modusReadonly, description: this.T.modusReadonlyText },
  ];

  protected readonly model = signal<ImportModel>({ name: '', mode: 'full' });
  protected readonly importForm = form(this.model, (p) => {
    required(p.name, { message: this.T.nameFehlt });
    maxLength(p.name, this.settings.clusterNameMaxLength, {
      message: this.T.nameZuLang(this.settings.clusterNameMaxLength),
    });
    pattern(p.name, new RegExp(this.settings.clusterNamePattern), { message: this.T.nameFormat });
  });

  protected readonly busy = signal(false);
  protected readonly error = signal('');
  protected readonly created = signal<CreateK8sImportResponse | undefined>(undefined);
  /** Latest state of the created cluster, refreshed by every poll. */
  protected readonly cluster = signal<K8sCluster | undefined>(undefined);

  private readonly now = signal(new Date());
  private readonly tick = signal(0);
  private readonly closed = signal(false);
  private stopPoll: (() => void) | undefined;
  private destroyed = false;

  private readonly expiresAt = computed(() => toDate(this.created()?.expiresAt));
  private readonly expired = computed(() => {
    const at = this.expiresAt();
    return at !== undefined && this.now().getTime() >= at.getTime();
  });

  protected readonly state = computed<ImportState>(() => {
    if (agentRegistered(this.cluster())) {
      return 'connected';
    }
    return this.expired() ? 'expired' : 'waiting';
  });

  /** Index of the current wizard step. */
  protected readonly step = computed(() => {
    if (!this.created()) {
      return 0;
    }
    return this.state() === 'connected' ? 2 : 1;
  });

  /** Asks the panel for the cluster while waiting for the agent. */
  protected readonly poll = resource({
    params: () => {
      const created = this.created();
      return !this.closed() && created?.cluster && this.state() === 'waiting'
        ? { id: created.cluster.id, tick: this.tick() }
        : undefined;
    },
    loader: async ({ params, abortSignal }) => {
      if (this.destroyed || abortSignal.aborted) {
        return false;
      }
      const res = await this.api.getCluster(params.id, abortSignal);
      if (this.destroyed || abortSignal.aborted) {
        return false;
      }
      this.cluster.set(res.cluster);
      return true;
    },
  });

  protected readonly expiry = computed(() => {
    const at = this.expiresAt();
    return at
      ? this.T.gueltigBis(
          formatDateTime(at, this.locale),
          formatRelative(at, this.now(), this.locale),
        )
      : '';
  });

  protected readonly remaining = computed(() => {
    const at = this.expiresAt();
    return at ? this.T.wartetText(formatRelative(at, this.now(), this.locale)) : '';
  });

  protected readonly connectedText = computed(() => {
    const c = this.cluster();
    return c ? this.T.verbundenText(c.version, c.nodeCount) : '';
  });

  constructor() {
    inject(DestroyRef).onDestroy(() => this.terminate());
    this.ref.closed?.pipe(takeUntilDestroyed()).subscribe(() => this.terminate());
  }

  protected create(event: Event): void {
    event.preventDefault();
    void submit(this.importForm, async () => {
      this.busy.set(true);
      this.error.set('');
      try {
        const { name, mode } = this.model();
        // CreateImport needs a fresh second factor (SECURITY.md 4.3).
        const res = await this.stepUp.run(() =>
          this.api.createImport(name.trim(), MODES[mode] ?? K8sAgentMode.FULL),
        );
        if (this.destroyed) {
          return;
        }
        this.now.set(new Date());
        this.cluster.set(res.cluster);
        this.created.set(res);
        this.startPolling();
      } catch (err) {
        if (!this.destroyed && !(err instanceof StepUpCanceledError)) {
          this.error.set(apiErrorText(err));
        }
      } finally {
        if (!this.destroyed) {
          this.busy.set(false);
        }
      }
    });
  }

  private startPolling(): void {
    this.stopPolling();
    if (this.destroyed) {
      return;
    }
    this.stopPoll = onVisibleInterval(
      this.settings.importPollMs,
      () => {
        if (this.destroyed) {
          this.stopPolling();
          return;
        }
        this.now.set(new Date());
        if (this.state() !== 'waiting') {
          this.stopPolling();
          return;
        }
        this.tick.update((n) => n + 1);
      },
      { refreshOnVisible: true },
    );
  }

  private stopPolling(): void {
    this.stopPoll?.();
    this.stopPoll = undefined;
  }

  private terminate(): void {
    this.destroyed = true;
    this.closed.set(true);
    this.stopPolling();
  }

  protected copied(): void {
    this.toast.success(this.T.kopiert);
  }

  protected copyFailed(): void {
    this.toast.error(this.T.kopierenFehler);
  }

  protected close(): void {
    this.terminate();
    this.ref.close(this.created()?.cluster?.id);
  }
}
