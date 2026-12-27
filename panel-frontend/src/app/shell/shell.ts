import { ChangeDetectionStrategy, Component, computed, inject, signal } from '@angular/core';
import { isActive, Router, RouterLink, RouterOutlet } from '@angular/router';
import {
  ZAppHeader,
  ZBadge,
  ZBrand,
  ZButton,
  ZFooter,
  ZFooterBase,
  ZHeaderEnd,
  ZHeaderLink,
  ZIcon,
  ZSkipLink,
  ZToast,
} from 'zenit-ui';
import { Role } from '../../gen/zenitdeck/api/v1/auth_pb';
import { Session } from '../core/auth/session';
import { AlertBadge } from '../features/alerts/alert-badge';
import { TEXTE } from '../i18n/texte';
import { NAV_AREAS } from './navigation';

/**
 * Application shell for signed-in users: skip link, header with the main
 * navigation and the account, the routed page and the footer.
 */
@Component({
  selector: 'app-shell',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [
    AlertBadge,
    RouterLink,
    RouterOutlet,
    ZAppHeader,
    ZBadge,
    ZBrand,
    ZButton,
    ZFooter,
    ZFooterBase,
    ZHeaderEnd,
    ZHeaderLink,
    ZIcon,
    ZSkipLink,
  ],
  templateUrl: './shell.html',
  styleUrl: './shell.scss',
})
export class Shell {
  private readonly session = inject(Session);
  private readonly router = inject(Router);
  private readonly toast = inject(ZToast);

  protected readonly T = TEXTE;
  /** Areas with a signal that is true while the area (or a page below it) is shown. */
  protected readonly areas = NAV_AREAS.map((area) => ({
    ...area,
    active: isActive(`/${area.path}`, this.router, {
      paths: 'subset',
      queryParams: 'ignored',
      fragment: 'ignored',
      matrixParams: 'ignored',
    }),
  }));
  protected readonly loggingOut = signal(false);

  /** Name shown in the header: display name, else username. */
  protected readonly userName = computed(() => {
    const user = this.session.user();
    return user ? user.displayName || user.username : '';
  });

  /** Role of the user as a word. */
  protected readonly roleName = computed(() => {
    switch (this.session.user()?.role) {
      case Role.ADMIN:
        return TEXTE.rollen.admin;
      case Role.OPERATOR:
        return TEXTE.rollen.operator;
      case Role.READONLY:
        return TEXTE.rollen.lesen;
      default:
        return TEXTE.rollen.unbekannt;
    }
  });

  /** Ends the session and returns to the login page. */
  protected async logout(): Promise<void> {
    this.loggingOut.set(true);
    try {
      await this.session.logout();
    } catch {
      // The local session is cleared in any case; the server side expires on its own.
    } finally {
      this.loggingOut.set(false);
    }
    this.toast.info(TEXTE.app.abgemeldet);
    await this.router.navigateByUrl('/login');
  }
}
