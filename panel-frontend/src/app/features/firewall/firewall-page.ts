import { ChangeDetectionStrategy, Component, computed, inject, input, resource } from '@angular/core';
import { ZPageHeader } from 'zenit-ui';
import { Role } from '../../../gen/zenitdeck/api/v1/auth_pb';
import { ServerApi } from '../../core/api/server-api';
import { Session } from '../../core/auth/session';
import { TEXTE } from '../../i18n/texte';
import { ServerNav } from '../../shared/server-nav/server-nav';
import { FirewallTab } from './firewall-tab';

/**
 * Page "Firewall" of one server (`servers/:id/firewall`, `id` arrives through
 * `withComponentInputBinding`): page header, the tab bar of the server pages
 * and the {@link FirewallTab}.
 */
@Component({
  selector: 'app-firewall-page',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [FirewallTab, ServerNav, ZPageHeader],
  template: `
    <div class="z-stack">
      <z-page-header [title]="T.titel" [sub]="subtitle()" />
      <app-server-nav [serverId]="id()" active="firewall" />
      <app-firewall-tab [serverId]="id()" [role]="role()" />
    </div>
  `,
})
export class FirewallPage {
  /** Server id from the route. */
  readonly id = input.required<string>();

  private readonly api = inject(ServerApi);
  private readonly session = inject(Session);
  protected readonly role = computed(() => this.session.user()?.role ?? Role.UNSPECIFIED);
  protected readonly T = TEXTE.firewall;

  private readonly server = resource({
    params: () => ({ id: this.id() }),
    loader: ({ params, abortSignal }) => this.api.getServer(params.id, abortSignal),
  });

  protected readonly subtitle = computed(() =>
    TEXTE.firewall.seitenUntertitel(this.server.hasValue() ? this.server.value().name : this.id()),
  );
}
