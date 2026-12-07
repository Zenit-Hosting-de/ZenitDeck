import type { Routes } from '@angular/router';
import { TEXTE } from '../../i18n/texte';

/** Routes of the API tokens page below the shell. */
export const API_TOKENS_ROUTES: Routes = [
  {
    path: 'api-tokens',
    title: `${TEXTE.apiTokens.seitenTitel} · ${TEXTE.app.name}`,
    loadComponent: () => import('./api-tokens-page').then((m) => m.ApiTokensPage),
  },
];
