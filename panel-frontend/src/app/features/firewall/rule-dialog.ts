import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import { ChangeDetectionStrategy, Component, computed, inject, signal } from '@angular/core';
import { FormField, apply, disabled, form, schema, submit } from '@angular/forms/signals';
import {
  ZButton,
  ZCheckbox,
  ZDialogActions,
  ZDialogLayout,
  ZDisclosure,
  ZField,
  ZInput,
  ZSelect,
} from 'zenit-ui';
import { fieldError } from '../../shared/forms';
import type { DraftRule } from './firewall-model';
import { FIREWALL_SETTINGS } from './firewall-settings';
import { emptyRuleModel, modelToRule, ruleSchema, ruleToModel, type RuleModel } from './rule-form';
import { TEXTE } from '../../i18n/texte';

/** What the rule dialog edits. */
export interface RuleDialogData {
  /** The rule to edit; `undefined` adds one. */
  readonly rule?: DraftRule;
  /** 1-based position of the edited rule, for the title. */
  readonly number?: number;
  /** Backend of the server ("nftables", "ufw", "firewalld"); empty if unknown (templates). */
  readonly backend: string;
}

/**
 * Dialog for one firewall rule: direction, action, protocol, ports and
 * source addresses, and folded away destinations, interface and logging.
 * Validates with Signal Forms (port ranges, IPv4/IPv6 addresses and CIDRs,
 * address families, interface name, comment) and closes with the edited
 * {@link DraftRule}; the caller puts it into its local draft. Nothing is sent
 * to the panel here.
 */
@Component({
  selector: 'app-firewall-rule-dialog',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [
    FormField,
    ZButton,
    ZCheckbox,
    ZDialogActions,
    ZDialogLayout,
    ZDisclosure,
    ZField,
    ZInput,
    ZSelect,
  ],
  template: `
    <z-dialog [title]="title">
      <form id="fw-rule-form" class="z-stack" novalidate (submit)="save($event)">
        <div class="fw-rule-grid">
          <z-field [label]="T.richtung" for="fw-rule-direction" [hint]="directionHint()">
            <z-select>
              <select id="fw-rule-direction" [formField]="ruleForm.direction">
                <option value="in">{{ R.in }}</option>
                <option value="out">{{ R.out }}</option>
              </select>
            </z-select>
          </z-field>
          <z-field [label]="T.aktion" for="fw-rule-action" [hint]="T.aktionHinweis">
            <z-select>
              <select id="fw-rule-action" [formField]="ruleForm.action">
                <option value="accept">{{ A.accept }}</option>
                <option value="drop">{{ A.drop }}</option>
                <option value="reject">{{ A.reject }}</option>
              </select>
            </z-select>
          </z-field>
        </div>
        <div class="fw-rule-grid">
          <z-field [label]="T.protokoll" for="fw-rule-protocol" [hint]="protocolHint()">
            <z-select>
              <select id="fw-rule-protocol" [formField]="ruleForm.protocol">
                <option value="tcp">{{ P.tcp }}</option>
                <option value="udp">{{ P.udp }}</option>
                <option value="icmp">{{ P.icmp }}</option>
                <option value="any">{{ P.any }}</option>
              </select>
            </z-select>
          </z-field>
          <z-field
            [label]="T.ports"
            for="fw-rule-ports"
            [hint]="portsAllowed() ? T.portsHinweis : T.portsNurTcpUdp"
            [error]="fieldError(ruleForm.ports())"
          >
            <input
              zInput
              mono
              id="fw-rule-ports"
              autocomplete="off"
              spellcheck="false"
              placeholder="22, 8000-8100"
              [formField]="ruleForm.ports"
            />
          </z-field>
        </div>
        <z-field
          [label]="T.quellen"
          for="fw-rule-sources"
          [hint]="T.quellenHinweis"
          [error]="fieldError(ruleForm.sources())"
        >
          <input
            zInput
            mono
            id="fw-rule-sources"
            autocomplete="off"
            spellcheck="false"
            placeholder="192.0.2.0/24, 2001:db8::/32"
            [formField]="ruleForm.sources"
          />
        </z-field>
        <z-field
          [label]="T.kommentar"
          for="fw-rule-comment"
          [hint]="T.kommentarHinweis(limits.maxCommentLength)"
          [error]="fieldError(ruleForm.comment())"
        >
          <input
            zInput
            id="fw-rule-comment"
            autocomplete="off"
            placeholder="SSH Verwaltung"
            [formField]="ruleForm.comment"
          />
        </z-field>
        <z-disclosure [title]="T.erweitert" [summary]="advancedSummary()" [(open)]="advancedOpen">
          <z-field
            [label]="T.ziele"
            for="fw-rule-destinations"
            [hint]="T.zieleHinweis"
            [error]="fieldError(ruleForm.destinations())"
          >
            <input
              zInput
              mono
              id="fw-rule-destinations"
              autocomplete="off"
              spellcheck="false"
              [formField]="ruleForm.destinations"
            />
          </z-field>
          <z-field
            [label]="T.schnittstelle"
            for="fw-rule-iface"
            [hint]="T.schnittstelleHinweis"
            [error]="fieldError(ruleForm.iface())"
          >
            <input
              zInput
              mono
              id="fw-rule-iface"
              autocomplete="off"
              spellcheck="false"
              placeholder="eth0"
              [formField]="ruleForm.iface"
            />
          </z-field>
          <z-checkbox [formField]="ruleForm.log">{{ T.protokollieren }}</z-checkbox>
        </z-disclosure>
      </form>
      <ng-container zDialogActions>
        <button zBtn="ghost" type="button" (click)="ref.close()">{{ T.abbrechen }}</button>
        <button zBtn="primary" type="submit" form="fw-rule-form">{{ T.uebernehmen }}</button>
      </ng-container>
    </z-dialog>
  `,
  styles: `
    .fw-rule-grid {
      display: grid;
      grid-template-columns: repeat(auto-fit, minmax(calc(var(--space-9) * 2.5), 1fr));
      gap: var(--space-3);
      align-items: start;
    }
  `,
})
export class RuleDialog {
  protected readonly ref = inject<DialogRef<DraftRule>>(DialogRef);
  protected readonly data = inject<RuleDialogData>(DIALOG_DATA);
  protected readonly limits = inject(FIREWALL_SETTINGS).limits;

