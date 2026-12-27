import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import { ChangeDetectionStrategy, Component, computed, inject, signal } from '@angular/core';
import {
  FormField,
  applyWhen,
  form,
  maxLength,
  required,
  submit,
  schema,
  validate,
  type Schema,
} from '@angular/forms/signals';
import {
  ZAlert,
  ZButton,
  ZCheckbox,
  ZDialogActions,
  ZDialogLayout,
  ZField,
  ZInput,
  ZSelect,
} from 'zenit-ui';
import type { AlertChannel, AlertRule } from '../../../gen/zenitdeck/api/v1/alerts_pb';
import type { Server } from '../../../gen/zenitdeck/api/v1/server_pb';
import { formatDuration, formatNumber } from '../../core/format';
import { APP_SETTINGS } from '../../core/settings/app-settings';
import { fieldError } from '../../shared/forms';
import { LabelEditor } from '../../shared/label-editor/label-editor';
import { labelRowsSchema } from '../../shared/label-editor/label-schema';
import { rowsToLabels, type LabelRow } from '../../shared/label-editor/labels';
import { AlertsApi } from './alerts-api';
import { alertsError } from './alerts-errors';
import { ALERTS_SETTINGS, type AlertRuleSettings } from './alerts-settings';
import { channelKind } from './channel-model';
import {
  CONDITION_TYPES,
  OPERATOR_KEYS,
  SEVERITY_KEYS,
  emptyRuleForm,
  formToRule,
  isMetricType,
  parseDecimal,
  parseWhole,
  ruleToForm,
  splitList,
  thresholdKind,
  type RuleFormModel,
} from './rule-model';
import { isEventKind, isMountpoint, isUnitPattern } from './validation';
import { TEXTE } from '../../i18n/texte';

/** Data of {@link RuleDialog}. */
export interface RuleDialogData {
  /** Rule to edit; absent for a new rule. */
  readonly rule?: AlertRule;
  readonly channels: readonly AlertChannel[];
  /** Servers for the "Bestimmte Server" scope; `undefined` while unknown. */
  readonly servers: readonly Server[] | undefined;
}

const D = TEXTE.alarme.regelDialog;

/** Validation error, or undefined, for a whole number of seconds in 0..max. */
function secondsError(text: string, max: number) {
  const n = parseWhole(text);
  return Number.isNaN(n) || n > max
    ? { kind: 'seconds', message: D.sekundenUngueltig(max) }
    : undefined;
}

/** Upper bound of the threshold for a condition type. */
function thresholdMax(model: Pick<RuleFormModel, 'type'>, settings: AlertRuleSettings): number {
  switch (thresholdKind(model.type)) {
    case 'load':
      return settings.loadMax;
    case 'rate':
      return settings.rateMax;
    default:
      return 100;
  }
}

/**
 * Validation of the rule form. Fields of scopes and condition types that are
 * not selected are ignored (and not sent, see {@link formToRule}).
 */
