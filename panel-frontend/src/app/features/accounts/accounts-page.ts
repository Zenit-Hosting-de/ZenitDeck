import { ChangeDetectionStrategy, Component, computed, inject, input, resource } from '@angular/core';
import { ZPageHeader } from 'zenit-ui';
import { Role } from '../../../gen/zenitdeck/api/v1/auth_pb';
import { ServerApi } from '../../core/api/server-api';
import { Session } from '../../core/auth/session';
import { TEXTE } from '../../i18n/texte';
import { ServerNav } from '../../shared/server-nav/server-nav';
import { AccountsTab } from './accounts-tab';

/**
 * Page "Benutzer" of one server (`servers/:id/accounts`, `id` arrives through
 * `withComponentInputBinding`): page header, the tab bar of the server pages
 * and the {@link AccountsTab}.
 */
@Component({
  selector: 'app-accounts-page',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [AccountsTab, ServerNav, ZPageHeader],
  template: `
    <div class="z-stack">
      <z-page-header [title]="T.seitenTitel" [sub]="subtitle()" />
      <app-server-nav [serverId]="id()" active="benutzer" />
      <app-accounts-tab [serverId]="id()" [role]="role()" />
    </div>
  `,
})
export class AccountsPage {
  /** Server id from the route. */
  readonly id = input.required<string>();

  private readonly api = inject(ServerApi);
  private readonly session = inject(Session);
  protected readonly role = computed(() => this.session.user()?.role ?? Role.UNSPECIFIED);
  protected readonly T = TEXTE.accounts;

  private readonly server = resource({
    params: () => ({ id: this.id() }),
    loader: ({ params, abortSignal }) => this.api.getServer(params.id, abortSignal),
  });

  protected readonly subtitle = computed(() =>
    TEXTE.accounts.seitenUntertitel(this.server.hasValue() ? this.server.value().name : this.id()),
  );
}
