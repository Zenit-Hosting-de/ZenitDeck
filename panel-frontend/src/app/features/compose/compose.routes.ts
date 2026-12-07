import type { Routes } from '@angular/router';
import { TEXTE } from '../../i18n/texte';

/**
 * Routes of the Compose stacks pages below the shell (wiring step: spread
 * into the shell children of app.routes.ts). `compose/new` must come before
 * `compose/:id`.
 */
export const COMPOSE_ROUTES: Routes = [
  {
    path: 'compose',
    title: `${TEXTE.compose.seitenTitel} · ${TEXTE.app.name}`,
    loadComponent: () => import('./compose-page').then((m) => m.ComposePage),
  },
  {
    path: 'compose/new',
    title: `${TEXTE.compose.editor.neuTitel} · ${TEXTE.app.name}`,
    loadComponent: () => import('./stack-editor').then((m) => m.StackEditor),
  },
  {
    path: 'compose/:id',
    title: `${TEXTE.compose.seitenTitel} · ${TEXTE.app.name}`,
    loadComponent: () => import('./stack-editor').then((m) => m.StackEditor),
  },
];
