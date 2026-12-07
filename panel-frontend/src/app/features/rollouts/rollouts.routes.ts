import type { Routes } from '@angular/router';
import { TEXTE } from '../../i18n/texte';

/**
 * Routes of the rollouts feature below the shell (list and detail). The
 * detail page reads `id` through `withComponentInputBinding`.
 */
export const ROLLOUTS_ROUTES: Routes = [
  {
    path: 'rollouts',
    title: `${TEXTE.rollouts.titel} · ${TEXTE.app.name}`,
    loadComponent: () => import('./rollouts-page').then((m) => m.RolloutsPage),
  },
  {
    path: 'rollouts/:id',
    title: `${TEXTE.rollouts.titel} · ${TEXTE.app.name}`,
    loadComponent: () => import('./rollout-detail').then((m) => m.RolloutDetail),
  },
];
