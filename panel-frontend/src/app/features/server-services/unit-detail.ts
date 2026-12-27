import { ChangeDetectionStrategy, Component, computed, effect, inject, input, output, resource, untracked } from '@angular/core';
import { ZAlert, ZAlertAction, ZButton, ZIcon, ZPanel, ZPanelActions, ZSkeleton, ZSpecList } from 'zenit-ui';
import type { Unit } from '../../../gen/zenitdeck/agent/v1/services_pb';
import { APP_SETTINGS } from '../../core/settings/app-settings';
import { JournalView } from './journal-view';
import { ServicesApi } from './services-api';
import { servicesError } from './services-errors';
import { unitDetailItems } from './unit-detail-view';
import { TEXTE } from '../../i18n/texte';

/**
 * Details of one unit: its status (GetUnit, with memory, CPU time and
 * restarts) and its journal with live follow. Two sibling panels, because a
 * panel never holds another one.
 */
@Component({
  selector: 'app-unit-detail',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [JournalView, ZAlert, ZAlertAction, ZButton, ZIcon, ZPanel, ZPanelActions, ZSkeleton, ZSpecList],
  template: `
    <div class="z-stack" data-testid="unit-detail">
      <z-panel
        [title]="T.statusTitel(unit())"
        headingLevel="3"
        [busy]="status.isLoading()"
        [attr.aria-label]="status.isLoading() ? T.laedt : null"
      >
        <button
          zPanelActions
          zBtn="ghost"
          iconOnly
          size="sm"
          type="button"
          [attr.aria-label]="T.schliessen"
          (click)="closed.emit()"
        >
          <z-icon name="close" />
        </button>
        @if (error(); as e) {
          <z-alert status="danger" icon="error" [title]="T.ladeFehlerTitel">
            {{ e.message }}
            <button zAlertAction zBtn="secondary" size="sm" type="button" (click)="status.reload()">
              {{ TD.erneutLaden }}
            </button>
          </z-alert>
        } @else if (items(); as list) {
          <z-spec-list [items]="list" />
        } @else {
          <z-skeleton width="60%" />
        }
      </z-panel>
      <z-panel [title]="T.protokollTitel(unit())" headingLevel="3">
        <app-journal-view [serverId]="serverId()" [unit]="unit()" [title]="unit()" [startLive]="true" />
      </z-panel>
    </div>
  `,
})
export class UnitDetail {
  readonly serverId = input.required<string>();
  /** Name of the unit, e.g. "nginx.service". */
  readonly unit = input.required<string>();
  /** Increase to reload the status, e.g. after an operation on the unit. */
  readonly revision = input(0);
  /** The user closed the details. */
  readonly closed = output();
  /** The status was (re)loaded; lets the table show memory and restarts. */
  readonly loaded = output<Unit>();

  private readonly api = inject(ServicesApi);
  private readonly locale = inject(APP_SETTINGS).locale;
  protected readonly T = TEXTE.dienste.detail;
  protected readonly TD = TEXTE.dienste;

  protected readonly status = resource({
    params: () => ({ serverId: this.serverId(), unit: this.unit(), revision: this.revision() }),
    loader: ({ params, abortSignal }) => this.api.getUnit(params.serverId, params.unit, abortSignal),
  });

  protected readonly error = computed(() => {
    const err = this.status.error();
    return err ? servicesError(err) : undefined;
  });

  protected readonly items = computed(() => {
    const unit = this.status.hasValue() ? this.status.value() : undefined;
    return unit ? unitDetailItems(unit, new Date(), this.locale) : undefined;
  });

  constructor() {
    effect(() => {
      const unit = this.status.hasValue() ? this.status.value() : undefined;
      if (unit) {
        untracked(() => this.loaded.emit(unit));
      }
    });
  }
}
