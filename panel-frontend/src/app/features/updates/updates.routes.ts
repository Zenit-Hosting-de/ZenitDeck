import type { Routes } from '@angular/router';
import { TEXTE } from '../../i18n/texte';

/**
 * Routes of the updates feature below the shell: the fleet overview and the
 * updates of one server. The server page reads `id` through
 * `withComponentInputBinding`.
 */
export const UPDATES_ROUTES: Routes = [
  {
    path: 'updates',
    title: `${TEXTE.updates.navigation} · ${TEXTE.app.name}`,
    loadComponent: () => import('./fleet-updates').then((m) => m.FleetUpdates),
  },
  {
    path: 'servers/:id/updates',
    title: `${TEXTE.updates.seitenTitel} · ${TEXTE.app.name}`,
    loadComponent: () => import('./updates-page').then((m) => m.UpdatesPage),
  },
];