export function ruleFormSchema(
  settings: AlertRuleSettings,
  labelSchema: Schema<LabelRow[]>,
  locale: string,
): Schema<RuleFormModel> {
  return schema<RuleFormModel>((p) => {
    required(p.name, { message: D.nameFehlt });
    validate(p.name, ({ value }) =>
      value().trim() === '' ? { kind: 'required', message: D.nameFehlt } : undefined,
    );
    maxLength(p.name, settings.nameMaxLength, { message: D.nameZuLang(settings.nameMaxLength) });
    maxLength(p.description, settings.descriptionMaxLength, {
      message: D.beschreibungZuLang(settings.descriptionMaxLength),
    });

    validate(p.serverIds, ({ value, valueOf }) =>
      valueOf(p.scopeKind) === 'servers' && value().length === 0
        ? { kind: 'noServer', message: D.serverFehlt }
        : undefined,
    );
    applyWhen(p.labels, ({ valueOf }) => valueOf(p.scopeKind) === 'labels', labelSchema);
    validate(p.labels, ({ value, valueOf }) =>
      valueOf(p.scopeKind) === 'labels' && Object.keys(rowsToLabels(value())).length === 0
        ? { kind: 'noLabel', message: D.labelsFehlen }
        : undefined,
    );

    validate(p.threshold, ({ value, valueOf }) => {
      const type = valueOf(p.type);
      if (!isMetricType(type)) {
        return undefined;
      }
      const max = thresholdMax({ type }, settings);
      const n = parseDecimal(value());
      return Number.isNaN(n) || n < 0 || n > max
        ? { kind: 'threshold', message: D.schwelleUngueltig(formatNumber(max, locale)) }
        : undefined;
    });
    validate(p.mountpoint, ({ value, valueOf }) => {
      const mount = value().trim();
      return valueOf(p.type) === 'disk' &&
        mount !== '' &&
        !isMountpoint(mount, settings.mountMaxLength)
        ? { kind: 'mountpoint', message: D.mountUngueltig }
        : undefined;
    });
    validate(p.forSeconds, ({ value, valueOf }) => {
      const type = valueOf(p.type);
      return isMetricType(type) || type === 'offline'
        ? secondsError(value(), settings.forSecondsMax)
        : undefined;
    });
    validate(p.unitPatterns, ({ value, valueOf }) => {
      if (valueOf(p.type) !== 'unitFailed') {
        return undefined;
      }
      const patterns = splitList(value());
      if (patterns.length === 0) {
        return { kind: 'noPattern', message: D.unitFehlt };
      }
      if (patterns.length > settings.unitPatternsMax) {
        return { kind: 'tooManyPatterns', message: D.unitZuViele(settings.unitPatternsMax) };
      }
      const bad = patterns.find((pt) => !isUnitPattern(pt, settings.unitPatternMaxLength));
      return bad ? { kind: 'pattern', message: D.unitUngueltig(bad) } : undefined;
    });
    validate(p.eventKind, ({ value, valueOf }) =>
      valueOf(p.type) === 'agentEvent' && !isEventKind(value().trim(), settings.eventKindMaxLength)
        ? { kind: 'eventKind', message: D.ereignisUngueltig }
        : undefined,
    );
    validate(p.autoResolveSeconds, ({ value, valueOf }) => {
      const type = valueOf(p.type);
      return type === 'unitFailed' || type === 'agentEvent'
        ? secondsError(value(), settings.forSecondsMax)
        : undefined;
    });
    validate(p.repeatSeconds, ({ value }) => secondsError(value(), settings.repeatSecondsMax));
  });
}

/**
 * Create or edit an alert rule: name, scope (all servers, chosen servers or
 * a label selector), condition with type-dependent fields, severity,
 * channels, repeat interval and "notify on resolve". Saves itself and
 * closes with the stored rule.
 */
@Component({
  selector: 'app-rule-dialog',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [
    FormField,
    LabelEditor,
    ZAlert,
    ZButton,
    ZCheckbox,
    ZDialogActions,
    ZDialogLayout,
    ZField,
    ZInput,
    ZSelect,
  ],
  templateUrl: './rule-dialog.html',
})
export class RuleDialog {
  protected readonly ref = inject<DialogRef<AlertRule>>(DialogRef);
  protected readonly data = inject<RuleDialogData>(DIALOG_DATA);
  private readonly api = inject(AlertsApi);
  private readonly settings = inject(ALERTS_SETTINGS).rules;
  private readonly appSettings = inject(APP_SETTINGS);

