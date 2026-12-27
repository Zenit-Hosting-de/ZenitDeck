import { ChangeDetectionStrategy, Component, DestroyRef, computed, inject } from '@angular/core';
import { RouterLink } from '@angular/router';
import { ZBadge, ZTooltip } from 'zenit-ui';
import { AlertsLive } from './alerts-live';
import { TEXTE } from '../../i18n/texte';

/**
 * Header badge with the number of firing critical alerts, linking to
 * `/alerts`. Renders nothing while there are none (or before the first
 * load). Meant for the shell header (`zHeaderEnd`) or next to the "Alarme"
 * navigation link; it shares the one WatchAlerts stream of {@link AlertsLive}.
 */
@Component({
  selector: 'app-alert-badge',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [RouterLink, ZBadge, ZTooltip],
  template: `
    @if (count() > 0) {
      <a
        routerLink="/alerts"
        class="body-sm"
        data-testid="alert-badge"
        [attr.aria-label]="label()"
        [zTooltip]="label()"
        ><z-badge status="danger" dot>{{ count() }}</z-badge></a
      >
    }
  `,
})
export class AlertBadge {
  private readonly live = inject(AlertsLive);

  /** Number of firing critical alerts. */
  protected readonly count = computed(() =>
    this.live.feed.loaded() ? this.live.feed.critical() : 0,
  );
  protected readonly label = computed(() => TEXTE.alarme.badge.label(this.count()));

  constructor() {
    this.live.acquire(inject(DestroyRef));
  }
}
