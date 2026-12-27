import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import { ChangeDetectionStrategy, Component, computed, inject, signal } from '@angular/core';
import { FormField, form, submit } from '@angular/forms/signals';
import {
  ZAlert,
  ZButton,
  ZCheckbox,
  ZDialogActions,
  ZDialogLayout,
  ZField,
  ZIcon,
  ZInput,
  ZSelect,
} from 'zenit-ui';
import type { ConfigItem, ConfigItemKind } from '../../../gen/zenitdeck/api/v1/clusters_pb';
import { fieldError } from '../../shared/forms';
import { apiError, type ApiErrorView } from '../rollouts/api-errors';
import { ClustersApi } from './clusters-api';
import { CLUSTERS_SETTINGS } from './clusters-settings';
import {
  EDITOR_KINDS,
  configItemSchema,
  emptyItemModel,
  hasEditor,
  itemToModel,
  kindLabel,
  modelToSpecJson,
  type ConfigItemModel,
} from './config-kinds';
import { parseRoles } from './validation';
import { TEXTE } from '../../i18n/texte';

/** What the dialog edits. */
export interface ConfigItemDialogData {
  readonly clusterId: string;
  /** The item to edit; `undefined` creates one. */
  readonly item?: ConfigItem;
  /** Kinds the panel supports (ListConfigItems). */
  readonly kinds: readonly ConfigItemKind[];
}

/**
 * Dialog for one shared configuration item: name, kind (fixed after
 * creation), the roles it applies to and the kind specific editor: a
 * key/value table for sysctl, a list of time servers plus synchronization
 * requirements for NTP, the lists of packages that must be installed or
 * absent, and raw JSON for kinds without editor. Sends PutConfigItem with
 * the edited version (optimistic concurrency) and closes with the saved item.
 */
@Component({
  selector: 'app-config-item-dialog',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [
    FormField,
    ZAlert,
    ZButton,
    ZCheckbox,
    ZDialogActions,
    ZDialogLayout,
    ZField,
    ZIcon,
    ZInput,
    ZSelect,
  ],
  templateUrl: './config-item-dialog.html',
  styles: `
    fieldset {
      border: 0;
      margin: 0;
      padding: 0;
      min-inline-size: 0;
      display: grid;
      gap: var(--space-3);
    }
    .kv-row {
      display: grid;
      grid-template-columns: minmax(0, 1fr) minmax(0, 1fr) auto;
      gap: var(--space-2);
      align-items: start;
    }
    .list-row {
      display: grid;
      grid-template-columns: minmax(0, 1fr) auto;
      gap: var(--space-2);
      align-items: start;
    }
  `,
})
export class ConfigItemDialog {
  protected readonly ref = inject<DialogRef<ConfigItem>>(DialogRef);
  protected readonly data = inject<ConfigItemDialogData>(DIALOG_DATA);
  private readonly api = inject(ClustersApi);
  protected readonly limits = inject(CLUSTERS_SETTINGS).limits;

  protected readonly T = TEXTE.cluster.elementDialog;
  protected readonly fehlerTitel = TEXTE.cluster.konfiguration.fehlerTitel;
  protected readonly fieldError = fieldError;
  protected readonly saving = signal(false);
  protected readonly error = signal<ApiErrorView | undefined>(undefined);
  protected readonly editing = this.data.item !== undefined;
  protected readonly title = this.data.item
    ? TEXTE.cluster.elementDialog.titelBearbeiten(this.data.item.name)
    : TEXTE.cluster.elementDialog.titelNeu;

  /** Kinds offered on creation: the panel's list, editor kinds first. */
  protected readonly kindOptions = (() => {
    const kinds = this.data.kinds.length > 0 ? this.data.kinds.map((k) => k.kind) : [...EDITOR_KINDS];
    const ordered = [
      ...EDITOR_KINDS.filter((k) => kinds.includes(k)),
      ...kinds.filter((k) => !hasEditor(k)),
    ];
    return ordered.map((value) => ({ value, label: kindLabel(value) }));
  })();

  protected readonly model = signal<ConfigItemModel>(
    this.data.item
      ? itemToModel(this.data.item)
      : emptyItemModel(this.kindOptions[0]?.value ?? 'sysctl'),
  );
  protected readonly itemForm = form(this.model, configItemSchema(this.limits));

  protected readonly kind = computed(() => this.model().kind);
  protected readonly kindDescription = computed(
    () => this.data.kinds.find((k) => k.kind === this.kind())?.description ?? '',
  );

  /** Switching the kind of a new item starts its editor with one empty row. */
  protected kindChanged(): void {
    const kind = this.model().kind;
    this.model.update((m) => ({
      ...m,
      sysctl: kind === 'sysctl' && m.sysctl.length === 0 ? [{ key: '', value: '' }] : m.sysctl,
      ntpServers: kind === 'ntp' && m.ntpServers.length === 0 ? [{ host: '' }] : m.ntpServers,
      // A fresh NTP part starts like emptyItemModel('ntp'): synchronized clock required.
      ntpRequireSync: kind === 'ntp' && m.ntpServers.length === 0 ? true : m.ntpRequireSync,
    }));
  }

  protected addSysctl(): void {
    this.itemForm.sysctl().value.update((rows) => [...rows, { key: '', value: '' }]);
  }

  protected removeSysctl(index: number): void {
    this.itemForm.sysctl().value.update((rows) => rows.filter((_, i) => i !== index));
  }

  protected addNtp(): void {
    this.itemForm.ntpServers().value.update((rows) => [...rows, { host: '' }]);
  }

  protected removeNtp(index: number): void {
    this.itemForm.ntpServers().value.update((rows) => rows.filter((_, i) => i !== index));
  }

  protected save(event: Event): void {
    event.preventDefault();
    if (this.saving()) {
      return;
    }
    void submit(this.itemForm, async () => {
      const m = this.model();
      const roles = parseRoles(m.roles, this.limits.rolesPerMember);
      if (!roles.ok) {
        return;
      }
      this.saving.set(true);
      this.error.set(undefined);
      try {
        const item = await this.api.putConfigItem({
          clusterId: this.data.clusterId,
          itemId: this.data.item?.id ?? '',
          name: m.name.trim(),
          kind: m.kind,
          specJson: modelToSpecJson(m),
          roles: roles.roles,
          expectedVersion: this.data.item?.version ?? 0,
        });
        this.ref.close(item);
      } catch (err) {
        this.error.set(apiError(err));
      } finally {
        this.saving.set(false);
      }
    });
  }
}
