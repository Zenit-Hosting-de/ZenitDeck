import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import { ChangeDetectionStrategy, Component, computed, inject, signal } from '@angular/core';
import { FormField, form, submit, validate } from '@angular/forms/signals';
import {
  ZAlert,
  ZButton,
  ZDialogActions,
  ZDialogLayout,
  ZField,
  ZInput,
  ZSegment,
  ZSelect,
  type ZSegmentOption,
} from 'zenit-ui';
import type { SSHKey } from '../../../gen/zenitdeck/api/v1/accounts_pb';
import { fieldError } from '../../shared/forms';
import type { AssignParams } from './ssh-keys-api';
import { SSH_KEYS_SETTINGS } from './ssh-keys-settings';
import { TEXTE } from '../../i18n/texte';

/** A selectable server or cluster. */
export interface TargetOption {
  readonly id: string;
  readonly name: string;
}

/** What the assign dialog needs. */
export interface AssignDialogData {
  /** Keys that can be assigned (not expired). */
  readonly keys: readonly SSHKey[];
  /** Preselected key. */
  readonly keyId?: string;
  /** Servers and clusters; `undefined` if they could not be loaded. */
  readonly servers: readonly TargetOption[] | undefined;
  readonly clusters: readonly TargetOption[] | undefined;
}

/** Form model of the dialog. */
export interface AssignModel {
  keyId: string;
  targetKind: 'server' | 'cluster';
  serverId: string;
  clusterId: string;
  unixUser: string;
}

/** Converts the form model into the request parameters. */
export function toAssignParams(model: AssignModel): AssignParams {
  return {
    keyId: model.keyId,
    target:
      model.targetKind === 'server'
        ? { kind: 'server', id: model.serverId }
        : { kind: 'cluster', id: model.clusterId },
    unixUser: model.unixUser.trim(),
  };
}

/**
 * Dialog "Schlüssel zuweisen": key, target kind (server or logical
 * cluster), the target and the unix user. Closes with {@link AssignParams}.
 */
@Component({
  selector: 'app-assign-dialog',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [
    FormField,
    ZAlert,
    ZButton,
    ZDialogActions,
    ZDialogLayout,
    ZField,
    ZInput,
    ZSegment,
    ZSelect,
  ],
  template: `
    <z-dialog [title]="D.titel">
      <form id="assign-form" class="z-stack" novalidate (submit)="confirm($event)">
        <z-field [label]="D.schluessel" for="assign-key" [error]="fieldError(assignForm.keyId())">
          <z-select>
            <select
              id="assign-key"
              [formField]="assignForm.keyId"
              [attr.aria-invalid]="invalid(assignForm.keyId())"
            >
              <option value="">{{ D.schluesselWaehlen }}</option>
              @for (key of data.keys; track key.id) {
                <option [value]="key.id">{{ key.name }} · {{ key.fingerprint }}</option>
              }
            </select>
          </z-select>
        </z-field>
        <z-segment
          [options]="kindOptions"
          [formField]="assignForm.targetKind"
          [ariaLabel]="D.zielArt"
        />
        @if (targetsMissing()) {
          <z-alert status="danger" icon="error">{{ D.zieleFehler }}</z-alert>
        } @else if (model().targetKind === 'server') {
          <z-field
            [label]="D.server"
            for="assign-server"
            [error]="fieldError(assignForm.serverId())"
          >
            <z-select>
              <select
                id="assign-server"
                [formField]="assignForm.serverId"
                [attr.aria-invalid]="invalid(assignForm.serverId())"
              >
                <option value="">{{ D.serverWaehlen }}</option>
                @for (server of data.servers; track server.id) {
                  <option [value]="server.id">{{ server.name }}</option>
                }
              </select>
            </z-select>
          </z-field>
          @if (data.servers?.length === 0) {
            <p class="body-sm z-muted">{{ D.keineServer }}</p>
          }
        } @else {
          <z-field
            [label]="D.cluster"
            for="assign-cluster"
            [hint]="D.clusterHinweis"
            [error]="fieldError(assignForm.clusterId())"
          >
            <z-select>
              <select
                id="assign-cluster"
                [formField]="assignForm.clusterId"
                [attr.aria-invalid]="invalid(assignForm.clusterId())"
              >
                <option value="">{{ D.clusterWaehlen }}</option>
                @for (cluster of data.clusters; track cluster.id) {
                  <option [value]="cluster.id">{{ cluster.name }}</option>
                }
              </select>
            </z-select>
          </z-field>
          @if (data.clusters?.length === 0) {
            <p class="body-sm z-muted">{{ D.keineCluster }}</p>
          }
        }
        <z-field
          [label]="D.benutzer"
          for="assign-user"
          [hint]="D.benutzerHinweis"
          [error]="fieldError(assignForm.unixUser())"
        >
          <input
            zInput
            mono
            id="assign-user"
            autocomplete="off"
            spellcheck="false"
            placeholder="deploy"
            [formField]="assignForm.unixUser"
          />
        </z-field>
      </form>
      <ng-container zDialogActions>
        <button zBtn="ghost" type="button" (click)="ref.close()">{{ D.abbrechen }}</button>
        <button zBtn="primary" type="submit" form="assign-form" [disabled]="targetsMissing()">
          {{ D.zuweisen }}
        </button>
      </ng-container>
    </z-dialog>
  `,
})
export class AssignDialog {
  protected readonly ref = inject<DialogRef<AssignParams>>(DialogRef);
  protected readonly data = inject<AssignDialogData>(DIALOG_DATA);
  private readonly settings = inject(SSH_KEYS_SETTINGS);

  protected readonly D = TEXTE.sshKeys.zuweisenDialog;
  protected readonly fieldError = fieldError;
  protected readonly kindOptions: ZSegmentOption[] = [
    { value: 'server', label: this.D.server },
    { value: 'cluster', label: this.D.cluster },
  ];
  private readonly userPattern = new RegExp(this.settings.unixUserPattern);

  protected readonly model = signal<AssignModel>({
    keyId: this.data.keyId ?? '',
    targetKind: 'server',
    serverId: '',
    clusterId: '',
    unixUser: '',
  });

  protected readonly assignForm = form(this.model, (p) => {
    const V = TEXTE.sshKeys.validierung;
    validate(p.keyId, ({ value }) =>
      value() ? undefined : { kind: 'required', message: V.schluesselWaehlen },
    );
    validate(p.serverId, ({ value, valueOf }) =>
      valueOf(p.targetKind) !== 'server' || value()
        ? undefined
        : { kind: 'required', message: V.zielFehlt },
    );
    validate(p.clusterId, ({ value, valueOf }) =>
      valueOf(p.targetKind) !== 'cluster' || value()
        ? undefined
        : { kind: 'required', message: V.zielFehlt },
    );
    validate(p.unixUser, ({ value }) => {
      const user = value().trim();
      if (!user) {
        return { kind: 'required', message: V.benutzerFehlt };
      }
      return this.userPattern.test(user)
        ? undefined
        : { kind: 'pattern', message: V.benutzerFormat };
    });
  });

  /** The list for the chosen target kind could not be loaded. */
  protected readonly targetsMissing = computed(() =>
    this.model().targetKind === 'server'
      ? this.data.servers === undefined
      : this.data.clusters === undefined,
  );

  protected invalid(state: { touched(): boolean; invalid(): boolean }): 'true' | null {
    return state.touched() && state.invalid() ? 'true' : null;
  }

  protected confirm(event: Event): void {
    event.preventDefault();
    void submit(this.assignForm, async () => {
      this.ref.close(toAssignParams(this.model()));
    });
  }
}
