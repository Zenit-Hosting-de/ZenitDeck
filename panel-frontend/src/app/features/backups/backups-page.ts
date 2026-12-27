import { ChangeDetectionStrategy, Component, computed, inject } from '@angular/core';
import { toSignal } from '@angular/core/rxjs-interop';
import { NavigationEnd, Router, RouterLink, RouterOutlet } from '@angular/router';
import { filter, map } from 'rxjs';
import { ZPageHeader, ZTab, ZTabs } from 'zenit-ui';
import { TEXTE } from '../../i18n/texte';

/**
 * Area "Backups" (`/backups`): page header and the tab bar of the sub-pages
 * (jobs, storage targets, run history); the active sub-page is rendered in
 * the router outlet (child routes in `backups.routes.ts`).
 */
@Component({
  selector: 'app-backups-page',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [RouterLink, RouterOutlet, ZPageHeader, ZTab, ZTabs],
  template: `
    <div class="z-stack">
      <z-page-header [title]="T.seitenTitel" [sub]="T.seitenUntertitel" />
      <nav zTabs [attr.aria-label]="T.bereiche">
        <a zTab routerLink="/backups" [active]="area() === 'jobs'">{{ T.tabs.jobs }}</a>
        <a zTab routerLink="/backups/ziele" [active]="area() === 'ziele'">{{ T.tabs.ziele }}</a>
        <a zTab routerLink="/backups/verlauf" [active]="area() === 'verlauf'">{{
          T.tabs.verlauf
        }}</a>
      </nav>
      <router-outlet />
    </div>
  `,
})
export class BackupsPage {
  private readonly router = inject(Router);
  protected readonly T = TEXTE.backups;
  private readonly url = toSignal(
    this.router.events.pipe(
      filter((e) => e instanceof NavigationEnd),
      map(() => this.router.url),
    ),
    { initialValue: this.router.url },
  );
  /** Active tab from the URL. */
  protected readonly area = computed(() => {
    const path = this.url().split('?')[0];
    if (path.startsWith('/backups/ziele')) {
      return 'ziele';
    }
    return path.startsWith('/backups/verlauf') ? 'verlauf' : 'jobs';
  });
}
