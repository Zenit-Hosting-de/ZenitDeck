import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import { ChangeDetectionStrategy, Component, computed, inject, signal } from '@angular/core';
import { FormField, form, submit, validate } from '@angular/forms/signals';
import {
  ZAlert,
  ZButton,
  ZCheckbox,
  ZDialogActions,
  ZDialogLayout,
  ZField,
  ZInput,
  ZSpecList,
  type ZSpecItem,
} from 'zenit-ui';
import { fieldError } from '../../shared/forms';
import { isAgentDowngrade, isValidAgentVersion } from './agent-versions';
import { UPDATES_SETTINGS } from './updates-settings';
import { TEXTE } from '../../i18n/texte';

/** A server whose agent the dialog updates. */
export interface AgentUpdateServer {
  readonly id: string;
  readonly name: string;
  /** Running agent version; empty if unknown. */
  readonly version: string;
}

/** What the agent update dialog needs. */
export interface AgentUpdateDialogData {
  readonly servers: readonly AgentUpdateServer[];
}

/** The choice the dialog closes with; `undefined` when it was dismissed. */
export interface AgentUpdateChoice {
  /** Target version; empty = newest release of the panel. */
  readonly version: string;
  readonly allowDowngrade: boolean;
}

/** Form model of the dialog. */
export interface AgentUpdateModel {
  version: string;
  allowDowngrade: boolean;
  /** Target version typed again to confirm a downgrade. */
  confirm: string;
}

/** Number of servers listed by name before "und N weitere". */
const LISTED = 8;

/** The explicit target version of the model; empty for "latest". */
export function targetVersion(model: AgentUpdateModel): string {
  const v = model.version.trim();
  return v === 'latest' ? '' : v;
}

/** Converts the form model into the request choice. */
export function toAgentUpdateChoice(model: AgentUpdateModel): AgentUpdateChoice {
  return { version: targetVersion(model), allowDowngrade: model.allowDowngrade };
}

/**
 * Dialog "Agent aktualisieren" for one or several servers: target version
 * (empty = newest release of the panel) and "Downgrade erlauben". A
 * downgrade needs an explicit version that is typed again; the panel then
 * asks for a fresh second factor, which the caller handles with StepUp.
 * Closes with an {@link AgentUpdateChoice}; the caller sends the request.
 */
@Component({
  selector: 'app-agent-update-dialog',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [
    FormField,
    ZAlert,
    ZButton,
    ZCheckbox,
    ZDialogActions,
    ZDialogLayout,
    ZField,
    ZInput,
    ZSpecList,
  ],
  template: `
    <z-dialog [title]="title">
      <form id="agent-update-form" class="z-stack" novalidate (submit)="confirm($event)">
        <p class="body-sm">{{ T.text }}</p>
        @if (tooMany) {
          <z-alert status="danger" icon="error">{{ T.zuViele(maxServers) }}</z-alert>
        }
        <z-spec-list [items]="items()" data-testid="agent-update-servers" />
        <z-field
          [label]="T.zielversion"
          for="agent-update-version"
          [hint]="T.zielversionHinweis"
          [error]="fieldError(updateForm.version())"
        >
          <input
            zInput
            mono
            id="agent-update-version"
            autocomplete="off"
            spellcheck="false"
            placeholder="latest"
            [formField]="updateForm.version"
          />
        </z-field>
        @if (skippedDowngrades() > 0 && !model().allowDowngrade) {
          <z-alert status="info" icon="info">{{ T.downgradeErkannt(skippedDowngrades()) }}</z-alert>
        }
        <z-checkbox [formField]="updateForm.allowDowngrade">{{ T.downgrade }}</z-checkbox>
        <p class="caption z-subtle">{{ T.downgradeHinweis }}</p>
        @if (model().allowDowngrade) {
          <z-alert status="warning" icon="warning" [title]="T.downgradeWarnungTitel">
            {{ T.downgradeWarnung }}
          </z-alert>
          <z-field
            [label]="T.bestaetigung"
            for="agent-update-confirm"
            [error]="fieldError(updateForm.confirm())"
          >
            <input
              zInput
              mono
              id="agent-update-confirm"
              autocomplete="off"
              spellcheck="false"
              [formField]="updateForm.confirm"
            />
          </z-field>
        }
      </form>
      <ng-container zDialogActions>
        <button zBtn="ghost" type="button" (click)="ref.close()">{{ T.abbrechen }}</button>
        <button
          [zBtn]="model().allowDowngrade ? 'danger' : 'primary'"
          type="submit"
          form="agent-update-form"
          [disabled]="tooMany"
        >
          {{ model().allowDowngrade ? T.downgradeStarten : T.starten }}
        </button>
      </ng-container>
    </z-dialog>
  `,
})
export class AgentUpdateDialog {
  protected readonly ref = inject<DialogRef<AgentUpdateChoice>>(DialogRef);
  protected readonly data = inject<AgentUpdateDialogData>(DIALOG_DATA);
  protected readonly maxServers = inject(UPDATES_SETTINGS).agentUpdate.maxServers;

