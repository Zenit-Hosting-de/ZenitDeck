import type { Routes } from '@angular/router';
import { TEXTE } from '../../i18n/texte';

/**
 * Route of the node detail page below the shell (link target of node
 * problems, see `explorer.nodePath` in the monitoring settings). The page
 * reads `id` and `node` through `withComponentInputBinding`.
 */
export const K8S_NODES_ROUTES: Routes = [
  {
    path: 'kubernetes/:id/nodes/:node',
    title: `${TEXTE.k8sNodes.titel} · ${TEXTE.app.name}`,
    loadComponent: () => import('./k8s-node-page').then((m) => m.K8sNodePage),
  },
];
