import type { Routes } from '@angular/router';
import { TEXTE } from '../../i18n/texte';

/**
 * Routes of the web terminal below the shell: the terminal of one server, the
 * list of recorded sessions and the replay of one session. The pages read
 * `id`/`sessionId` through `withComponentInputBinding`.
 */
export const TERMINAL_ROUTES: Routes = [
  {
    path: 'servers/:id/terminal',
    title: `${TEXTE.terminal.seitenTitel} · ${TEXTE.app.name}`,
    loadComponent: () => import('./terminal-page').then((m) => m.TerminalPage),
  },
  {
    path: 'audit/terminal-sessions',
    title: `${TEXTE.terminal.sitzungen.titel} · ${TEXTE.app.name}`,
    loadComponent: () => import('./sessions-page').then((m) => m.TerminalSessionsPage),
  },
  {
    path: 'audit/terminal-sessions/:sessionId',
    title: `${TEXTE.terminal.wiedergabe.titel} · ${TEXTE.app.name}`,
    loadComponent: () => import('./replay-page').then((m) => m.TerminalReplayPage),
  },
];
