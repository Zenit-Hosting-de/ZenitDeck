import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import { ChangeDetectionStrategy, Component, computed, inject, signal } from '@angular/core';
import { FormField, form, maxLength, submit } from '@angular/forms/signals';
import {
  ZAlert,
  ZButton,
  ZDialogActions,
  ZDialogLayout,
  ZField,
  ZIcon,
  ZInput,
  ZSelect,
  ZToast,
} from 'zenit-ui';
import type { CreateKubeconfigResponse } from '../../../gen/zenitdeck/api/v1/kubernetes_pb';
import { formatDateTime, toDate } from '../../core/format';
import { APP_SETTINGS } from '../../core/settings/app-settings';
import { PhCodeBlock } from '../../placeholders/code-block/code-block';
import { fieldError } from '../../shared/forms';
import { StepUp, StepUpCanceledError } from '../../shared/step-up/step-up';
import { apiErrorText } from '../rollouts/api-errors';
import { downloadText } from './download';
import { kubeconfigFileName, kubeconfigToken } from './k8s-view';
import { KubernetesApi } from './kubernetes-api';
import { KUBERNETES_SETTINGS } from './kubernetes-settings';
import { TEXTE } from '../../i18n/texte';

/** Input of {@link KubeconfigDialog}. */
export interface KubeconfigDialogData {
  readonly clusterId: string;
  readonly clusterName: string;
}

/** Form model; the lifetime is a string because it binds to a native select. */
export interface KubeconfigModel {
  name: string;
  ttlSeconds: string;
}

/**
 * Dialog "kubeconfig herunterladen" (ARCHITECTURE.md 5.3): optional label and
 * lifetime, then the token and the complete kubeconfig, shown once, with copy
 * actions and a download of the YAML file. Closes with `true` once a token
 * was created, so the caller reloads its token list.
 */
@Component({
  selector: 'app-k8s-kubeconfig-dialog',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [
    FormField,
    PhCodeBlock,
    ZAlert,
    ZButton,
    ZDialogActions,
    ZDialogLayout,
    ZField,
    ZIcon,
    ZInput,
    ZSelect,
  ],
  template: `
    <z-dialog [title]="T.titel(data.clusterName)">
      @if (result(); as res) {
        <div class="z-stack" data-testid="kubeconfig-result">
          <z-alert status="warning" icon="key" [title]="T.einmaligTitel">{{
            T.einmaligText
          }}</z-alert>
          @if (expiry()) {
            <p class="body-sm">{{ expiry() }}</p>
          }
          @if (token()) {
            <app-ph-code-block
              [code]="token()"
              [label]="T.tokenLabel"
              [copyLabel]="T.tokenKopieren"
              [rows]="1"
              (copied)="copied()"
              (copyFailed)="copyFailed()"
            />
          }
          <app-ph-code-block
            [code]="res.kubeconfig"
            [label]="T.yamlLabel"
            [hint]="T.yamlHinweis"
            [copyLabel]="T.yamlKopieren"
            [rows]="10"
            (copied)="copied()"
            (copyFailed)="copyFailed()"
          />
        </div>
      } @else {
        <form id="k8s-kubeconfig-form" class="z-stack" novalidate (submit)="create($event)">
          <p class="body-sm">{{ T.text }}</p>
          @if (error()) {
            <z-alert status="danger" icon="error" [title]="T.fehler">{{ error() }}</z-alert>
          }
          <z-field
            [label]="T.name"
            for="k8s-kubeconfig-name"
            [hint]="T.nameHinweis"
            [error]="fieldError(kubeconfigForm.name())"
          >
            <input
              zInput
              id="k8s-kubeconfig-name"
              autocomplete="off"
              [formField]="kubeconfigForm.name"
            />
          </z-field>
          <z-field [label]="T.gueltigkeit" for="k8s-kubeconfig-ttl" [hint]="T.gueltigkeitHinweis">
            <z-select>
              <select id="k8s-kubeconfig-ttl" [formField]="kubeconfigForm.ttlSeconds">
                @for (option of ttlOptions; track option.value) {
                  <option [value]="option.value">{{ option.label }}</option>
                }
              </select>
            </z-select>
          </z-field>
        </form>
      }

      @if (result()) {
        <ng-container zDialogActions>
          <button zBtn="secondary" type="button" (click)="download()">
            <z-icon name="download" />{{ T.herunterladen }}
          </button>
          <button zBtn="primary" type="button" (click)="close()">{{ T.fertig }}</button>
        </ng-container>
      } @else {
        <ng-container zDialogActions>
          <button zBtn="ghost" type="button" (click)="close()">{{ T.abbrechen }}</button>
          <button zBtn="primary" type="submit" form="k8s-kubeconfig-form" [loading]="busy()">
            {{ T.erzeugen }}
          </button>
        </ng-container>
      }
    </z-dialog>
  `,
})
export class KubeconfigDialog {
  protected readonly data = inject<KubeconfigDialogData>(DIALOG_DATA);
  private readonly ref = inject<DialogRef<boolean>>(DialogRef);
  private readonly api = inject(KubernetesApi);
  private readonly stepUp = inject(StepUp);
  private readonly toast = inject(ZToast);
  private readonly settings = inject(KUBERNETES_SETTINGS);
  private readonly locale = inject(APP_SETTINGS).locale;

