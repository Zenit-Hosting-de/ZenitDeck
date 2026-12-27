import { ChangeDetectionStrategy, Component, computed, inject, input, resource } from '@angular/core';
import { ZPageHeader } from 'zenit-ui';
import { ServerNav } from '../../shared/server-nav/server-nav';
import { ServerApi } from '../../core/api/server-api';
import { Session } from '../../core/auth/session';
import { UpdatesTab } from './updates-tab';
import { TEXTE } from '../../i18n/texte';

/**
 * Page "Updates" of one server (`servers/:id/updates`, `id` arrives through
 * `withComponentInputBinding`): page header, the tab bar of the server pages
 * and the {@link UpdatesTab}.
 */
@Component({
  selector: 'app-updates-page',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [ServerNav, UpdatesTab, ZPageHeader],
  template: `
    <div class="z-stack">
      <z-page-header [title]="T.seitenTitel" [sub]="subtitle()" />
      <app-server-nav [serverId]="id()" active="updates" />
      <app-updates-tab [serverId]="id()" [canWrite]="canWrite()" [isAdmin]="isAdmin()" />
    </div>
  `,
})
export class UpdatesPage {
  /** Server id from the route. */
  readonly id = input.required<string>();

  private readonly api = inject(ServerApi);
  private readonly session = inject(Session);
  protected readonly canWrite = this.session.canWrite;
  protected readonly isAdmin = this.session.isAdmin;
  protected readonly T = TEXTE.updates;

  private readonly server = resource({
    params: () => ({ id: this.id() }),
    loader: ({ params, abortSignal }) => this.api.getServer(params.id, abortSignal),
  });

  protected readonly subtitle = computed(() =>
    TEXTE.updates.seitenUntertitel(this.server.hasValue() ? this.server.value().name : this.id()),
  );
}
