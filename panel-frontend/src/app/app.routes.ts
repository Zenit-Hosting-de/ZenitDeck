import type { Routes } from '@angular/router';
import { authGuard, guestGuard } from './core/auth/guards';
import { ACCOUNTS_ROUTES } from './features/accounts/accounts.routes';
import { CLUSTERS_ROUTES } from './features/clusters/clusters.routes';
import { FIREWALL_ROUTES } from './features/firewall/firewall.routes';
import { HELM_ROUTES } from './features/helm/helm.routes';
import { K8S_NODES_ROUTES } from './features/k8s-nodes/k8s-nodes.routes';
import { K8S_PROVISIONING_ROUTES } from './features/k8s-provisioning/k8s-provisioning.routes';
import { KUBERNETES_ROUTES } from './features/kubernetes/kubernetes.routes';
import { ROLLOUTS_ROUTES } from './features/rollouts/rollouts.routes';
import { SERVICES_ROUTES } from './features/server-services/services.routes';
import { SSH_KEYS_ROUTES } from './features/ssh-keys/ssh-keys.routes';
import { TERMINAL_ROUTES } from './features/terminal/terminal.routes';
import { UPDATES_ROUTES } from './features/updates/updates.routes';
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
      ...SERVICES_ROUTES,
      ...UPDATES_ROUTES,
      ...TERMINAL_ROUTES,
      ...CLUSTERS_ROUTES,
      ...ROLLOUTS_ROUTES,
      ...ACCOUNTS_ROUTES,
      ...SSH_KEYS_ROUTES,
      ...FIREWALL_ROUTES,
      // Before KUBERNETES_ROUTES, so that `kubernetes/new` is not taken for a cluster id.
      ...K8S_PROVISIONING_ROUTES,
      ...KUBERNETES_ROUTES,
      ...K8S_NODES_ROUTES,
      ...HELM_ROUTES,
      {
        path: 'alerts',
        loadChildren: () => import('./features/alerts/alerts.routes').then((m) => m.ALERTS_ROUTES),
      },
      ...plannedRoutes,
    ],
  },
  { path: '**', redirectTo: 'servers' },
];
