import { ChangeDetectionStrategy, Component, DestroyRef, computed, inject, input, resource, signal } from '@angular/core';
import { RouterLink } from '@angular/router';
import {
  ZAlert,
  ZAlertAction,
  ZBadge,
  ZButton,
  ZEmptyAction,
  ZEmptyState,
  ZIcon,
  ZNum,
  ZPanel,
  ZPanelActions,
  ZSegment,
  ZSkeleton,
  ZTable,
  ZTableContainer,
  ZTooltip,
  type ZSegmentOption,
} from 'zenit-ui';
import type { Rollout, RolloutStatus } from '../../../gen/zenitdeck/api/v1/clusters_pb';
import { formatDateTime, toDate } from '../../core/format';
import { APP_SETTINGS } from '../../core/settings/app-settings';
import { apiError } from './api-errors';
import {
  ACTIVE_STATUSES,
  FINAL_STATUSES,
  actionText,
  rolloutKindText,
  rolloutName,
  rolloutProgress,
  rolloutStatusView,
} from './rollout-view';
import { RolloutsApi } from './rollouts-api';
import { ROLLOUTS_SETTINGS } from './rollouts-settings';
import { TEXTE } from '../../i18n/texte';

/** Status filter of the list. */
export type RolloutListFilter = 'all' | 'active' | 'final';

const FILTER_STATUSES: Readonly<Record<RolloutListFilter, readonly RolloutStatus[]>> = {
  all: [],
  active: ACTIVE_STATUSES,
  final: FINAL_STATUSES,
};

/** A rollout prepared for the table. */
export interface RolloutRow {
  readonly id: string;
  readonly name: string;
  readonly kind: string;
  readonly status: ReturnType<typeof rolloutStatusView>;
  readonly action: string;
  readonly progress: ReturnType<typeof rolloutProgress>;
  readonly createdText: string;
  readonly createdIso: string;
  readonly createdBy: string;
}

/** Converts rollouts for the table. */
export function toRolloutRows(rollouts: readonly Rollout[], locale: string): RolloutRow[] {
  return rollouts.map((r) => {
    const created = toDate(r.createdAt);
    return {
      id: r.id,
      name: rolloutName(r),
      kind: rolloutKindText(r.kind),
      status: rolloutStatusView(r.status),
      action: actionText(r.action),
      progress: rolloutProgress(r),
      createdText: created ? formatDateTime(created, locale) : '–',
      createdIso: created?.toISOString() ?? '',
      createdBy: r.createdBy,
    };
  });
}

/**
 * Table of rollouts with a status filter (all, active, final) and paging
 * ("Weitere laden"). With `clusterId` only the rollouts of that cluster are
 * listed, so the cluster detail page can embed it. Reloads itself every
 * `listRefreshMs`.
 */
@Component({
  selector: 'app-rollout-list',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [
    RouterLink,
    ZAlert,
    ZAlertAction,
    ZBadge,
    ZButton,
    ZEmptyAction,
    ZEmptyState,
    ZIcon,
    ZNum,
    ZPanel,
    ZPanelActions,
    ZSegment,
    ZSkeleton,
    ZTable,
    ZTableContainer,
    ZTooltip,
  ],
  templateUrl: './rollout-list.html',
})
export class RolloutList {
  /** Only rollouts of this cluster; empty lists all. */
  readonly clusterId = input('');
  /** Title of the panel. */
  readonly title = input(TEXTE.rollouts.tabelle);

  private readonly api = inject(RolloutsApi);
  private readonly settings = inject(ROLLOUTS_SETTINGS);
  private readonly locale = inject(APP_SETTINGS).locale;

  protected readonly T = TEXTE.rollouts;
  protected readonly skeletonRows = [0, 1, 2];
  protected readonly filterOptions: ZSegmentOption[] = [
    { value: 'all', label: TEXTE.rollouts.filter.alle },
    { value: 'active', label: TEXTE.rollouts.filter.aktiv },
    { value: 'final', label: TEXTE.rollouts.filter.beendet },
  ];
  protected readonly filter = signal<string>('all');

  /** Rollouts of further pages, appended by "Weitere laden". */
  private readonly more = signal<{ key: string; rollouts: Rollout[]; token: string } | undefined>(
    undefined,
  );
  protected readonly loadingMore = signal(false);

  protected readonly page = resource({
    params: () => ({
      clusterId: this.clusterId(),
      statuses: FILTER_STATUSES[this.filter() as RolloutListFilter] ?? [],
    }),
    loader: ({ params, abortSignal }) =>
      this.api.listRollouts(
        { ...params, pageSize: this.settings.listPageSize },
        abortSignal,
      ),
  });

  private readonly key = computed(() => `${this.clusterId()}|${this.filter()}`);

  private readonly rollouts = computed(() => {
    if (!this.page.hasValue()) {
      return [];
    }
    const extra = this.more();
    return extra && extra.key === this.key()
      ? [...this.page.value().rollouts, ...extra.rollouts]
      : this.page.value().rollouts;
  });

  protected readonly nextToken = computed(() => {
    const extra = this.more();
    if (extra && extra.key === this.key()) {
      return extra.token;
    }
    return this.page.hasValue() ? this.page.value().nextPageToken : '';
  });

  protected readonly rows = computed(() => toRolloutRows(this.rollouts(), this.locale));

  protected readonly loadError = computed(() => {
    const err = this.page.error();
    return err ? apiError(err) : undefined;
  });

  constructor() {
    if (this.settings.listRefreshMs > 0) {
      const timer = setInterval(() => this.reload(), this.settings.listRefreshMs);
      inject(DestroyRef).onDestroy(() => clearInterval(timer));
    }
  }

  protected reload(): void {
    if (!this.page.isLoading()) {
      this.more.set(undefined);
      this.page.reload();
    }
  }

  protected async loadMore(): Promise<void> {
    const token = this.nextToken();
    if (!token || this.loadingMore()) {
      return;
    }
    const key = this.key();
    this.loadingMore.set(true);
    try {
      const res = await this.api.listRollouts({
        clusterId: this.clusterId(),
        statuses: FILTER_STATUSES[this.filter() as RolloutListFilter] ?? [],
        pageSize: this.settings.listPageSize,
        pageToken: token,
      });
      const previous = this.more();
      this.more.set({
        key,
        rollouts: [...(previous?.key === key ? previous.rollouts : []), ...res.rollouts],
        token: res.nextPageToken,
      });
    } finally {
      this.loadingMore.set(false);
    }
  }
}
