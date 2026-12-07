import type { Routes } from '@angular/router';
import { TEXTE } from '../../i18n/texte';

/**
 * Routes of the containers feature below the shell: the container tab of one
 * server. Spread into the shell children of app.routes.ts (wiring step).
 */
export const CONTAINERS_ROUTES: Routes = [
  {
    path: 'servers/:id/container',
    title: `${TEXTE.container.seitenTitel} · ${TEXTE.app.name}`,
    loadComponent: () => import('./containers-page').then((m) => m.ContainersPage),
  },
];