  protected readonly T = TEXTE.kubernetes.kubeconfig;
  protected readonly fieldError = fieldError;

  protected readonly ttlOptions = this.settings.kubeconfigTtlOptionsSeconds.map((seconds) => ({
    value: String(seconds),
    label: this.T.ttl(seconds),
  }));

  protected readonly model = signal<KubeconfigModel>({
    name: '',
    ttlSeconds: String(this.settings.kubeconfigDefaultTtlSeconds),
  });
  protected readonly kubeconfigForm = form(this.model, (p) => {
    maxLength(p.name, this.settings.kubeconfigNameMaxLength, {
      message: this.T.nameZuLang(this.settings.kubeconfigNameMaxLength),
    });
  });

  protected readonly busy = signal(false);
  protected readonly error = signal('');
  protected readonly result = signal<CreateKubeconfigResponse | undefined>(undefined);
  protected readonly token = computed(() => kubeconfigToken(this.result()?.kubeconfig ?? ''));
  protected readonly expiry = computed(() => {
    const at = toDate(this.result()?.token?.expiresAt);
    return at ? this.T.gueltigBis(formatDateTime(at, this.locale)) : '';
  });

  protected create(event: Event): void {
    event.preventDefault();
    void submit(this.kubeconfigForm, async () => {
      this.busy.set(true);
      this.error.set('');
      try {
        const { name, ttlSeconds } = this.model();
        // CreateKubeconfig needs a fresh second factor (SECURITY.md 4.3).
        this.result.set(
          await this.stepUp.run(() =>
            this.api.createKubeconfig(this.data.clusterId, Number(ttlSeconds), name.trim()),
          ),
        );
      } catch (err) {
        if (!(err instanceof StepUpCanceledError)) {
          this.error.set(apiErrorText(err));
        }
      } finally {
        this.busy.set(false);
      }
    });
  }

  protected download(): void {
    const res = this.result();
    if (!res) {
      return;
    }
    const file = kubeconfigFileName(this.data.clusterName, this.settings.kubeconfigFileSuffix);
    downloadText(file, res.kubeconfig);
    this.toast.success(this.T.heruntergeladen(file));
  }

  protected copied(): void {
    this.toast.success(this.T.kopiert);
  }

  protected copyFailed(): void {
    this.toast.error(this.T.kopierenFehler);
  }

  protected close(): void {
    this.ref.close(this.result() !== undefined);
  }
}
