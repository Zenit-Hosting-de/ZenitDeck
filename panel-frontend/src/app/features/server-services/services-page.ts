import { ChangeDetectionStrategy, Component, computed, inject, input, resource } from '@angular/core';
import { ZPageHeader, ZPanel } from 'zenit-ui';
import { ServerNav } from '../../shared/server-nav/server-nav';
import { ServerApi } from '../../core/api/server-api';
import { Session } from '../../core/auth/session';
import { capabilityState, mayRequest } from '../../shared/capabilities/capability-state';
import { JournalView } from './journal-view';
import { ServicesTab } from './services-tab';
import { TEXTE } from '../../i18n/texte';

/**
 * Page "Dienste" of one server (`servers/:id/dienste`, `id` arrives through
 * `withComponentInputBinding`): page header, the tab bar of the server pages,
 * the {@link ServicesTab} and the whole system journal. The journal is only
 * opened once the capabilities of the server are known and do not exclude
 * "services" (the tab then shows why nothing is available).
 */
@Component({
  selector: 'app-services-page',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [ServerNav, JournalView, ServicesTab, ZPageHeader, ZPanel],
  template: `
    <div class="z-stack">
      <z-page-header [title]="T.seitenTitel" [sub]="subtitle()" />
      <app-server-nav [serverId]="id()" active="dienste" />
      <app-services-tab [serverId]="id()" [canWrite]="canWrite()" />
      @if (showJournal()) {
        <z-panel [title]="T.systemprotokoll" headingLevel="2">
          <app-journal-view [serverId]="id()" [title]="T.systemprotokoll" />
        </z-panel>
      }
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

  /** The system journal may be requested (capability "services" on or unknown). */
  protected readonly showJournal = computed(() =>
    mayRequest(capabilityState(this.server, 'services')),
  );

  protected readonly subtitle = computed(() =>
    TEXTE.dienste.seitenUntertitel(this.server.hasValue() ? this.server.value().name : this.id()),
  );
}
