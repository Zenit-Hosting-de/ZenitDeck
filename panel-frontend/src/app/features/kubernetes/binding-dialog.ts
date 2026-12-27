import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import { ChangeDetectionStrategy, Component, inject, signal } from '@angular/core';
import { FormField, form, pattern, required, submit, validate } from '@angular/forms/signals';
import {
  ZAlert,
  ZButton,
  ZDialogActions,
  ZDialogLayout,
  ZField,
  ZInput,
  ZOptionGroup,
  ZSelect,
  ZToast,
  type ZOption,
} from 'zenit-ui';
import { fieldError } from '../../shared/forms';
import { StepUp, StepUpCanceledError } from '../../shared/step-up/step-up';
import { apiErrorText } from '../rollouts/api-errors';
import { KubernetesApi } from './kubernetes-api';
import { KUBERNETES_SETTINGS } from './kubernetes-settings';
import { TEXTE } from '../../i18n/texte';

/** Input of {@link BindingDialog}. */
export interface BindingDialogData {
  readonly clusterId: string;
}

/** Form model of the dialog. */
export interface BindingModel {
  /** "role" or "user". */
  subjectKind: string;
  role: string;
  username: string;
  namespace: string;
  clusterRole: string;
}

/**
 * Dialog "Bindung hinzufügen": a ZenitDeck role or a single user, optional
 * namespace (empty: cluster wide) and the ClusterRole. Every value is checked
 * against the patterns of the settings before SetRoleBinding; the panel
 * validates again. A failed reconcile in the cluster is reported as a
 * warning (the binding is stored). Closes with `true` once created.
 */
@Component({
  selector: 'app-k8s-binding-dialog',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [
    FormField,
    ZAlert,
    ZButton,
    ZDialogActions,
    ZDialogLayout,
    ZField,
    ZInput,
    ZOptionGroup,
    ZSelect,
  ],
  template: `
    <z-dialog [title]="T.titel">
      <form id="k8s-binding-form" class="z-stack" novalidate (submit)="save($event)">
        @if (error()) {
          <z-alert status="danger" icon="error" [title]="T.fehler">{{ error() }}</z-alert>
        }
        <z-option-group
          [legend]="T.art"
          [options]="kindOptions"
          [formField]="bindingForm.subjectKind"
        />
        @if (model().subjectKind === 'role') {
          <z-field [label]="T.rolle" for="k8s-binding-role">
            <z-select>
              <select id="k8s-binding-role" [formField]="bindingForm.role">
                @for (role of roles; track role.value) {
                  <option [value]="role.value">{{ role.label }}</option>
                }
              </select>
            </z-select>
          </z-field>
        } @else {
          <z-field
            [label]="T.benutzer"
            for="k8s-binding-user"
            [hint]="T.benutzerHinweis"
            [error]="fieldError(bindingForm.username())"
          >
            <input
              zInput
              mono
              id="k8s-binding-user"
              autocomplete="off"
              spellcheck="false"
              [formField]="bindingForm.username"
            />
          </z-field>
        }
        <z-field
          [label]="T.namespace"
          for="k8s-binding-namespace"
          [hint]="T.namespaceHinweis"
          [error]="fieldError(bindingForm.namespace())"
        >
          <input
            zInput
            mono
            id="k8s-binding-namespace"
            autocomplete="off"
            spellcheck="false"
            [formField]="bindingForm.namespace"
          />
        </z-field>
        <z-field
          [label]="T.clusterRole"
          for="k8s-binding-clusterrole"
          [hint]="T.clusterRoleHinweis"
          [error]="fieldError(bindingForm.clusterRole())"
        >
          <input
            zInput
            mono
            id="k8s-binding-clusterrole"
            autocomplete="off"
            spellcheck="false"
            [formField]="bindingForm.clusterRole"
          />
        </z-field>
      </form>
      <ng-container zDialogActions>
        <button zBtn="ghost" type="button" (click)="cancel()">{{ T.abbrechen }}</button>
        <button zBtn="primary" type="submit" form="k8s-binding-form" [loading]="busy()">
          {{ T.speichern }}
        </button>
      </ng-container>
    </z-dialog>
  `,
})
export class BindingDialog {
  private readonly data = inject<BindingDialogData>(DIALOG_DATA);
  private readonly ref = inject<DialogRef<boolean>>(DialogRef);
  private readonly api = inject(KubernetesApi);
  private readonly stepUp = inject(StepUp);
  private readonly toast = inject(ZToast);
  private readonly settings = inject(KUBERNETES_SETTINGS);

  protected readonly T = TEXTE.kubernetes.rbac.dialog;
  protected readonly fieldError = fieldError;
  protected readonly kindOptions: ZOption[] = [
    { value: 'role', title: this.T.artRolle, description: this.T.artRolleText },
    { value: 'user', title: this.T.artBenutzer, description: this.T.artBenutzerText },
  ];
  protected readonly roles = this.settings.roles.map((value) => ({
    value,
    label: TEXTE.kubernetes.rbac.rollen[value] ?? value,
  }));

  protected readonly model = signal<BindingModel>({
    subjectKind: 'role',
    role: this.settings.roles[0] ?? '',
    username: '',
    namespace: '',
    clusterRole: '',
  });

  protected readonly bindingForm = form(this.model, (p) => {
    const usernameRe = new RegExp(this.settings.usernamePattern);
    validate(p.username, ({ value, valueOf }) => {
      if (valueOf(p.subjectKind) !== 'user') {
        return undefined;
      }
      const v = value().trim();
      if (!v) {
        return { kind: 'required', message: this.T.benutzerFehlt };
      }
      return usernameRe.test(v) ? undefined : { kind: 'pattern', message: this.T.benutzerFormat };
    });
    pattern(p.namespace, new RegExp(`^$|${this.settings.namespacePattern}`), {
      message: this.T.namespaceFormat,
    });
    required(p.clusterRole, { message: this.T.clusterRoleFehlt });
    pattern(p.clusterRole, new RegExp(this.settings.clusterRolePattern), {
      message: this.T.clusterRoleFormat,
    });
  });

  protected readonly busy = signal(false);
  protected readonly error = signal('');

  protected save(event: Event): void {
    event.preventDefault();
    void submit(this.bindingForm, async () => {
      this.busy.set(true);
      this.error.set('');
      const m = this.model();
      const subjectKind = m.subjectKind === 'user' ? 'user' : 'role';
      try {
        const res = await this.stepUp.run(() =>
          this.api.setRoleBinding({
            clusterId: this.data.clusterId,
            namespace: m.namespace.trim(),
            subjectKind,
            subject: subjectKind === 'user' ? m.username.trim() : m.role,
            clusterRole: m.clusterRole.trim(),
          }),
        );
        if (res.reconcileError) {
          this.toast.warning(TEXTE.kubernetes.rbac.abgleichFehler(res.reconcileError));
        } else {
          this.toast.success(this.T.angelegt);
        }
        this.ref.close(true);
      } catch (err) {
        if (!(err instanceof StepUpCanceledError)) {
          this.error.set(apiErrorText(err));
        }
      } finally {
        this.busy.set(false);
      }
    });
  }

  protected cancel(): void {
    this.ref.close(false);
  }
}
