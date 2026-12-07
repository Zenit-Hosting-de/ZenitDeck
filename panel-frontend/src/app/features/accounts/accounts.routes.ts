import type { Routes } from '@angular/router';
import { TEXTE } from '../../i18n/texte';

/**
 * Routes of the accounts feature below the shell: the Linux users, groups,
 * sudo rights and authorized keys of one server (tab "Benutzer" of the server
 * pages). The page reads `id` through `withComponentInputBinding`.
 */
export const ACCOUNTS_ROUTES: Routes = [
  {
    path: 'servers/:id/accounts',
    title: `${TEXTE.accounts.seitenTitel} · ${TEXTE.app.name}`,
    loadComponent: () => import('./accounts-page').then((m) => m.AccountsPage),
  },
];
