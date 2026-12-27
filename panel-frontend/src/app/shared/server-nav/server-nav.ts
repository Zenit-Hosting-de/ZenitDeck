import { ChangeDetectionStrategy, Component, computed, inject, input } from '@angular/core';
import { RouterLink } from '@angular/router';
import { ZTab, ZTabs } from 'zenit-ui';
import { Session } from '../../core/auth/session';
import { TEXTE } from '../../i18n/texte';

/** The pages of one server that the tab bar links to. */
export type ServerSection =
  'uebersicht' | 'dienste' | 'updates' | 'container' | 'benutzer' | 'firewall' | 'terminal';

/** One tab of the server navigation. */
export interface ServerTab {
  readonly section: ServerSection;
  readonly label: string;
  /** Router commands of the page. */
  readonly link: readonly string[];
}

/**
 * Tabs of the server pages for a role: overview, services, updates,
 * containers, users and firewall for everyone (read-only users only look), the terminal from the
 * operator role on (the panel still decides whether operators may open one,
 * see `terminal.min_role`).
 */
export function serverTabs(serverId: string, canOperate: boolean): ServerTab[] {
  const T = TEXTE.serverNavigation;
  const tabs: ServerTab[] = [
    { section: 'uebersicht', label: T.uebersicht, link: ['/servers', serverId] },
    { section: 'dienste', label: T.dienste, link: ['/servers', serverId, 'dienste'] },
    { section: 'updates', label: T.updates, link: ['/servers', serverId, 'updates'] },
    { section: 'container', label: T.container, link: ['/servers', serverId, 'container'] },
    { section: 'benutzer', label: T.benutzer, link: ['/servers', serverId, 'accounts'] },
    { section: 'firewall', label: T.firewall, link: ['/servers', serverId, 'firewall'] },
  ];
  if (canOperate) {
    tabs.push({ section: 'terminal', label: T.terminal, link: ['/servers', serverId, 'terminal'] });
  }
  return tabs;
}

/**
 * Tab bar of the pages of one server (`/servers/:id`, `…/dienste`,
 * `…/updates`, `…/container`, `…/accounts`, `…/firewall`, `…/terminal`). Every tab is a link with its own URL; the page
 * that hosts the bar names itself through `active`.
 */
@Component({
  selector: 'app-server-nav',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [RouterLink, ZTab, ZTabs],
  template: `
    <nav zTabs [attr.aria-label]="T.label">
      @for (tab of tabs(); track tab.section) {
        <a zTab [routerLink]="tab.link" [active]="tab.section === active()">{{ tab.label }}</a>
      }
    </nav>
  `,
})
export class ServerNav {
  private readonly session = inject(Session);

  /** Id of the server whose pages are linked. */
  readonly serverId = input.required<string>();
  /** The page currently shown. */
  readonly active = input.required<ServerSection>();

  protected readonly T = TEXTE.serverNavigation;
  protected readonly tabs = computed(() => serverTabs(this.serverId(), this.session.canOperate()));
}
