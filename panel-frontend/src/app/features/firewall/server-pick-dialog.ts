import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import { ChangeDetectionStrategy, Component, computed, inject, resource, signal } from '@angular/core';
import { FormField, form, required, submit } from '@angular/forms/signals';
import { ZAlert, ZButton, ZDialogActions, ZDialogLayout, ZField, ZSelect } from 'zenit-ui';
import type { Server } from '../../../gen/zenitdeck/api/v1/server_pb';
import { ServerStatus } from '../../../gen/zenitdeck/api/v1/server_pb';
import { ServerApi } from '../../core/api/server-api';
import { errorMessage } from '../../core/api/errors';
import { fieldError } from '../../shared/forms';
import { TEXTE } from '../../i18n/texte';

/** Data of the server pick dialog. */
export interface ServerPickDialogData {
  /** Name of the template to apply, for the title. */
  readonly templateName: string;
}

/**
 * Picks the server a template is applied to. Closes with the chosen
 * {@link Server}; planning and applying follow on the templates page.
 */
@Component({
  selector: 'app-firewall-server-pick-dialog',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [FormField, ZAlert, ZButton, ZDialogActions, ZDialogLayout, ZField, ZSelect],
  template: `
    <z-dialog [title]="title">
      <form id="fw-server-form" class="z-stack" novalidate (submit)="pick($event)">
        @if (loadError(); as e) {
          <z-alert status="danger" icon="error">{{ e }}</z-alert>
        } @else if (servers.hasValue() && options().length === 0) {
          <p class="body-sm">{{ T.keineServer }}</p>
        }
        <z-field
          [label]="T.server"
          for="fw-server"
          [hint]="T.serverHinweis"
          [error]="fieldError(pickForm.serverId())"
        >
          <z-select>
            <select id="fw-server" [formField]="pickForm.serverId">
              <option value="">–</option>
              @for (o of options(); track o.value) {
                <option [value]="o.value">{{ o.label }}</option>
              }
            </select>
          </z-select>
        </z-field>
      </form>
      <ng-container zDialogActions>
        <button zBtn="ghost" type="button" (click)="ref.close()">{{ T.abbrechen }}</button>
        <button zBtn="primary" type="submit" form="fw-server-form" data-testid="server-pick">
          {{ T.weiter }}
        </button>
      </ng-container>
    </z-dialog>
  `,
})
export class ServerPickDialog {
  protected readonly ref = inject<DialogRef<Server>>(DialogRef);
  protected readonly data = inject<ServerPickDialogData>(DIALOG_DATA);
  private readonly api = inject(ServerApi);

  protected readonly T = TEXTE.firewall.serverDialog;
  protected readonly fieldError = fieldError;
  protected readonly title = TEXTE.firewall.serverDialog.titel(this.data.templateName);

  protected readonly servers = resource({
    loader: ({ abortSignal }) => this.api.listServers({}, abortSignal),
  });

  protected readonly loadError = computed(() => {
    const err = this.servers.error();
    return err ? errorMessage(err) : '';
  });

  protected readonly options = computed(() =>
    this.servers.hasValue()
      ? [...this.servers.value()]
          .sort((a, b) => a.name.localeCompare(b.name))
          .map((s) => ({
            value: s.id,
            label:
              s.status === ServerStatus.ONLINE
                ? s.name
                : `${s.name} (${TEXTE.firewall.serverDialog.offline})`,
          }))
      : [],
  );

  protected readonly model = signal({ serverId: '' });
  protected readonly pickForm = form(this.model, (p) => {
    required(p.serverId, { message: TEXTE.firewall.serverDialog.serverFehlt });
  });

  protected pick(event: Event): void {
    event.preventDefault();
    void submit(this.pickForm, async () => {
      const server = this.servers.hasValue()
        ? this.servers.value().find((s) => s.id === this.model().serverId)
        : undefined;
      if (server) {
        this.ref.close(server);
      }
    });
  }
}