  protected readonly T = D;
  protected readonly B = TEXTE.alarme.bedingung;
  protected readonly S = TEXTE.alarme.schwere;
  protected readonly fieldError = fieldError;
  protected readonly types = CONDITION_TYPES;
  protected readonly operators = OPERATOR_KEYS;
  protected readonly severities = SEVERITY_KEYS;
  protected readonly editing = this.data.rule !== undefined;
  protected readonly title = this.data.rule ? D.titelBearbeiten(this.data.rule.name) : D.titelNeu;
  protected readonly channels = this.data.channels.map((c) => ({
    id: c.id,
    label: `${c.enabled ? c.name : D.kanalInaktiv(c.name)} · ${
      TEXTE.alarme.kanaele.arten[channelKind(c) ?? 'smtp']
    }`,
  }));
  protected readonly servers = [...(this.data.servers ?? [])].sort((a, b) =>
    a.name.localeCompare(b.name),
  );

  protected readonly model = signal<RuleFormModel>(
    this.data.rule ? ruleToForm(this.data.rule, this.settings) : emptyRuleForm(this.settings),
  );
  protected readonly ruleForm = form(
    this.model,
    ruleFormSchema(this.settings, labelRowsSchema(this.appSettings), this.appSettings.locale),
  );

  protected readonly isMetric = computed(() => isMetricType(this.model().type));
  protected readonly thresholdKind = computed(() => thresholdKind(this.model().type) ?? 'percent');
  protected readonly usesFor = computed(() => this.isMetric() || this.model().type === 'offline');
  protected readonly usesAutoResolve = computed(() => {
    const type = this.model().type;
    return type === 'unitFailed' || type === 'agentEvent';
  });

  protected readonly busy = signal(false);
  protected readonly error = signal<ReturnType<typeof alertsError> | undefined>(undefined);

  /** "entspricht 5 min" under a seconds field, empty for invalid input. */
  protected durationText(text: string): string {
    const n = parseWhole(text);
    return Number.isNaN(n) || n === 0 ? '' : D.dauerText(formatDuration(n));
  }

  /** Field hint plus the readable duration. */
  protected hintWithDuration(hint: string, text: string): string {
    const extra = this.durationText(text);
    return extra ? `${hint} (${extra})` : hint;
  }

  /** Unit of the threshold before the last type change. */
  private lastKind = thresholdKind(this.model().type);

  /** Presets the threshold when its unit changes with the condition type. */
  protected typeChanged(): void {
    const model = this.model();
    const kind = thresholdKind(model.type);
    if (kind && kind !== this.lastKind) {
      const preset = this.settings.defaults[model.type];
      if (preset !== undefined) {
        this.ruleForm.threshold().value.set(String(preset).replace('.', ','));
      }
    }
    this.lastKind = kind ?? this.lastKind;
  }

  protected hasChannel(id: string): boolean {
    return this.model().channelIds.includes(id);
  }

  protected toggleChannel(id: string, checked: boolean): void {
    this.ruleForm.channelIds().value.update((ids) => toggled(ids, id, checked));
  }

  protected hasServer(id: string): boolean {
    return this.model().serverIds.includes(id);
  }

  protected toggleServer(id: string, checked: boolean): void {
    this.ruleForm.serverIds().value.update((ids) => toggled(ids, id, checked));
    this.ruleForm.serverIds().markAsTouched();
  }

  protected save(event: Event): void {
    event.preventDefault();
    void submit(this.ruleForm, async () => {
      this.busy.set(true);
      this.error.set(undefined);
      try {
        const rule = formToRule(this.model(), this.data.rule?.id ?? '');
        const saved = this.editing
          ? await this.api.updateRule(rule)
          : await this.api.createRule(rule);
        if (saved) {
          this.ref.close(saved);
        } else {
          this.error.set({ message: D.fehler, detail: '' });
        }
      } catch (err) {
        this.error.set(alertsError(err));
      } finally {
        this.busy.set(false);
      }
    });
  }
}

/** `ids` with `id` added (checked) or removed, order kept. */
export function toggled(ids: readonly string[], id: string, checked: boolean): string[] {
  const without = ids.filter((x) => x !== id);
  return checked ? [...without, id] : without;
}
