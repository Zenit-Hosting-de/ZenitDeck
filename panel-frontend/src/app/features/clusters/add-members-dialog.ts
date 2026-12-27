import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import { ChangeDetectionStrategy, Component, computed, inject, linkedSignal, resource, signal } from '@angular/core';
import { FormField, debounce, form, submit, validate } from '@angular/forms/signals';
import {
  ZAlert,
  ZBadge,
  ZButton,
  ZCheckbox,
  ZDialogActions,
  ZDialogLayout,
  ZField,
  ZInput,
  ZInputGroup,
  ZSkeleton,
} from 'zenit-ui';
import type { Labels } from '../../core/api/server-api';
import { ServerApi } from '../../core/api/server-api';
import { statusView } from '../../core/server-status';
import { fieldError } from '../../shared/forms';
import { formatLabel, parseLabelFilter, sameLabels } from '../../shared/label-editor/labels';
import { apiError, type ApiErrorView } from '../rollouts/api-errors';
import { ClustersApi } from './clusters-api';
import { CLUSTERS_SETTINGS } from './clusters-settings';
import { rolesError } from './config-kinds';
import { parseRoles } from './validation';
import { TEXTE } from '../../i18n/texte';

/** The cluster that receives the members. */
export interface AddMembersDialogData {
  readonly clusterId: string;
  /** Ids of the current members; they are not offered again. */
  readonly memberIds: readonly string[];
}

/**
 * Server picker "Server hinzufügen": a label filter (sent to the panel),
 * the matching servers that are not yet members with checkboxes, and the
 * roles the new members get. Sends AddMembers and closes with the number of
 * added servers.
 */
@Component({
  selector: 'app-add-members-dialog',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [
    FormField,
    ZAlert,
    ZBadge,
    ZButton,
    ZCheckbox,
    ZDialogActions,
    ZDialogLayout,
    ZField,
    ZInput,
    ZInputGroup,
    ZSkeleton,
  ],
  template: `
    <z-dialog [title]="T.titel">
      <form id="add-members-form" class="z-stack" novalidate (submit)="save($event)">
        @if (error(); as e) {
          <z-alert status="danger" icon="error" [title]="fehlerTitel">{{ e.message }}</z-alert>
        }
        <z-field
          [label]="T.filter"
          for="add-members-filter"
          [hint]="T.filterHinweis"
          [error]="fieldError(filterForm.filter())"
        >
          <z-input-group icon="filter_list">
            <input
              zInput
              mono
              id="add-members-filter"
              type="search"
              autocomplete="off"
              spellcheck="false"
              placeholder="env=prod"
              [formField]="filterForm.filter"
            />
          </z-input-group>
        </z-field>

        <fieldset class="picker">
          <legend class="title-sm">{{ T.auswahl }}</legend>
          @if (servers.isLoading() && !servers.hasValue()) {
            <div class="z-stack" [attr.aria-label]="T.laedt" aria-busy="true">
              <z-skeleton width="60%" />
              <z-skeleton width="40%" />
            </div>
          } @else if (servers.error()) {
            <p class="z-field__error" role="alert">{{ T.ladeFehler }}</p>
          } @else if (candidates().length === 0) {
            <p class="body-sm z-muted" data-testid="no-candidates">
              {{ matching() > 0 ? T.alleMitglied : T.keineServer }}
            </p>
          } @else {
            <z-checkbox
              [checked]="allSelected().checked"
              [indeterminate]="allSelected().indeterminate"
              (checkedChange)="toggleAll($event)"
            >
              {{ T.alleAuswaehlen }}
            </z-checkbox>
            @for (server of candidates(); track server.id) {
              <div class="z-cluster" data-testid="candidate">
                <z-checkbox
                  [checked]="selected().has(server.id)"
                  (checkedChange)="toggle(server.id, $event)"
                >
                  {{ server.name }}
                </z-checkbox>
                <z-badge [status]="server.status.badge" dot>{{ server.status.text }}</z-badge>
                <span class="caption z-subtle mono-sm">{{ server.labels }}</span>
              </div>
            }
          }
          <span class="caption" role="status">{{ T.ausgewaehlt(selected().size) }}</span>
          @if (selectionError()) {
            <span class="z-field__error" role="alert">{{ T.keineAuswahl }}</span>
          }
        </fieldset>

        <z-field
          [label]="T.rollen"
          for="add-members-roles"
          [hint]="rollenHinweis"
          [error]="fieldError(rolesForm.roles())"
        >
          <input
            zInput
            mono
            id="add-members-roles"
            autocomplete="off"
            spellcheck="false"
            placeholder="web"
            [formField]="rolesForm.roles"
          />
        </z-field>
      </form>
      <ng-container zDialogActions>
        <button zBtn="ghost" type="button" (click)="ref.close()">{{ T.abbrechen }}</button>
        <button zBtn="primary" type="submit" form="add-members-form" [loading]="saving()">
          {{ T.hinzufuegen(selected().size) }}
        </button>
      </ng-container>
    </z-dialog>
  `,
  styles: `
    .picker {
      border: 0;
      margin: 0;
      padding: 0;
      min-inline-size: 0;
      display: grid;
      gap: var(--space-2);
    }
  `,
})
export class AddMembersDialog {
  protected readonly ref = inject<DialogRef<number>>(DialogRef);
  protected readonly data = inject<AddMembersDialogData>(DIALOG_DATA);
  private readonly serverApi = inject(ServerApi);
  private readonly api = inject(ClustersApi);
  private readonly max = inject(CLUSTERS_SETTINGS).limits.rolesPerMember;

