import type { Routes } from '@angular/router';
import { TEXTE } from '../../i18n/texte';

/**
 * Routes of the Kubernetes feature below the shell: list, detail and the
 * deep link into the resource explorer of the detail
 * (`kubernetes/:id/explorer/:group/:version/:plural/:namespace/:name`, the
 * core group written as `core`, cluster-wide objects with the namespace `-`).
 * The detail page reads its parameters through `withComponentInputBinding`.
 */
export const KUBERNETES_ROUTES: Routes = [
  {
    path: 'kubernetes',
    title: `${TEXTE.kubernetes.titel} · ${TEXTE.app.name}`,
    loadComponent: () => import('./k8s-cluster-list').then((m) => m.K8sClusterList),
  },
  {
    path: 'kubernetes/:id',
    title: `${TEXTE.kubernetes.titel} · ${TEXTE.app.name}`,
    loadComponent: () => import('./k8s-cluster-detail').then((m) => m.K8sClusterDetail),
  },
  {
    path: 'kubernetes/:id/explorer/:group/:version/:plural/:namespace/:name',
    title: `${TEXTE.kubernetes.titel} · ${TEXTE.app.name}`,
    loadComponent: () => import('./k8s-cluster-detail').then((m) => m.K8sClusterDetail),
  },
];
