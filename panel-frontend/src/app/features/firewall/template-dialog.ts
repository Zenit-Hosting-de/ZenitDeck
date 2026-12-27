import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import { ChangeDetectionStrategy, Component, computed, inject, signal } from '@angular/core';
import { FormField, form, schema, submit, validate } from '@angular/forms/signals';
import { ZAlert, ZButton, ZDialogActions, ZDialogLayout, ZField, ZInput } from 'zenit-ui';
import type { FirewallTemplate } from '../../../gen/zenitdeck/api/v1/firewall_pb';
import { fieldError } from '../../shared/forms';
import { FirewallApi } from './firewall-api';
import { firewallError, type FirewallErrorView } from './firewall-errors';
import { draftError, toApiRuleset, toDraft, type Draft } from './firewall-model';
import { FIREWALL_SETTINGS, type FirewallLimits } from './firewall-settings';
import { RulesetEditor } from './ruleset-editor';
import { hasControlCharacters, isTemplateName } from './validation';
import { TEXTE } from '../../i18n/texte';

/** What the template dialog edits. */
export interface TemplateDialogData {
  /** The template to edit; `undefined` creates one. */
  readonly template?: FirewallTemplate;
}

/** Form model of the template dialog (the ruleset lives in its own draft). */
export interface TemplateModel {
  name: string;
  description: string;
}

const D = TEXTE.firewall.vorlageDialog;

/** Error of a template name. */
export function templateNameError(name: string, maxLength: number): string | undefined {
  const v = name.trim();
  if (v === '') {
    return D.nameFehlt;
  }
  if (v.length > maxLength) {
    return D.nameLang(maxLength);
  }
  return isTemplateName(v, maxLength) ? undefined : D.nameFormat;
}

/** Error of a template description. */
export function descriptionError(text: string, maxLength: number): string | undefined {
  if ([...text].length > maxLength) {
    return D.beschreibungLang(maxLength);
  }
  return hasControlCharacters(text) ? D.beschreibungZeichen : undefined;
}

/** Signal Forms validation of name and description. */
export function templateSchema(limits: FirewallLimits) {
  return schema<TemplateModel>((p) => {
    validate(p.name, ({ value }) => {
      const message = templateNameError(value(), limits.templateNameMaxLength);
      return message ? { kind: 'name', message } : undefined;
    });
    validate(p.description, ({ value }) => {
      const message = descriptionError(value(), limits.descriptionMaxLength);
      return message ? { kind: 'description', message } : undefined;
    });
  });
}

/**
 * Creates or edits a firewall template: name, description and the ruleset,
 * edited with the same {@link RulesetEditor} as the server tab. Saves with
 * CreateTemplate/UpdateTemplate (the panel validates and normalizes the
 * ruleset) and closes with the saved template.
 */
@Component({
  selector: 'app-firewall-template-dialog',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [
    FormField,
    RulesetEditor,
    ZAlert,
    ZButton,
    ZDialogActions,
    ZDialogLayout,
    ZField,
    ZInput,
  ],
  template: `
    <z-dialog [title]="title">
      <form id="fw-template-form" class="z-stack" novalidate (submit)="save($event)">
        @if (error(); as e) {
          <z-alert
            status="danger"
            icon="error"
            [title]="T.fehlerTitel"
            data-testid="template-error"
          >
            {{ e.message }}
            @if (e.detail) {
              <div class="mono-sm">{{ e.detail }}</div>
            }
          </z-alert>
        }
        <z-field
          [label]="T.name"
          for="fw-template-name"
          [hint]="T.nameHinweis"
          [error]="fieldError(templateForm.name())"
        >
          <input
            zInput
            id="fw-template-name"
            autocomplete="off"
            spellcheck="false"
            [formField]="templateForm.name"
          />
        </z-field>
        <z-field
          [label]="T.beschreibung"
          for="fw-template-description"
          [hint]="T.beschreibungHinweis"
          [error]="fieldError(templateForm.description())"
        >
          <textarea
            zInput
            id="fw-template-description"
            rows="2"
            [formField]="templateForm.description"
          ></textarea>
        </z-field>
        <app-firewall-ruleset-editor [(draft)]="draft" />
      </form>
      <ng-container zDialogActions>
        <button zBtn="ghost" type="button" (click)="ref.close()">{{ T.abbrechen }}</button>
        <button
          zBtn="primary"
          type="submit"
          form="fw-template-form"
          data-testid="template-save"
          [disabled]="draftInvalid()"
          [loading]="saving()"
        >
          {{ T.speichern }}
        </button>
      </ng-container>
    </z-dialog>
  `,
})
export class TemplateDialog {
  protected readonly ref = inject<DialogRef<FirewallTemplate>>(DialogRef);
  protected readonly data = inject<TemplateDialogData>(DIALOG_DATA);
  private readonly api = inject(FirewallApi);
  private readonly limits = inject(FIREWALL_SETTINGS).limits;

  protected readonly T = D;
  protected readonly fieldError = fieldError;
  protected readonly title = this.data.template
    ? D.titelBearbeiten(this.data.template.name)
    : D.titelNeu;
  protected readonly saving = signal(false);
  protected readonly error = signal<FirewallErrorView | undefined>(undefined);

  protected readonly model = signal<TemplateModel>({
    name: this.data.template?.name ?? '',
    description: this.data.template?.description ?? '',
  });
  protected readonly templateForm = form(this.model, templateSchema(this.limits));
  protected readonly draft = signal<Draft>(toDraft(this.data.template?.ruleset));
  protected readonly draftInvalid = computed(
    () => draftError(this.draft(), this.limits.maxRules) !== undefined,
  );

  protected save(event: Event): void {
    event.preventDefault();
    if (this.draftInvalid()) {
      return;
    }
    void submit(this.templateForm, async () => {
      this.saving.set(true);
      this.error.set(undefined);
      const params = {
        name: this.model().name.trim(),
        description: this.model().description.trim(),
        ruleset: toApiRuleset(this.draft()),
      };
      try {
        const saved = this.data.template
          ? await this.api.updateTemplate(this.data.template.id, params)
          : await this.api.createTemplate(params);
        this.ref.close(saved);
      } catch (err) {
        this.error.set(firewallError(err));
      } finally {
        this.saving.set(false);
      }
    });
  }
}
