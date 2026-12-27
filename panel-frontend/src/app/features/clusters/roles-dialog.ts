import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import { ChangeDetectionStrategy, Component, inject, signal } from '@angular/core';
import { FormField, form, submit, validate } from '@angular/forms/signals';
import { ZAlert, ZButton, ZDialogActions, ZDialogLayout, ZField, ZInput } from 'zenit-ui';
import type { ClusterMember } from '../../../gen/zenitdeck/api/v1/clusters_pb';
import { fieldError } from '../../shared/forms';
import { apiError, type ApiErrorView } from '../rollouts/api-errors';
import { ClustersApi } from './clusters-api';
import { CLUSTERS_SETTINGS } from './clusters-settings';
import { rolesError } from './config-kinds';
import { parseRoles } from './validation';
import { TEXTE } from '../../i18n/texte';

/** The member whose roles are edited. */
export interface RolesDialogData {
  readonly clusterId: string;
  readonly serverId: string;
  readonly serverName: string;
  readonly roles: readonly string[];
}

/**
 * Edits the free-form roles of one member ("web, db-primary"). Sends
 * UpdateMemberRoles itself and closes with the updated member.
 */
@Component({
  selector: 'app-roles-dialog',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [FormField, ZAlert, ZButton, ZDialogActions, ZDialogLayout, ZField, ZInput],
  template: `
    <z-dialog [title]="T.titel(data.serverName)">
      <form id="roles-form" class="z-stack" novalidate (submit)="save($event)">
        @if (error(); as e) {
          <z-alert status="danger" icon="error" [title]="fehlerTitel">{{ e.message }}</z-alert>
        }
        <z-field
          [label]="T.rollen"
          for="member-roles"
          [hint]="T.hinweis(max)"
          [error]="fieldError(rolesForm.roles())"
        >
          <input
            zInput
            mono
            id="member-roles"
            autocomplete="off"
            spellcheck="false"
            placeholder="web, db-primary"
            [formField]="rolesForm.roles"
          />
        </z-field>
      </form>
      <ng-container zDialogActions>
        <button zBtn="ghost" type="button" (click)="ref.close()">{{ T.abbrechen }}</button>
        <button zBtn="primary" type="submit" form="roles-form" [loading]="saving()">
          {{ T.speichern }}
        </button>
      </ng-container>
    </z-dialog>
  `,
})
export class RolesDialog {
  protected readonly ref = inject<DialogRef<ClusterMember | true>>(DialogRef);
  protected readonly data = inject<RolesDialogData>(DIALOG_DATA);
  private readonly api = inject(ClustersApi);
  protected readonly max = inject(CLUSTERS_SETTINGS).limits.rolesPerMember;

  protected readonly T = TEXTE.cluster.rollenDialog;
  protected readonly fehlerTitel = TEXTE.cluster.mitglieder.fehlerTitel;
  protected readonly fieldError = fieldError;
  protected readonly saving = signal(false);
  protected readonly error = signal<ApiErrorView | undefined>(undefined);

  protected readonly model = signal({ roles: this.data.roles.join(', ') });
  protected readonly rolesForm = form(this.model, (p) => {
    validate(p.roles, ({ value }) => {
      const message = rolesError(value(), this.max);
      return message ? { kind: 'roles', message } : undefined;
    });
  });

  protected save(event: Event): void {
    event.preventDefault();
    void submit(this.rolesForm, async () => {
      const parsed = parseRoles(this.model().roles, this.max);
      if (!parsed.ok) {
        return;
      }
      this.saving.set(true);
      this.error.set(undefined);
      try {
        const member = await this.api.updateMemberRoles(
          this.data.clusterId,
          this.data.serverId,
          parsed.roles,
        );
        this.ref.close(member ?? true);
      } catch (err) {
        this.error.set(apiError(err));
      } finally {
        this.saving.set(false);
      }
    });
  }
}
