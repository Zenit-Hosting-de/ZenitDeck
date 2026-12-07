import type { Routes } from '@angular/router';
import { authGuard, guestGuard } from './core/auth/guards';
import { TEXTE } from './i18n/texte';
import { NAV_AREAS } from './shell/navigation';

/** Routes of the areas that come in a later phase. */
const plannedRoutes: Routes = NAV_AREAS.filter((area) => area.planned).map((area) => ({
  path: area.path,
  title: `${area.label} · ${TEXTE.app.name}`,
  data: { area: area.label },
  loadComponent: () => import('./pages/coming-soon/coming-soon').then((m) => m.ComingSoon),
}));

export const routes: Routes = [
  {
    path: 'login',
    title: `${TEXTE.login.titel} · ${TEXTE.app.name}`,
    canActivate: [guestGuard],
    loadComponent: () => import('./pages/login/login').then((m) => m.Login),
  },
  {
    path: '',
    canActivate: [authGuard],
    loadComponent: () => import('./shell/shell').then((m) => m.Shell),
    children: [
      { path: '', pathMatch: 'full', redirectTo: 'servers' },
      {
        path: 'servers',
        title: `${TEXTE.server.titel} · ${TEXTE.app.name}`,
        loadComponent: () => import('./pages/servers/server-list').then((m) => m.ServerList),
      },
      {
        path: 'servers/:id',
        title: `${TEXTE.server.titel} · ${TEXTE.app.name}`,
        loadComponent: () => import('./pages/servers/server-detail').then((m) => m.ServerDetail),
      },
      ...plannedRoutes,
    ],
  },
  { path: '**', redirectTo: 'servers' },
];
