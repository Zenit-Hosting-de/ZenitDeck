import type { Routes } from '@angular/router';
import { TEXTE } from '../../i18n/texte';

/**
 * Routes of the Kubernetes provisioning feature below the shell. They come
 * BEFORE the `kubernetes/:id` route of the Kubernetes feature, so that `new`
 * is not taken for a cluster id. The block of the cluster detail page is the
 * tab "Provisionierung" (`app-k8s-cluster-provisioning`), not a route.
 */
export const K8S_PROVISIONING_ROUTES: Routes = [
  {
    path: 'kubernetes/new',
    title: `${TEXTE.k8sProvisioning.assistent.titel} · ${TEXTE.app.name}`,
    loadComponent: () => import('./provision-wizard').then((m) => m.ProvisionWizard),
  },
];
