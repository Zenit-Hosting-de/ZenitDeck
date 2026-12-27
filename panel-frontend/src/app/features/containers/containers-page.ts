import { ChangeDetectionStrategy, Component, computed, inject, input, resource } from '@angular/core';
import { ZPageHeader } from 'zenit-ui';
import { Role } from '../../../gen/zenitdeck/api/v1/auth_pb';
import { ServerApi } from '../../core/api/server-api';
import { Session } from '../../core/auth/session';
import { ServerNav } from '../../shared/server-nav/server-nav';
import { ContainersTab } from './containers-tab';
import { TEXTE } from '../../i18n/texte';

/**
 * Page "Container" of one server (`servers/:id/container`, `id` arrives
 * through `withComponentInputBinding`): page header, the server tab bar and
 * the {@link ContainersTab}.
 */
@Component({
  selector: 'app-containers-page',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [ContainersTab, ServerNav, ZPageHeader],
  template: `
    <div class="z-stack">
      <z-page-header [title]="T.seitenTitel" [sub]="subtitle()" />
      <app-server-nav [serverId]="id()" active="container" />
      <app-containers-tab [serverId]="id()" [role]="role()" />
    </div>
  `,
})
export class ContainersPage {
  /** Server id from the route. */
  readonly id = input.required<string>();

  private readonly api = inject(ServerApi);
  private readonly session = inject(Session);
  protected readonly T = TEXTE.container;
  protected readonly role = computed(() => this.session.user()?.role ?? Role.READONLY);

  private readonly server = resource({
    params: () => ({ id: this.id() }),
    loader: ({ params, abortSignal }) => this.api.getServer(params.id, abortSignal),
  });

  protected readonly subtitle = computed(() =>
    TEXTE.container.seitenUntertitel(
      this.server.hasValue() ? this.server.value().name : this.id(),
    ),
  );
}
