import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import { ChangeDetectionStrategy, Component, inject, signal } from '@angular/core';
import { FormField, form, schema, submit, validate } from '@angular/forms/signals';
import { ZAlert, ZButton, ZDialogActions, ZDialogLayout, ZField, ZInput } from 'zenit-ui';
import { CephOsdOp } from '../../../gen/zenitdeck/api/v1/clusterplugins_pb';
import { fieldError } from '../../shared/forms';
import { StepUp, StepUpCanceledError } from '../../shared/step-up/step-up';
import { ClusterPluginsApi, type PluginActionResult } from './cluster-plugins-api';
import { actionError, type ActionErrorView } from './plugin-model';
import { TEXTE } from '../../i18n/texte';

/** What the OSD dialog acts on. */
export interface OsdActionData {
  readonly clusterId: string;
  readonly osdId: number;
  /** "osd.<id>"; the confirmation name of a purge. */
  readonly osdName: string;
  readonly op: CephOsdOp;
  /** The OSD is out (required for a purge). */
  readonly isOut: boolean;
}

/** Form model; the name is only validated for a purge. */
export interface OsdActionModel {
  confirmName: string;
}

/**
 * Confirms a Ceph OSD operation and runs it (CephOsdAction). Out and in are
 * a plain confirmation (role operator); purge (role admin) needs the typed
 * OSD name and a fresh second factor, which {@link StepUp} asks for when the
 * panel demands it (SECURITY.md 4.6), like every other dangerous action.
 * The panel checks role, name, fresh second factor and safe-to-destroy
 * again. Closes with the {@link PluginActionResult}.
 */
@Component({
  selector: 'app-osd-action-dialog',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [FormField, ZAlert, ZButton, ZDialogActions, ZDialogLayout, ZField, ZInput],
  template: `
    <z-dialog [title]="view.titel(data.osdName)">
      <form id="osd-action-form" class="z-stack" novalidate (submit)="run($event)">
        @if (error(); as e) {
          <z-alert status="danger" icon="error" [title]="C.fehlerTitel" data-testid="osd-action-error">
            {{ e.message }}
            @if (e.detail) {
              <div class="mono-sm">{{ e.detail }}</div>
            }
          </z-alert>
        }
        <p class="body-sm">{{ view.text }}</p>
        @if (purge) {
          @if (!data.isOut) {
            <z-alert status="warning" icon="warning" data-testid="osd-not-out">{{ P.nichtOut }}</z-alert>
          }
          <z-field
            [label]="P.name"
            for="osd-purge-name"
            [hint]="P.nameHinweis(data.osdName)"
            [error]="fieldError(osdForm.confirmName())"
          >
            <input
              zInput
              mono
              id="osd-purge-name"
              autocomplete="off"
              spellcheck="false"
              [placeholder]="data.osdName"
              [formField]="osdForm.confirmName"
            />
          </z-field>
        }
      </form>
      <ng-container zDialogActions>
        <button zBtn="ghost" type="button" (click)="ref.close()">{{ T.abbrechen }}</button>
        <button
          [zBtn]="purge || data.op === Op.OUT ? 'danger' : 'primary'"
          type="submit"
          form="osd-action-form"
          data-testid="osd-action-confirm"
          [disabled]="purge && !data.isOut"
          [loading]="busy()"
        >
          {{ view.bestaetigen }}
        </button>
      </ng-container>
    </z-dialog>
  `,
})
export class OsdActionDialog {
  protected readonly ref = inject<DialogRef<PluginActionResult>>(DialogRef);
  protected readonly data = inject<OsdActionData>(DIALOG_DATA);
  private readonly api = inject(ClusterPluginsApi);
  private readonly stepUp = inject(StepUp);

  protected readonly T = TEXTE.clusterPlugins;
  protected readonly C = TEXTE.clusterPlugins.ceph;
  protected readonly P = TEXTE.clusterPlugins.ceph.purgeDialog;
  protected readonly Op = CephOsdOp;
  protected readonly fieldError = fieldError;
  protected readonly purge = this.data.op === CephOsdOp.PURGE;
  protected readonly view =
    this.data.op === CephOsdOp.PURGE
      ? this.C.purgeDialog
      : this.data.op === CephOsdOp.IN
        ? this.C.inDialog
        : this.C.outDialog;

  protected readonly busy = signal(false);
  protected readonly error = signal<ActionErrorView | undefined>(undefined);

  protected readonly model = signal<OsdActionModel>({ confirmName: '' });
  protected readonly osdForm = form(
    this.model,
    schema<OsdActionModel>((p) => {
      if (!this.purge) {
        return;
      }
      validate(p.confirmName, ({ value }) => {
        const v = value().trim();
        if (v === '') {
          return { kind: 'required', message: this.P.nameFehlt };
        }
        return v === this.data.osdName ? undefined : { kind: 'confirmName', message: this.P.nameFalsch };
      });
    }),
  );

  protected run(event: Event): void {
    event.preventDefault();
    if (this.busy()) {
      return;
    }
    if (this.purge && !this.data.isOut) {
      return;
    }
    void submit(this.osdForm, async () => {
      if (this.busy()) {
        return;
      }
      this.busy.set(true);
      this.error.set(undefined);
      try {
        const confirm = this.purge ? this.model().confirmName.trim() : '';
        const res = await this.stepUp.run(() =>
          this.api.cephOsd(this.data.clusterId, this.data.osdId, this.data.op, confirm),
        );
        this.ref.close(res);
      } catch (err) {
        if (!(err instanceof StepUpCanceledError)) {
          this.error.set(actionError(err));
        }
      } finally {
        this.busy.set(false);
      }
    });
  }
}
