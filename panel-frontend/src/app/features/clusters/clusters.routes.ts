import type { Routes } from '@angular/router';
import { TEXTE } from '../../i18n/texte';

/**
 * Routes of the clusters feature below the shell (list and detail). The
 * detail page reads `id` through `withComponentInputBinding`.
 */
export const CLUSTERS_ROUTES: Routes = [
  {
    path: 'clusters',
    title: `${TEXTE.cluster.titel} · ${TEXTE.app.name}`,
    loadComponent: () => import('./cluster-list').then((m) => m.ClusterList),
  },
  {
    path: 'clusters/:id',
    title: `${TEXTE.cluster.titel} · ${TEXTE.app.name}`,
    loadComponent: () => import('./cluster-detail').then((m) => m.ClusterDetail),
  },
];
