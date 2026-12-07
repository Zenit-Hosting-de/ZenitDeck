import type { Routes } from '@angular/router';
import { TEXTE } from '../../i18n/texte';

/**
 * Routes of the Helm feature below the shell; the pages read their path and
 * query parameters through `withComponentInputBinding`:
 * - `helm`: the navigation area, redirects to the chart catalog
 * - `helm/repositories`: repositories (everyone reads, admins change)
 * - `helm/charts?cluster=&q=`: chart catalog
 * - `helm/charts/:repositoryId/:chart?version=&cluster=`: chart detail
 * - `helm/install?repositoryId=&chart=&version=&cluster=`: install wizard
 * The releases of a cluster are the tab `HelmReleasesTab` of the cluster
 * detail, not a route.
 */
export const HELM_ROUTES: Routes = [
  { path: 'helm', pathMatch: 'full', redirectTo: 'helm/charts' },
  {
    path: 'helm/repositories',
    title: `${TEXTE.helm.repositories.titel} · ${TEXTE.app.name}`,
    loadComponent: () => import('./helm-repositories-page').then((m) => m.HelmRepositoriesPage),
  },
  {
    path: 'helm/charts',
    title: `${TEXTE.helm.katalog.titel} · ${TEXTE.app.name}`,
    loadComponent: () => import('./helm-charts-page').then((m) => m.HelmChartsPage),
  },
  {
    path: 'helm/charts/:repositoryId/:chart',
    title: `${TEXTE.helm.katalog.titel} · ${TEXTE.app.name}`,
    loadComponent: () => import('./helm-chart-page').then((m) => m.HelmChartPage),
  },
  {
    path: 'helm/install',
    title: `${TEXTE.helm.katalog.titel} · ${TEXTE.app.name}`,
    loadComponent: () => import('./helm-install-page').then((m) => m.HelmInstallPage),
  },
];
