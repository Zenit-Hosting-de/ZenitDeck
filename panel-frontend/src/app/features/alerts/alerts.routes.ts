import type { Routes } from '@angular/router';
import { TEXTE } from '../../i18n/texte';

const title = (part: string) => `${part} · ${TEXTE.alarme.titel} · ${TEXTE.app.name}`;

/**
 * Routes of the "Alarme" area, loaded lazily below `/alerts` (see `app.routes.ts`).
 */
export const ALERTS_ROUTES: Routes = [
  {
    path: '',
    loadComponent: () => import('./alerts-page').then((m) => m.AlertsPage),
    children: [
      {
        path: '',
        pathMatch: 'full',
        title: title(TEXTE.alarme.tabs.alarme),
        loadComponent: () => import('./alert-list').then((m) => m.AlertList),
      },
      {
        path: 'regeln',
        title: title(TEXTE.alarme.tabs.regeln),
        loadComponent: () => import('./rules-list').then((m) => m.RulesList),
      },
      {
        path: 'kanaele',
        title: title(TEXTE.alarme.tabs.kanaele),
        loadComponent: () => import('./channels-list').then((m) => m.ChannelsList),
      },
      { path: '**', redirectTo: '' },
    ],
  },
];
