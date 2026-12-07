import type { Routes } from '@angular/router';
import { TEXTE } from '../../i18n/texte';

/**
 * Routes of the backup area below the shell (wiring step: spread into the
 * shell children of app.routes.ts):
 * - `backups`: jobs (table, editor dialog, run now, delete)
 * - `backups/ziele`: S3 storage targets (admins change them)
 * - `backups/verlauf?job=&art=`: run history (backups, restores, tests)
 * - `backups/jobs/:id?server=`: job detail with snapshot browser, restore
 *   and restore test results
 * The Velero tab of the Kubernetes cluster detail is the component
 * `VeleroTab` (`velero-tab.ts`), not a route.
 */
export const BACKUPS_ROUTES: Routes = [
  {
    path: 'backups',
    title: `${TEXTE.backups.seitenTitel} · ${TEXTE.app.name}`,
    loadComponent: () => import('./backups-page').then((m) => m.BackupsPage),
    children: [
      { path: '', loadComponent: () => import('./jobs-page').then((m) => m.JobsPage) },
      { path: 'ziele', loadComponent: () => import('./targets-page').then((m) => m.TargetsPage) },
      { path: 'verlauf', loadComponent: () => import('./runs-page').then((m) => m.RunsPage) },
      {
        path: 'jobs/:id',
        loadComponent: () => import('./job-detail-page').then((m) => m.JobDetailPage),
      },
    ],
  },
];
