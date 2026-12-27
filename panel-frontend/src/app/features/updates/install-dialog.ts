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
  ZOptionGroup,
  ZSegment,
  type ZOption,
  type ZSegmentOption,
} from 'zenit-ui';
import { InstallMode, RebootPolicy } from '../../../gen/zenitdeck/api/v1/updates_pb';
import { fieldError } from '../../shared/forms';
import { fromLocalInputValue, scheduleError, toLocalInputValue } from './update-rows';
import { UPDATES_SETTINGS } from './updates-settings';
import { TEXTE } from '../../i18n/texte';

/** What the install dialog needs to know about the server. */
export interface InstallDialogData {
  readonly serverName: string;
  readonly total: number;
  readonly security: number;
  /** False when the package manager cannot classify security updates. */
  readonly securityInfoAvailable: boolean;
  /** Install names of the packages selected in the table. */
  readonly selectedNames: readonly string[];
  /** True if the user may request a reboot (admin; the panel enforces it anyway). */
  readonly canReboot: boolean;
}

/** The choice the dialog closes with; `undefined` when it was dismissed. */
export interface InstallChoice {
  readonly mode: InstallMode;
  readonly names: readonly string[];
  readonly autoremove: boolean;
  readonly rebootPolicy: RebootPolicy;
  /** Start time; `undefined` = now. */
  readonly scheduleAt?: Date;
}

type ModeValue = 'all' | 'security' | 'names';
type RebootValue = 'never' | 'if_required' | 'always';
type WhenValue = 'now' | 'scheduled';

/** Form model of the dialog. */
export interface InstallModel {
  mode: ModeValue;
  autoremove: boolean;
  reboot: RebootValue;
  when: WhenValue;
  /** Value of the datetime-local input (local time). */
  scheduleAt: string;
}

const MODES: Readonly<Record<ModeValue, InstallMode>> = {
  all: InstallMode.ALL,
  security: InstallMode.SECURITY,
  names: InstallMode.NAMES,
};

const POLICIES: Readonly<Record<RebootValue, RebootPolicy>> = {
  never: RebootPolicy.NEVER,
  if_required: RebootPolicy.IF_REQUIRED,
  always: RebootPolicy.ALWAYS,
};

/** Converts the form model into the request choice. */
export function toInstallChoice(
  model: InstallModel,
  selectedNames: readonly string[],
): InstallChoice {
  return {
    mode: MODES[model.mode],
    names: model.mode === 'names' ? [...selectedNames] : [],
    autoremove: model.autoremove,
    rebootPolicy: POLICIES[model.reboot],
    scheduleAt: model.when === 'scheduled' ? fromLocalInputValue(model.scheduleAt) : undefined,
  };
}

/**
 * Dialog "Updates installieren": scope (all, security only, the packages
 * selected in the table), autoremove, reboot policy (other than "never" only
 * for admins) and the start, now or at a local date and time. Closes with an
 * {@link InstallChoice}; the caller sends the request.
 */
@Component({
  selector: 'app-install-dialog',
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
    ZOptionGroup,
    ZSegment,
  ],
  template: `
    <z-dialog [title]="T.titel(data.serverName)">
      <form id="install-form" class="z-stack" novalidate (submit)="confirm($event)">
        <z-option-group
          [legend]="T.umfang"
          [options]="modeOptions"
          [formField]="installForm.mode"
        />
        @if (modeError()) {
          <z-alert status="danger" icon="error">{{ modeError() }}</z-alert>
        }
        <z-checkbox [formField]="installForm.autoremove">{{ T.autoremove }}</z-checkbox>
        <z-option-group
          [legend]="T.neustart"
          [hint]="data.canReboot ? '' : T.neustartNurAdmin"
          [options]="rebootOptions"
          [formField]="installForm.reboot"
        />
        <z-segment
          [options]="whenOptions"
          [formField]="installForm.when"
          [ariaLabel]="T.zeitpunkt"
        />
        @if (model().when === 'scheduled') {
          <z-field
            [label]="T.startzeit"
            for="install-schedule"
            [hint]="T.startzeitHinweis(timeZone)"
            [error]="fieldError(installForm.scheduleAt())"
          >
            <input
              zInput
              mono
              id="install-schedule"
              type="datetime-local"
              [min]="minValue"
              [formField]="installForm.scheduleAt"
            />
          </z-field>
        }
      </form>
      <ng-container zDialogActions>
        <button zBtn="ghost" type="button" (click)="ref.close()">{{ T.abbrechen }}</button>
        <button zBtn="primary" type="submit" form="install-form" [disabled]="!!modeError()">
          {{ model().when === 'scheduled' ? T.planen : T.starten }}
        </button>
      </ng-container>
    </z-dialog>
  `,
})
export class InstallDialog {
  protected readonly ref = inject<DialogRef<InstallChoice>>(DialogRef);
  protected readonly data = inject<InstallDialogData>(DIALOG_DATA);
  private readonly settings = inject(UPDATES_SETTINGS).install;

