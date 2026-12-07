import { Component, computed, inject, input, resource } from '@angular/core';
import { ZPageHeader, ZPanel } from 'zenit-ui';
import { ServerNav } from '../../shared/server-nav/server-nav';
import { ServerApi } from '../../core/api/server-api';
import { Session } from '../../core/auth/session';
import { JournalView } from './journal-view';
import { ServicesTab } from './services-tab';
import { TEXTE } from '../../i18n/texte';

/**
 * Page "Dienste" of one server (`servers/:id/dienste`, `id` arrives through
 * `withComponentInputBinding`): page header, the tab bar of the server pages,
 * the {@link ServicesTab} and the whole system journal.
 */
@Component({
  selector: 'app-services-page',
  imports: [ServerNav, JournalView, ServicesTab, ZPageHeader, ZPanel],
  template: `
    <div class="z-stack">
      <z-page-header [title]="T.seitenTitel" [sub]="subtitle()" />
      <app-server-nav [serverId]="id()" active="dienste" />
      <app-services-tab [serverId]="id()" [canWrite]="canWrite()" />
      <z-panel [title]="T.systemprotokoll" headingLevel="2">
        <app-journal-view [serverId]="id()" [title]="T.systemprotokoll" />
      </z-panel>
    </div>
  `,
})
export class ServicesPage {
  /** Server id from the route. */
  readonly id = input.required<string>();

  private readonly api = inject(ServerApi);
  protected readonly canWrite = inject(Session).canWrite;
  protected readonly T = TEXTE.dienste;

  private readonly server = resource({
    params: () => ({ id: this.id() }),
    loader: ({ params, abortSignal }) => this.api.getServer(params.id, abortSignal),
  });

  protected readonly subtitle = computed(() =>
    TEXTE.dienste.seitenUntertitel(this.server.hasValue() ? this.server.value().name : this.id()),
  );
}