  protected readonly T = TEXTE.firewall.regelDialog;
  protected readonly R = TEXTE.firewall.richtung;
  protected readonly A = TEXTE.firewall.aktion;
  protected readonly P = TEXTE.firewall.protokoll;
  protected readonly fieldError = fieldError;
  protected readonly title =
    this.data.rule && this.data.number
      ? TEXTE.firewall.regelDialog.titelBearbeiten(this.data.number)
      : TEXTE.firewall.regelDialog.titelNeu;

  protected readonly model = signal<RuleModel>(
    this.data.rule ? ruleToModel(this.data.rule) : emptyRuleModel(),
  );
  protected readonly ruleForm = form(
    this.model,
    schema<RuleModel>((p) => {
      apply(p, ruleSchema(this.limits));
      disabled(p.ports, ({ valueOf }) => !['tcp', 'udp'].includes(valueOf(p.protocol)));
    }),
  );

  /** The folded part starts open when it holds a value. */
  protected readonly advancedOpen = signal(
    (() => {
      const m = this.model();
      return m.destinations !== '' || m.iface !== '' || m.log;
    })(),
  );

  protected readonly portsAllowed = computed(() => ['tcp', 'udp'].includes(this.model().protocol));

  protected readonly directionHint = computed(() =>
    this.data.backend === 'firewalld' && this.model().direction === 'out'
      ? TEXTE.firewall.regelDialog.backendHinweisAusgehend
      : '',
  );

  protected readonly protocolHint = computed(() =>
    this.data.backend === 'ufw' && this.model().protocol === 'icmp'
      ? TEXTE.firewall.regelDialog.backendHinweisIcmp
      : '',
  );

  protected readonly advancedSummary = computed(() => {
    const m = this.model();
    const parts = [
      m.destinations.trim(),
      m.iface.trim(),
      m.log ? TEXTE.firewall.regeln.protokolliert : '',
    ].filter((s) => s);
    return parts.length > 0 ? parts.join(', ') : TEXTE.firewall.regelDialog.erweitertLeer;
  });

  protected save(event: Event): void {
    event.preventDefault();
    void submit(this.ruleForm, async () => {
      this.ref.close(modelToRule(this.model(), this.data.rule));
    });
  }
}