  protected readonly T = TEXTE.cluster.hinzufuegenDialog;
  protected readonly fehlerTitel = TEXTE.cluster.mitglieder.fehlerTitel;
  protected readonly rollenHinweis = TEXTE.cluster.rollenDialog.hinweis(this.max);
  protected readonly fieldError = fieldError;
  protected readonly saving = signal(false);
  protected readonly error = signal<ApiErrorView | undefined>(undefined);
  protected readonly selected = signal<ReadonlySet<string>>(new Set());
  protected readonly selectionError = signal(false);

  protected readonly filterModel = signal({ filter: '' });
  protected readonly filterForm = form(this.filterModel, (p) => {
    debounce(p.filter, 300);
    validate(p.filter, ({ value }) => {
      const r = parseLabelFilter(value());
      return r.ok ? undefined : { kind: 'labelFilter', message: this.T.filterUngueltig(r.invalidEntry) };
    });
  });

  /** The selector sent to the panel; an invalid filter keeps the last valid one. */
  private readonly selector = linkedSignal<ReturnType<typeof parseLabelFilter>, Labels>({
    source: () => parseLabelFilter(this.filterModel().filter),
    computation: (r, previous) => (r.ok ? r.labels : (previous?.value ?? {})),
    equal: sameLabels,
  });

  protected readonly servers = resource({
    params: () => ({ labels: this.selector() }),
    loader: ({ params, abortSignal }) => this.serverApi.listServers(params.labels, abortSignal),
  });

  protected readonly matching = computed(() =>
    this.servers.hasValue() ? this.servers.value().length : 0,
  );

  protected readonly candidates = computed(() => {
    if (!this.servers.hasValue()) {
      return [];
    }
    const members = new Set(this.data.memberIds);
    return this.servers
      .value()
      .filter((s) => !members.has(s.id))
      .map((s) => ({
        id: s.id,
        name: s.name,
        status: statusView(s.status),
        labels: Object.entries(s.labels)
          .map(([k, v]) => formatLabel(k, v))
          .join(', '),
      }))
      .sort((a, b) => a.name.localeCompare(b.name));
  });

  protected readonly allSelected = computed(() => {
    const ids = this.candidates().map((c) => c.id);
    const n = ids.filter((id) => this.selected().has(id)).length;
    return { checked: ids.length > 0 && n === ids.length, indeterminate: n > 0 && n < ids.length };
  });

  protected readonly rolesModel = signal({ roles: '' });
  protected readonly rolesForm = form(this.rolesModel, (p) => {
    validate(p.roles, ({ value }) => {
      const message = rolesError(value(), this.max);
      return message ? { kind: 'roles', message } : undefined;
    });
  });

  protected toggle(id: string, checked: boolean): void {
    this.selectionError.set(false);
    this.selected.update((set) => {
      const next = new Set(set);
      if (checked) {
        next.add(id);
      } else {
        next.delete(id);
      }
      return next;
    });
  }

  protected toggleAll(checked: boolean): void {
    this.selectionError.set(false);
    this.selected.set(checked ? new Set(this.candidates().map((c) => c.id)) : new Set());
  }

  protected save(event: Event): void {
    event.preventDefault();
    void submit(this.rolesForm, async () => {
      const ids = [...this.selected()];
      if (ids.length === 0) {
        this.selectionError.set(true);
        return;
      }
      const parsed = parseRoles(this.rolesModel().roles, this.max);
      if (!parsed.ok) {
        return;
      }
      this.saving.set(true);
      this.error.set(undefined);
      try {
        await this.api.addMembers(
          this.data.clusterId,
          ids.map((serverId) => ({ serverId, roles: parsed.roles })),
        );
        this.ref.close(ids.length);
      } catch (err) {
        this.error.set(apiError(err));
      } finally {
        this.saving.set(false);
      }
    });
  }
}
