import type { Routes } from '@angular/router';
import { TEXTE } from '../../i18n/texte';

const title = `${TEXTE.playbooks.titel} · ${TEXTE.app.name}`;

/**
 * Routes of the playbooks feature below the shell. Pages read `id` through
 * `withComponentInputBinding`. `runs/:id` comes before `:id/...`.
 */
export const PLAYBOOKS_ROUTES: Routes = [
  {
    path: 'playbooks',
    title,
    loadComponent: () => import('./playbooks-page').then((m) => m.PlaybooksPage),
  },
  {
    path: 'playbooks/new',
    title,
    loadComponent: () => import('./playbook-editor').then((m) => m.PlaybookEditor),
  },
  {
    path: 'playbooks/runs/:id',
    title,
    loadComponent: () => import('./run-detail').then((m) => m.PlaybookRunDetail),
  },
  {
    path: 'playbooks/:id/edit',
    title,
    loadComponent: () => import('./playbook-editor').then((m) => m.PlaybookEditor),
  },
  {
    path: 'playbooks/:id/run',
    title,
    loadComponent: () => import('./run-wizard').then((m) => m.PlaybookRunWizard),
  },
];
