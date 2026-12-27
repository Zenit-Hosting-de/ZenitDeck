import { ChangeDetectionStrategy, Component, computed, inject, input, model } from '@angular/core';
import { firstValueFrom } from 'rxjs';
import {
  ZBadge,
  ZButton,
  ZDialog,
  ZEmptyState,
  ZField,
  ZIcon,
  ZSelect,
  ZSpecList,
  ZTable,
  ZTableContainer,
  type ZSpecItem,
} from 'zenit-ui';
import {
  draftError,
  moveRule,
  putRule,
  removeRule,
  toRuleRows,
  type Draft,
  type DraftRule,
  type ForwardPolicy,
  type Policy,
} from './firewall-model';
import { FIREWALL_SETTINGS } from './firewall-settings';
import { RuleDialog, type RuleDialogData } from './rule-dialog';
import { TEXTE } from '../../i18n/texte';

let nextEditorId = 0;

/**
 * Reusable editor of a firewall ruleset, used by the server tab and the
 * template dialog: the default policies and the ordered rules as a table
 * (direction, action, protocol, ports, sources, destinations, comment) with
 * add, edit (in {@link RuleDialog}), delete and move up/down. Works on a
 * local draft only (two-way `draft`); planning and applying are up to the
 * caller. With `readonly` the same table is shown without actions.
 */
@Component({
  selector: 'app-firewall-ruleset-editor',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [
    ZBadge,
    ZButton,
    ZEmptyState,
    ZField,
    ZIcon,
    ZSelect,
    ZSpecList,
    ZTable,
    ZTableContainer,
  ],
  templateUrl: './ruleset-editor.html',
  styles: `
    .fw-policies {
      display: grid;
      grid-template-columns: repeat(auto-fit, minmax(calc(var(--space-9) * 3), 1fr));
      gap: var(--space-3);
      align-items: start;
    }
    .fw-actions {
      display: flex;
      gap: var(--space-1);
      justify-content: flex-end;
      white-space: nowrap;
    }
    .fw-cell-list {
      overflow-wrap: anywhere;
    }
  `,
})
export class RulesetEditor {
  /** The draft being edited; changes are written back. */
  readonly draft = model.required<Draft>();
  /** Shows the ruleset without edit actions (role readonly, unmanaged view). */
  readonly readonly = input(false);
  /** Backend of the server, for backend hints in the rule dialog; empty for templates. */
  readonly backend = input('');

  private readonly dialog = inject(ZDialog);
  private readonly limits = inject(FIREWALL_SETTINGS).limits;

  protected readonly T = TEXTE.firewall.regeln;
  protected readonly id = `fw-editor-${nextEditorId++}`;
  protected readonly policyText = TEXTE.firewall.richtlinie;

  protected readonly rows = computed(() => toRuleRows(this.draft().rules));
  protected readonly error = computed(() => draftError(this.draft(), this.limits.maxRules));
  protected readonly countText = computed(() =>
    TEXTE.firewall.regeln.anzahl(this.draft().rules.length),
  );
  protected readonly canAdd = computed(() => this.draft().rules.length < this.limits.maxRules);

  protected readonly policyItems = computed<ZSpecItem[]>(() => [
    {
      term: TEXTE.firewall.regeln.eingehend,
      value: TEXTE.firewall.richtlinie[this.draft().inputPolicy],
    },
    {
      term: TEXTE.firewall.regeln.weiterleitung,
      value: TEXTE.firewall.richtlinie[this.draft().forwardPolicy],
    },
  ]);

  protected setInputPolicy(value: string): void {
    if (value === 'accept' || value === 'drop') {
      this.draft.update((d) => ({ ...d, inputPolicy: value as Policy }));
    }
  }

  protected setForwardPolicy(value: string): void {
    if (value === 'accept' || value === 'drop' || value === 'unchanged') {
      this.draft.update((d) => ({ ...d, forwardPolicy: value as ForwardPolicy }));
    }
  }

  protected move(index: number, delta: number): void {
    this.draft.update((d) => moveRule(d, index, delta));
  }

  protected remove(index: number): void {
    this.draft.update((d) => removeRule(d, index));
  }

  /** Opens the rule dialog for a new rule (index < 0) or the rule at `index`. */
  async edit(index = -1): Promise<void> {
    const rule = index >= 0 ? this.draft().rules[index] : undefined;
    const data: RuleDialogData = {
      rule,
      number: rule ? index + 1 : undefined,
      backend: this.backend(),
    };
    const ref = this.dialog.open<DraftRule>(RuleDialog, { data });
    const result = await firstValueFrom(ref.closed, { defaultValue: undefined });
    if (result) {
      this.draft.update((d) => putRule(d, rule ? index : -1, result));
    }
  }
}
