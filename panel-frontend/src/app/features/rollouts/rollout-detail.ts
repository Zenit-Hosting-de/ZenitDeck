import { ChangeDetectionStrategy, Component, computed, effect, inject, input, signal, untracked } from '@angular/core';
import { RouterLink } from '@angular/router';
import {
  ZAlert,
  ZAlertAction,
  ZBadge,
  ZButton,
  ZEmptyState,
  ZIcon,
  ZMetric,
  ZMetrics,
  ZPageHeader,
  ZPanel,
  ZSkeleton,
  ZSpecList,
  ZTable,
  ZTableContainer,
  ZTooltip,
  type ZSpecItem,
} from 'zenit-ui';
import { RolloutStatus, type Rollout } from '../../../gen/zenitdeck/api/v1/clusters_pb';
import { formatDateTime, formatNumber, toDate } from '../../core/format';
import { Session } from '../../core/auth/session';
import { APP_SETTINGS } from '../../core/settings/app-settings';
import { injectRolloutWatch } from './inject-rollout-watch';
import { RolloutActions } from './rollout-actions';
import {
  actionText,
  rebootsServers,
  rolloutClusterId,
  rolloutControls,
  rolloutKindText,
  rolloutName,
  rolloutProgress,
  rolloutStatusView,
  strategyText,
  targetText,
  toStepRow,
  type StepRow,
} from './rollout-view';
import { TEXTE } from '../../i18n/texte';

/** A batch prepared for display. */
interface BatchView {
  readonly index: number;
  readonly title: string;
  readonly current: boolean;
  readonly steps: readonly StepRow[];
}

/**
 * Detail page of a rollout (route `/rollouts/:id`, `id` arrives through
 * `withComponentInputBinding`): status, progress, action, target and
 * strategy, then every batch with the step status per server. Follows the
 * rollout live through WatchRollout. Operators pause, resume and abort it;
 * rollouts that restart servers need the admin role.
 */
@Component({
  selector: 'app-rollout-detail',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [
    RouterLink,
    ZAlert,
    ZAlertAction,
    ZBadge,
    ZButton,
    ZEmptyState,
    ZIcon,
    ZMetric,
    ZMetrics,
    ZPageHeader,
    ZPanel,
    ZSkeleton,
    ZSpecList,
    ZTable,
    ZTableContainer,
    ZTooltip,
  ],
  templateUrl: './rollout-detail.html',
})
export class RolloutDetail {
  /** Rollout id from the route. */
  readonly id = input.required<string>();

  private readonly session = inject(Session);
  private readonly actions = inject(RolloutActions);
  private readonly locale = inject(APP_SETTINGS).locale;
  protected readonly watch = injectRolloutWatch();
  protected readonly T = TEXTE.rollouts;
  protected readonly busy = signal<'' | 'pause' | 'resume' | 'abort'>('');
  private readonly now = signal(new Date());

  protected readonly rollout = this.watch.rollout;
  private readonly isAdmin = this.session.isAdmin;

  /** Controls the user may use in the current state. */
  protected readonly controls = computed(() => {
    const r = this.rollout();
    const allowed =
      r !== undefined && this.session.canWrite() && (!rebootsServers(r.action) || this.isAdmin());
    const c = rolloutControls(r?.status ?? RolloutStatus.UNSPECIFIED);
    return { pause: allowed && c.pause, resume: allowed && c.resume, abort: allowed && c.abort };
  });

  protected readonly name = computed(() => {
    const r = this.rollout();
    return r ? rolloutName(r) : TEXTE.rollouts.ohneName(this.id());
  });
  protected readonly status = computed(() =>
    rolloutStatusView(this.rollout()?.status ?? RolloutStatus.UNSPECIFIED),
  );
  protected readonly subtitle = computed(() => {
    const r = this.rollout();
    return r ? `${rolloutKindText(r.kind)} · ${actionText(r.action)}` : '';
  });
  protected readonly clusterId = computed(() => {
    const r = this.rollout();
    return r ? rolloutClusterId(r) : '';
  });
  protected readonly progress = computed(() => {
    const r = this.rollout();
    return r ? rolloutProgress(r) : undefined;
  });
  protected readonly pausedOnFailure = computed(
    () => this.rollout()?.status === RolloutStatus.PAUSED_ON_FAILURE,
  );

  protected readonly specs = computed<ZSpecItem[]>(() => {
    const r = this.rollout();
    if (!r) {
      return [];
    }
    const F = TEXTE.rollouts.feld;
    const date = (d: Date | undefined) => (d ? formatDateTime(d, this.locale) : '–');
    const batch =
      r.totalBatches > 0
        ? TEXTE.rollouts.batchVon(Math.min(r.currentBatch + 1, r.totalBatches), r.totalBatches)
        : '–';
    return [
      { term: F.art, value: rolloutKindText(r.kind) },
      { term: F.aktion, value: actionText(r.action) },
      { term: F.ziel, value: targetText(r.target) },
      { term: F.strategie, value: strategyText(r) },
      { term: F.batch, value: batch },
      {
        term: F.wartung,
        value: r.includeMaintenance ? TEXTE.rollouts.wartungEinbezogen : TEXTE.rollouts.wartungUebersprungen,
      },
      { term: F.erstellt, value: date(toDate(r.createdAt)), note: r.createdBy },
      { term: F.gestartet, value: date(toDate(r.startedAt)) },
      { term: F.beendet, value: date(toDate(r.finishedAt)) },
    ];
  });

  protected readonly batches = computed<BatchView[]>(() => {
    const r = this.rollout();
    if (!r) {
      return [];
    }
    const total = Math.max(r.totalBatches, r.batches.length);
    const running = r.status === RolloutStatus.RUNNING;
    return r.batches.map((b) => ({
      index: b.index,
      title: TEXTE.rollouts.batchTitel(b.index + 1, total),
      current: running && b.index === r.currentBatch,
      steps: b.steps.map((s) => toStepRow(s, this.now(), this.locale)),
    }));
  });

  /** Short text of the live connection. */
  protected readonly liveText = computed(() => {
    const L = TEXTE.rollouts.live;
    switch (this.watch.mode()) {
      case 'live':
        return L.live;
      case 'reconnecting':
        return L.neuVerbinden(Math.ceil(this.watch.retryInMs() / 1000));
      case 'polling':
        return L.abfrage;
      case 'done':
        return L.beendet;
      case 'failed':
        return L.fehler;
      default:
        return L.verbinde;
    }
  });

  constructor() {
    effect(() => {
      const id = this.id();
      untracked(() => this.watch.start(id));
    });
  }

  protected number(value: number): string {
    return formatNumber(value, this.locale);
  }

  protected retry(): void {
    this.watch.start(this.id());
  }

  protected async run(kind: 'pause' | 'resume' | 'abort'): Promise<void> {
    const r = this.rollout();
    if (!r || this.busy()) {
      return;
    }
    this.busy.set(kind);
    try {
      let result: Rollout | undefined;
      if (kind === 'pause') {
        result = await this.actions.pause(r);
      } else if (kind === 'resume') {
        result = await this.actions.resume(r);
      } else {
        result = await this.actions.abort(r);
      }
      if (result) {
        this.watch.apply(result);
        this.now.set(new Date());
        if (kind !== 'abort' && this.watch.mode() === 'done') {
          this.watch.start(this.id());
        }
      }
    } finally {
      this.busy.set('');
    }
  }
}
