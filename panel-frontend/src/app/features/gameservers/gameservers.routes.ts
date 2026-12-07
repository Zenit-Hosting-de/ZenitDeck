import type { Routes } from '@angular/router';
import { TEXTE } from '../../i18n/texte';

/**
 * Routes of the gameserver pages below the shell (wiring step: spread into
 * the shell children of app.routes.ts). `gameservers/new` must come before
 * `gameservers/:id`.
 */
export const GAMESERVERS_ROUTES: Routes = [
  {
    path: 'gameservers',
    title: `${TEXTE.gameserver.seitenTitel} · ${TEXTE.app.name}`,
    loadComponent: () => import('./gameservers-page').then((m) => m.GameserversPage),
  },
  {
    path: 'gameservers/new',
    title: `${TEXTE.gameserver.anlegen.titel} · ${TEXTE.app.name}`,
    loadComponent: () => import('./gameserver-create').then((m) => m.GameserverCreate),
  },
  {
    path: 'gameservers/:id',
    title: `${TEXTE.gameserver.seitenTitel} · ${TEXTE.app.name}`,
    loadComponent: () => import('./gameserver-detail').then((m) => m.GameserverDetail),
  },
];
