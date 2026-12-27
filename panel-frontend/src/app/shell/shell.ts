import {
  ChangeDetectionStrategy,
  Component,
  computed,
  ElementRef,
  inject,
  signal,
  viewChild,
} from '@angular/core';
import { takeUntilDestroyed } from '@angular/core/rxjs-interop';
import { isActive, NavigationEnd, Router, RouterLink, RouterOutlet } from '@angular/router';
import { filter } from 'rxjs';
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
  host: {
    '(document:click)': 'onDocumentClick($event)',
    '(document:keydown.escape)': 'onDocumentEscape($event)',
  },
  templateUrl: './shell.html',
  styleUrl: './shell.scss',
})
export class Shell {
  private readonly session = inject(Session);
  private readonly router = inject(Router);
  private readonly toast = inject(ZToast);

  private readonly mainRef = viewChild<ElementRef<HTMLElement>>('mainContent');
  private readonly headerRef = viewChild<ZAppHeader, ElementRef<HTMLElement>>(ZAppHeader, {
    read: ElementRef,
  });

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
  protected readonly menuOpen = signal(false);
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

  constructor() {
    this.router.events
      .pipe(
        filter((event) => event instanceof NavigationEnd),
        takeUntilDestroyed(),
      )
      .subscribe(() => this.menuOpen.set(false));
  }

  /** Focuses the main landmark directly so `<base href="/">` does not navigate away. */
  protected skipToMain(event: Event): void {
    event.preventDefault();
    this.mainRef()?.nativeElement.focus();
  }

  /** Closes the mobile menu on plain clicks on links outside `<nav>` (e.g. brand on the same route). */
  protected closeMenuOnPlainClick(event: Event): void {
    if (event instanceof MouseEvent && (event.ctrlKey || event.metaKey || event.shiftKey)) {
      return;
    }
    this.menuOpen.set(false);
  }

  /** Closes the mobile menu when focus moves to an element outside the header. */
  protected onHeaderFocusOut(event: FocusEvent): void {
    if (!this.menuOpen()) {
      return;
    }
    const next = event.relatedTarget;
    if (next instanceof Node && !this.headerRef()?.nativeElement.contains(next)) {
      this.menuOpen.set(false);
    }
  }

  /** Dismisses the mobile menu on clicks outside the header. */
  protected onDocumentClick(event: Event): void {
    if (!this.menuOpen()) {
      return;
    }
    const target = event.target;
    if (target instanceof Node && !this.headerRef()?.nativeElement.contains(target)) {
      this.menuOpen.set(false);
    }
  }

  /**
   * Dismisses the mobile menu on Escape when focus is outside the header.
   * Escape inside the header is already handled by `ZAppHeader` (which also restores focus).
   */
  protected onDocumentEscape(event: Event): void {
    if (!this.menuOpen() || event.defaultPrevented) {
      return;
    }
    this.menuOpen.set(false);
  }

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
