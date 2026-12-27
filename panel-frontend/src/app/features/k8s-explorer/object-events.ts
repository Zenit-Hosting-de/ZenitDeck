import {
  ChangeDetectionStrategy,
  Component,
  computed,
  inject,
  input,
  resource,
} from '@angular/core';
import {
  ZAlert,
  ZAlertAction,
  ZBadge,
  ZButton,
  ZEmptyState,
  ZNum,
  ZSkeleton,
  ZTable,
  ZTableContainer,
  type ZBadgeStatus,
} from 'zenit-ui';
import type { K8sEvent } from '../../../gen/zenitdeck/api/v1/k8sresources_pb';
import { formatDateTime, toDate } from '../../core/format';
import { APP_SETTINGS } from '../../core/settings/app-settings';
import { explorerError } from './explorer-errors';
import { K8sExplorerApi } from './k8s-explorer-api';
import { TEXTE } from '../../i18n/texte';

/** An event as the table shows it. */
export interface EventRow {
  readonly type: string;
  readonly badge: ZBadgeStatus;
  readonly reason: string;
  readonly message: string;
  readonly count: number;
  readonly lastSeen: string;
  readonly source: string;
}

/** Maps the events (newest first, as the panel sends them) to rows. */
export function toEventRows(events: readonly K8sEvent[], locale: string): EventRow[] {
  const types = TEXTE.k8sExplorer.ereignisse.typen;
  return events.map((e) => {
    const last = toDate(e.lastSeen) ?? toDate(e.firstSeen);
    return {
      type: types[e.type] ?? e.type,
      badge: e.type === 'Warning' ? 'warning' : 'neutral',
      reason: e.reason,
      message: e.message,
      count: Math.max(1, e.count),
      lastSeen: last ? formatDateTime(last, locale) : TEXTE.k8sExplorer.unbekannt,
      source: e.source,
    };
  });
}

/** Events of one object (ListEvents, newest first). */
@Component({
  selector: 'app-k8s-object-events',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [
    ZAlert,
    ZAlertAction,
    ZBadge,
    ZButton,
    ZEmptyState,
    ZNum,
    ZSkeleton,
    ZTable,
    ZTableContainer,
  ],
  template: `
    @if (loadError(); as e) {
      <z-alert status="danger" icon="error" [title]="T.ladeFehler">
        {{ e.message }}
        <button zAlertAction zBtn="secondary" size="sm" type="button" (click)="events.reload()">
          {{ TX.erneutLaden }}
        </button>
      </z-alert>
    } @else if (events.isLoading() && !events.hasValue()) {
      <z-skeleton width="60%" />
    } @else if (rows().length === 0) {
      <z-empty-state [title]="T.titel">{{ T.leer }}</z-empty-state>
    } @else {
      <z-table-container [ariaLabel]="T.region">
        <table zTable>
          <thead>
            <tr>
              <th>{{ T.spalten.typ }}</th>
              <th>{{ T.spalten.grund }}</th>
              <th>{{ T.spalten.meldung }}</th>
              <th>{{ T.spalten.anzahl }}</th>
              <th>{{ T.spalten.zuletzt }}</th>
              <th>{{ T.spalten.quelle }}</th>
            </tr>
          </thead>
          <tbody>
            @for (row of rows(); track $index) {
              <tr data-testid="k8s-event-row">
                <td>
                  <z-badge [status]="row.badge">{{ row.type }}</z-badge>
                </td>
                <td class="mono-sm">{{ row.reason }}</td>
                <td>{{ row.message }}</td>
                <td zNum>{{ row.count }}</td>
                <td>{{ row.lastSeen }}</td>
                <td class="mono-sm">{{ row.source }}</td>
              </tr>
            }
          </tbody>
        </table>
      </z-table-container>
    }
  `,
})
export class ObjectEvents {
  readonly clusterId = input.required<string>();
  readonly namespace = input('');
  readonly kind = input.required<string>();
  readonly name = input.required<string>();
  readonly uid = input('');

  private readonly api = inject(K8sExplorerApi);
  private readonly locale = inject(APP_SETTINGS).locale;
  protected readonly T = TEXTE.k8sExplorer.ereignisse;
  protected readonly TX = TEXTE.k8sExplorer;

  protected readonly events = resource({
    params: () => ({
      clusterId: this.clusterId(),
      namespace: this.namespace(),
      kind: this.kind(),
      name: this.name(),
      uid: this.uid(),
    }),
    loader: ({ params, abortSignal }) =>
      this.api.events(
        params.clusterId,
        { namespace: params.namespace, kind: params.kind, name: params.name, uid: params.uid },
        abortSignal,
      ),
  });

  protected readonly rows = computed(() =>
    this.events.hasValue() ? toEventRows(this.events.value(), this.locale) : [],
  );
  protected readonly loadError = computed(() => {
    const err = this.events.error();
    return err ? explorerError(err) : undefined;
  });
}