  protected readonly T = TEXTE.updates.installDialog;
  protected readonly fieldError = fieldError;
  protected readonly timeZone = Intl.DateTimeFormat().resolvedOptions().timeZone;
  protected readonly minValue = toLocalInputValue(new Date());

  protected readonly modeOptions: ZOption<ModeValue>[] = [
    { value: 'all', title: this.T.modusAlle, description: this.T.modusAlleText(this.data.total) },
    {
      value: 'security',
      title: this.T.modusSicherheit,
      description: this.T.modusSicherheitText(this.data.security),
      disabled: !this.data.securityInfoAvailable || this.data.security === 0,
      disabledReason: this.data.securityInfoAvailable ? undefined : this.T.modusSicherheitGesperrt,
    },
    {
      value: 'names',
      title: this.T.modusAuswahl,
      description: this.T.modusAuswahlText(this.data.selectedNames.length),
      disabled: this.data.selectedNames.length === 0,
      disabledReason:
        this.data.selectedNames.length === 0 ? this.T.modusAuswahlGesperrt : undefined,
    },
  ];

  protected readonly rebootOptions: ZOption<RebootValue>[] = [
    { value: 'never', title: this.T.neustartNie, description: this.T.neustartNieText },
    {
      value: 'if_required',
      title: this.T.neustartWennNoetig,
      description: this.T.neustartWennNoetigText,
      disabled: !this.data.canReboot,
    },
    {
      value: 'always',
      title: this.T.neustartImmer,
      description: this.T.neustartImmerText,
      disabled: !this.data.canReboot,
    },
  ];

  protected readonly whenOptions: ZSegmentOption[] = [
    { value: 'now', label: this.T.sofort },
    { value: 'scheduled', label: this.T.geplant },
  ];

  protected readonly model = signal<InstallModel>({
    mode: this.data.selectedNames.length > 0 ? 'names' : 'all',
    autoremove: false,
    reboot: 'never',
    when: 'now',
    scheduleAt: toLocalInputValue(
      new Date(Date.now() + this.settings.defaultScheduleLeadMinutes * 60_000),
    ),
  });

  protected readonly installForm = form(this.model, (p) => {
    validate(p.scheduleAt, ({ value, valueOf }) => {
      if (valueOf(p.when) !== 'scheduled') {
        return undefined;
      }
      const message = scheduleError(value(), new Date(), {
        minLeadMinutes: this.settings.scheduleMinLeadMinutes,
        maxAheadDays: this.settings.scheduleMaxAheadDays,
      });
      return message ? { kind: 'schedule', message } : undefined;
    });
  });

  /** Too many selected packages for one request. */
  protected readonly modeError = computed(() =>
    this.model().mode === 'names' && this.data.selectedNames.length > this.settings.maxNames
      ? this.T.zuVieleNamen(this.settings.maxNames)
      : '',
  );

  protected confirm(event: Event): void {
    event.preventDefault();
    if (this.modeError()) {
      return;
    }
    void submit(this.installForm, async () => {
      this.ref.close(toInstallChoice(this.model(), this.data.selectedNames));
    });
  }
}