  protected readonly T = TEXTE.updates.agent.dialog;
  protected readonly fieldError = fieldError;
  protected readonly tooMany = this.data.servers.length > this.maxServers;
  protected readonly title =
    this.data.servers.length === 1
      ? this.T.titelEiner(this.data.servers[0].name)
      : this.T.titelMehrere(this.data.servers.length);

  protected readonly model = signal<AgentUpdateModel>({
    version: '',
    allowDowngrade: false,
    confirm: '',
  });

  protected readonly updateForm = form(this.model, (p) => {
    validate(p.version, ({ value, valueOf }) => {
      const v = value().trim();
      if (v === '' || v === 'latest') {
        return valueOf(p.allowDowngrade)
          ? { kind: 'downgradeVersion', message: this.T.downgradeVersionNoetig }
          : undefined;
      }
      return isValidAgentVersion(v)
        ? undefined
        : { kind: 'agentVersion', message: this.T.zielversionUngueltig };
    });
    validate(p.confirm, ({ value, valueOf }) => {
      if (!valueOf(p.allowDowngrade)) {
        return undefined;
      }
      const v = valueOf(p.version).trim();
      return value().trim() === v && v !== ''
        ? undefined
        : { kind: 'confirmVersion', message: this.T.bestaetigungFalsch };
    });
  });

  /** Servers with their current and, with an explicit target, their target version. */
  protected readonly items = computed<ZSpecItem[]>(() => {
    const target = targetVersion(this.model());
    const valid = target !== '' && isValidAgentVersion(target);
    const items: ZSpecItem[] = this.data.servers.slice(0, LISTED).map((s) => {
      const current = s.version || TEXTE.updates.agent.unbekannt;
      return {
        term: s.name,
        value: valid ? this.T.vonBis(current, target) : current,
        note: valid && isAgentDowngrade(s.version, target) ? this.T.downgradeMarke : undefined,
      };
    });
    const rest = this.data.servers.length - LISTED;
    if (rest > 0) {
      items.push({ term: '…', value: this.T.weitere(rest) });
    }
    return items;
  });

  /** Servers the panel would skip as a downgrade without "Downgrade erlauben". */
  protected readonly skippedDowngrades = computed(() => {
    const target = targetVersion(this.model());
    if (target === '' || !isValidAgentVersion(target)) {
      return 0;
    }
    return this.data.servers.filter((s) => isAgentDowngrade(s.version, target)).length;
  });

  protected confirm(event: Event): void {
    event.preventDefault();
    if (this.tooMany) {
      return;
    }
    void submit(this.updateForm, async () => {
      this.ref.close(toAgentUpdateChoice(this.model()));
    });
  }
}
