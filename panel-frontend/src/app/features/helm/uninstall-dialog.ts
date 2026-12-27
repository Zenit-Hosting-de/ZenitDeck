import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import { ChangeDetectionStrategy, Component, computed, inject, signal } from '@angular/core';
import {
  ZAlert,
  ZButton,
  ZCheckbox,
  ZDialogActions,
  ZDialogLayout,
  ZField,
  ZInput,
} from 'zenit-ui';
import { StepUp, StepUpCanceledError } from '../../shared/step-up/step-up';
import { HelmApi, type ReleaseRef } from './helm-api';
import { helmError, type HelmErrorView } from './helm-errors';
import { HELM_SETTINGS } from './helm-settings';
import { parseTimeout } from './helm-view';
import { TEXTE } from '../../i18n/texte';

/** Result of the dialog: the job id once the uninstall started, else undefined. */
export type UninstallDialogResult = string | undefined;

/**
 * Dialog "<name> deinstallieren?": keep history, hook timeout and the typed
 * release name (checked again by the panel). Starts the "helm.uninstall"
 * job (fresh second factor via StepUp if asked) and closes with its id.
 */
@Component({
  selector: 'app-helm-uninstall-dialog',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [ZAlert, ZButton, ZCheckbox, ZDialogActions, ZDialogLayout, ZField, ZInput],
  template: `
    <z-dialog [title]="T.titel(data.name)">
      <form id="helm-uninstall-form" class="z-stack" novalidate (submit)="start($event)">
        @if (error(); as e) {
          <z-alert status="danger" icon="error" [title]="T.fehler">
            {{ e.message }}
            @if (e.detail) {
              <span class="mono-sm">{{ e.detail }}</span>
            }
          </z-alert>
        }
        <p class="body-sm">{{ T.text }}</p>
        <z-checkbox [(checked)]="keepHistory" ariaDescribedby="helm-uninstall-keep-hint">{{
          T.behalten
        }}</z-checkbox>
        <span id="helm-uninstall-keep-hint" class="caption z-subtle">{{ T.behaltenHinweis }}</span>
        <z-field
          [label]="TI.zeitlimit"
          for="helm-uninstall-timeout"
          [hint]="TI.zeitlimitHinweis(max)"
          [error]="timeoutInvalid() ? TI.zeitlimitUngueltig(max) : ''"
        >
          <input
            zInput
            mono
            id="helm-uninstall-timeout"
            inputmode="numeric"
            autocomplete="off"
            [value]="timeout()"
            (input)="timeout.set($any($event.target).value)"
          />
        </z-field>
        <z-field
          [label]="T.bestaetigung"
          for="helm-uninstall-confirm"
          [hint]="T.bestaetigungHinweis(data.name)"
          [error]="confirm() && !nameMatches() ? T.bestaetigungFalsch : ''"
        >
          <input
            zInput
            mono
            id="helm-uninstall-confirm"
            autocomplete="off"
            spellcheck="false"
            [placeholder]="data.name"
            [value]="confirm()"
            (input)="confirm.set($any($event.target).value)"
          />
        </z-field>
      </form>
      <ng-container zDialogActions>
        <button zBtn="ghost" type="button" (click)="ref.close()">{{ TH.abbrechen }}</button>
        <button
          zBtn="danger"
          type="submit"
          form="helm-uninstall-form"
          [disabled]="!nameMatches() || timeoutInvalid()"
          [loading]="busy()"
        >
          {{ T.bestaetigen }}
        </button>
      </ng-container>
    </z-dialog>
  `,
})
export class UninstallDialog {
  protected readonly data = inject<ReleaseRef>(DIALOG_DATA);
  protected readonly ref = inject<DialogRef<UninstallDialogResult>>(DialogRef);
  private readonly api = inject(HelmApi);
  private readonly stepUp = inject(StepUp);
  private readonly settings = inject(HELM_SETTINGS);

  protected readonly T = TEXTE.helm.uninstall;
  protected readonly TI = TEXTE.helm.installation;
  protected readonly TH = TEXTE.helm;
  protected readonly max = this.settings.apply.timeoutMaxSeconds;

  protected readonly keepHistory = signal(this.settings.uninstall.defaultKeepHistory);
  protected readonly timeout = signal('');
  protected readonly confirm = signal('');
  protected readonly busy = signal(false);
  protected readonly error = signal<HelmErrorView | undefined>(undefined);
  protected readonly nameMatches = computed(() => this.confirm() === this.data.name);
  protected readonly timeoutInvalid = computed(() =>
    Number.isNaN(parseTimeout(this.timeout(), this.max)),
  );

  async start(event: Event): Promise<void> {
    event.preventDefault();
    if (!this.nameMatches() || this.timeoutInvalid()) {
      return;
    }
    this.busy.set(true);
    this.error.set(undefined);
    try {
      const id = await this.stepUp.run(() =>
        this.api.uninstall(
          this.data,
          this.confirm(),
          this.keepHistory(),
          parseTimeout(this.timeout(), this.max),
        ),
      );
      this.ref.close(id);
    } catch (err) {
      if (!(err instanceof StepUpCanceledError)) {
        this.error.set(helmError(err));
      }
    } finally {
      this.busy.set(false);
    }
  }
}
