import { ChangeDetectionStrategy, Component, DestroyRef, computed, inject } from '@angular/core';
import { Router, RouterLink, RouterOutlet, isActive } from '@angular/router';
import { ZBadge, ZPageHeader, ZTab, ZTabs, ZTooltip } from 'zenit-ui';
import { AlertsLive } from './alerts-live';
import { ALERTS_SETTINGS } from './alerts-settings';
import { feedStatusView } from './feed-status';
import { TEXTE } from '../../i18n/texte';

/** Sub-pages of the area, relative to `/alerts`. */
const TABS = [
  { path: '', label: TEXTE.alarme.tabs.alarme, exact: true },
  { path: 'regeln', label: TEXTE.alarme.tabs.regeln, exact: false },
  { path: 'kanaele', label: TEXTE.alarme.tabs.kanaele, exact: false },
] as const;

/**
 * Frame of the "Alarme" area: page header with the count of firing alerts
 * and the live state, tabs (Alarme, Regeln, Kanäle) as links, and the
 * routed sub-page. Holds the shared alert feed while the area is open.
 */
@Component({
  selector: 'app-alerts-page',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [RouterLink, RouterOutlet, ZBadge, ZPageHeader, ZTab, ZTabs, ZTooltip],
  template: `
    <div class="z-stack">
      <z-page-header [title]="T.titel" [sub]="subtitle()">
        <z-badge
          dot
          [status]="status().badge"
          [zTooltip]="status().hint"
          data-testid="alerts-live"
          >{{ status().text }}</z-badge
        >
      </z-page-header>
      <nav zTabs [attr.aria-label]="T.tabs.label">
        @for (tab of tabs; track tab.path) {
          <a zTab [routerLink]="tab.link" [active]="tab.active()">{{ tab.label }}</a>
        }
      </nav>
      <router-outlet />
    </div>
  `,
})
export class AlertsPage {
  private readonly router = inject(Router);
  private readonly live = inject(AlertsLive);
  private readonly settings = inject(ALERTS_SETTINGS);

  protected readonly T = TEXTE.alarme;
  protected readonly tabs = TABS.map((tab) => {
    const link = tab.path ? `/alerts/${tab.path}` : '/alerts';
    return {
      ...tab,
      link,
      active: isActive(link, this.router, {
        paths: tab.exact ? 'exact' : 'subset',
        queryParams: 'ignored',
        fragment: 'ignored',
        matrixParams: 'ignored',
      }),
    };
  });

  protected readonly subtitle = computed(() => {
    const feed = this.live.feed;
    return feed.loaded()
      ? TEXTE.alarme.liste.anzahlAktiv(feed.lists().open.length)
      : TEXTE.alarme.untertitel;
  });

  protected readonly status = computed(() =>
    feedStatusView(this.live.feed.mode(), this.live.feed.error(), this.settings.pollIntervalMs),
  );

  constructor() {
    this.live.acquire(inject(DestroyRef));
  }
}
