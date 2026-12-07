import type { Routes } from '@angular/router';
import { TEXTE } from '../../i18n/texte';

/**
 * Routes of the services feature below the shell: the systemd units and the
 * journal of one server. The page reads `id` through `withComponentInputBinding`.
 */
export const SERVICES_ROUTES: Routes = [
  {
    path: 'servers/:id/dienste',
    title: `${TEXTE.dienste.seitenTitel} · ${TEXTE.app.name}`,
    loadComponent: () => import('./services-page').then((m) => m.ServicesPage),
  },
];
