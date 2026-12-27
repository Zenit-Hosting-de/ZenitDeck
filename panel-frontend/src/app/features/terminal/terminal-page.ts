import {
  ChangeDetectionStrategy,
  Component,
  computed,
  inject,
  input,
  resource,
} from '@angular/core';
import { RouterLink } from '@angular/router';
import { ZAlert, ZAlertAction, ZButton, ZIcon, ZPageHeader, ZSkeleton } from 'zenit-ui';
import { ServerNav } from '../../shared/server-nav/server-nav';
import { ServerApi } from '../../core/api/server-api';
import { errorMessage } from '../../core/api/errors';
import { Session } from '../../core/auth/session';
import { TerminalPanel } from './terminal-panel';
import { TEXTE } from '../../i18n/texte';

/**
 * Routed page of the web terminal of one server (`servers/:id/terminal`,
 * `id` arrives through `withComponentInputBinding`): page header with a link
 * to the recorded sessions of the server, the tab bar of the server pages and
 * the {@link TerminalPanel}.
 *
 * The page hides the terminal for roles below operator (the panel decides
 * whether operators may use it, admin by default) and for servers whose
 * local agent policy switched the capability "terminal" off.
 */
@Component({
  selector: 'app-terminal-page',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [
    RouterLink,
    ServerNav,
    TerminalPanel,
    ZAlert,
    ZAlertAction,
    ZButton,
    ZIcon,
    ZPageHeader,
    ZSkeleton,
  ],
  template: `
    <div class="z-stack">
      <z-page-header [title]="T.seitenTitel" [sub]="subtitle()">
        @if (mayUse()) {
          <a
            zBtn="secondary"
            routerLink="/audit/terminal-sessions"
            [queryParams]="{ server: id() }"
          >
            <z-icon name="history" />{{ T.sitzungen.titel }}
          </a>
        }
      </z-page-header>
      <app-server-nav [serverId]="id()" active="terminal" />
      @if (!mayUse()) {
        <z-alert status="info" icon="lock" [title]="T.seite.keineRolle">{{
          T.seite.keineRolleText
        }}</z-alert>
      } @else if (server.error(); as err) {
        <z-alert status="danger" icon="error" [title]="T.seite.ladeFehlerTitel">
          {{ message(err) }}
          <button zAlertAction zBtn="secondary" size="sm" type="button" (click)="server.reload()">
            {{ T.seite.erneutLaden }}
          </button>
        </z-alert>
      } @else if (server.isLoading() && !server.hasValue()) {
        <div aria-busy="true" [attr.aria-label]="T.seite.laedt">
          <z-skeleton width="240px" />
        </div>
      } @else if (policyDisabled()) {
        <z-alert
          status="warning"
          icon="block"
          [title]="T.seite.deaktiviert"
          data-testid="terminal-policy"
        >
          {{ T.seite.deaktiviertText }}
        </z-alert>
      } @else {
        <app-terminal-panel [serverId]="id()" [serverName]="serverName()" />
      }
    </div>
  `,
})
export class TerminalPage {
  /** Server id from the route. */
  readonly id = input.required<string>();

  private readonly api = inject(ServerApi);
  private readonly session = inject(Session);
  protected readonly T = TEXTE.terminal;

  protected readonly server = resource({
    params: () => ({ id: this.id() }),
    loader: ({ params, abortSignal }) => this.api.getServer(params.id, abortSignal),
  });

  protected readonly mayUse = this.session.canOperate;
  protected readonly serverName = computed(() =>
    this.server.hasValue() ? this.server.value().name : '',
  );
  /** The agent reported its capabilities and "terminal" is off. */
  protected readonly policyDisabled = computed(() => {
    const caps = this.server.hasValue() ? this.server.value().capabilities : undefined;
    return caps !== undefined && !caps.terminal;
  });
  protected readonly subtitle = computed(() =>
    TEXTE.terminal.seitenUntertitel(this.serverName() || this.id()),
  );

  protected message(err: unknown): string {
    return errorMessage(err);
  }
}
