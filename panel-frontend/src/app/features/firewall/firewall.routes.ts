import type { Routes } from '@angular/router';
import { TEXTE } from '../../i18n/texte';

/**
 * Routes of the firewall feature below the shell: the template page and the
 * firewall of one server (tab "Firewall" of the server pages, reads `id`
 * through `withComponentInputBinding`).
 */
export const FIREWALL_ROUTES: Routes = [
  {
    path: 'firewall-templates',
    title: `${TEXTE.firewall.vorlagen.titel} · ${TEXTE.app.name}`,
    loadComponent: () => import('./templates-page').then((m) => m.TemplatesPage),
  },
  {
    path: 'servers/:id/firewall',
    title: `${TEXTE.firewall.titel} · ${TEXTE.app.name}`,
    loadComponent: () => import('./firewall-page').then((m) => m.FirewallPage),
  },
];
