import type { Routes } from '@angular/router';
import { authGuard, guestGuard } from './core/auth/guards';
import { TEXTE } from './i18n/texte';
import { NAV_AREAS } from './shell/navigation';

/** Routes of the areas that come in a later phase. */
const plannedRoutes: Routes = NAV_AREAS.filter((area) => area.planned && area.path !== 'audit').map(
  (area) => ({
    path: area.path,
    title: `${area.label} · ${TEXTE.app.name}`,
    data: { area: area.label },
    loadComponent: () => import('./pages/coming-soon/coming-soon').then((m) => m.ComingSoon),
  }),
);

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
      // server-services
      {
        path: 'servers/:id/dienste',
        title: `${TEXTE.dienste.seitenTitel} · ${TEXTE.app.name}`,
        loadComponent: () =>
          import('./features/server-services/services-page').then((m) => m.ServicesPage),
      },
      // updates
      {
        path: 'updates',
        title: `${TEXTE.updates.navigation} · ${TEXTE.app.name}`,
        loadComponent: () => import('./features/updates/fleet-updates').then((m) => m.FleetUpdates),
      },
      {
        path: 'servers/:id/updates',
        title: `${TEXTE.updates.seitenTitel} · ${TEXTE.app.name}`,
        loadComponent: () => import('./features/updates/updates-page').then((m) => m.UpdatesPage),
      },
      // containers
      {
        path: 'servers/:id/container',
        title: `${TEXTE.container.seitenTitel} · ${TEXTE.app.name}`,
        loadComponent: () =>
          import('./features/containers/containers-page').then((m) => m.ContainersPage),
      },
      {
        path: 'audit',
        title: `${TEXTE.audit.titel} · ${TEXTE.app.name}`,
        loadComponent: () => import('./pages/audit/audit-page').then((m) => m.AuditPage),
      },
      // terminal
      {
        path: 'servers/:id/terminal',
        title: `${TEXTE.terminal.seitenTitel} · ${TEXTE.app.name}`,
        loadComponent: () =>
          import('./features/terminal/terminal-page').then((m) => m.TerminalPage),
      },
      {
        path: 'audit/terminal-sessions',
        title: `${TEXTE.terminal.sitzungen.titel} · ${TEXTE.app.name}`,
        loadComponent: () =>
          import('./features/terminal/sessions-page').then((m) => m.TerminalSessionsPage),
      },
      {
        path: 'audit/terminal-sessions/:sessionId',
        title: `${TEXTE.terminal.wiedergabe.titel} · ${TEXTE.app.name}`,
        loadComponent: () =>
          import('./features/terminal/replay-page').then((m) => m.TerminalReplayPage),
      },
      // clusters
      {
        path: 'clusters',
        title: `${TEXTE.cluster.titel} · ${TEXTE.app.name}`,
        loadComponent: () => import('./features/clusters/cluster-list').then((m) => m.ClusterList),
      },
      {
        path: 'clusters/:id',
        title: `${TEXTE.cluster.titel} · ${TEXTE.app.name}`,
        loadComponent: () =>
          import('./features/clusters/cluster-detail').then((m) => m.ClusterDetail),
      },
      // rollouts
      {
        path: 'rollouts',
        title: `${TEXTE.rollouts.titel} · ${TEXTE.app.name}`,
        loadComponent: () =>
          import('./features/rollouts/rollouts-page').then((m) => m.RolloutsPage),
      },
      {
        path: 'rollouts/:id',
        title: `${TEXTE.rollouts.titel} · ${TEXTE.app.name}`,
        loadComponent: () =>
          import('./features/rollouts/rollout-detail').then((m) => m.RolloutDetail),
      },
      // playbooks
      {
        path: 'playbooks',
        title: `${TEXTE.playbooks.titel} · ${TEXTE.app.name}`,
        loadComponent: () =>
          import('./features/playbooks/playbooks-page').then((m) => m.PlaybooksPage),
      },
      {
        path: 'playbooks/new',
        title: `${TEXTE.playbooks.titel} · ${TEXTE.app.name}`,
        loadComponent: () =>
          import('./features/playbooks/playbook-editor').then((m) => m.PlaybookEditor),
      },
      {
        path: 'playbooks/runs/:id',
        title: `${TEXTE.playbooks.titel} · ${TEXTE.app.name}`,
        loadComponent: () =>
          import('./features/playbooks/run-detail').then((m) => m.PlaybookRunDetail),
      },
      {
        path: 'playbooks/:id/edit',
        title: `${TEXTE.playbooks.titel} · ${TEXTE.app.name}`,
        loadComponent: () =>
          import('./features/playbooks/playbook-editor').then((m) => m.PlaybookEditor),
      },
      {
        path: 'playbooks/:id/run',
        title: `${TEXTE.playbooks.titel} · ${TEXTE.app.name}`,
        loadComponent: () =>
          import('./features/playbooks/run-wizard').then((m) => m.PlaybookRunWizard),
      },
      // compose
      {
        path: 'compose',
        title: `${TEXTE.compose.seitenTitel} · ${TEXTE.app.name}`,
        loadComponent: () => import('./features/compose/compose-page').then((m) => m.ComposePage),
      },
      {
        path: 'compose/new',
        title: `${TEXTE.compose.editor.neuTitel} · ${TEXTE.app.name}`,
        loadComponent: () => import('./features/compose/stack-editor').then((m) => m.StackEditor),
      },
      {
        path: 'compose/:id',
        title: `${TEXTE.compose.seitenTitel} · ${TEXTE.app.name}`,
        loadComponent: () => import('./features/compose/stack-editor').then((m) => m.StackEditor),
      },
      // gameservers
      {
        path: 'gameservers',
        title: `${TEXTE.gameserver.seitenTitel} · ${TEXTE.app.name}`,
        loadComponent: () =>
          import('./features/gameservers/gameservers-page').then((m) => m.GameserversPage),
      },
      {
        path: 'gameservers/new',
        title: `${TEXTE.gameserver.anlegen.titel} · ${TEXTE.app.name}`,
        loadComponent: () =>
          import('./features/gameservers/gameserver-create').then((m) => m.GameserverCreate),
      },
      {
        path: 'gameservers/:id',
        title: `${TEXTE.gameserver.seitenTitel} · ${TEXTE.app.name}`,
        loadComponent: () =>
          import('./features/gameservers/gameserver-detail').then((m) => m.GameserverDetail),
      },
      // backups
      {
        path: 'backups',
        title: `${TEXTE.backups.seitenTitel} · ${TEXTE.app.name}`,
        loadComponent: () => import('./features/backups/backups-page').then((m) => m.BackupsPage),
        children: [
          {
            path: '',
            loadComponent: () => import('./features/backups/jobs-page').then((m) => m.JobsPage),
          },
          {
            path: 'ziele',
            loadComponent: () =>
              import('./features/backups/targets-page').then((m) => m.TargetsPage),
          },
          {
            path: 'verlauf',
            loadComponent: () => import('./features/backups/runs-page').then((m) => m.RunsPage),
          },
          {
            path: 'jobs/:id',
            loadComponent: () =>
              import('./features/backups/job-detail-page').then((m) => m.JobDetailPage),
          },
        ],
      },
      // accounts
      {
        path: 'servers/:id/accounts',
        title: `${TEXTE.accounts.seitenTitel} · ${TEXTE.app.name}`,
        loadComponent: () =>
          import('./features/accounts/accounts-page').then((m) => m.AccountsPage),
      },
      // ssh-keys
      {
        path: 'ssh-keys',
        title: `${TEXTE.sshKeys.seitenTitel} · ${TEXTE.app.name}`,
        loadComponent: () => import('./features/ssh-keys/ssh-keys-page').then((m) => m.SshKeysPage),
      },
      // firewall
      {
        path: 'firewall-templates',
        title: `${TEXTE.firewall.vorlagen.titel} · ${TEXTE.app.name}`,
        loadComponent: () =>
          import('./features/firewall/templates-page').then((m) => m.TemplatesPage),
      },
      {
        path: 'servers/:id/firewall',
        title: `${TEXTE.firewall.titel} · ${TEXTE.app.name}`,
        loadComponent: () =>
          import('./features/firewall/firewall-page').then((m) => m.FirewallPage),
      },
      // Before kubernetes/:id, so that `kubernetes/new` is not taken for a cluster id.
      {
        path: 'kubernetes/new',
        title: `${TEXTE.k8sProvisioning.assistent.titel} · ${TEXTE.app.name}`,
        loadComponent: () =>
          import('./features/k8s-provisioning/provision-wizard').then((m) => m.ProvisionWizard),
      },
      // kubernetes
      {
        path: 'kubernetes',
        title: `${TEXTE.kubernetes.titel} · ${TEXTE.app.name}`,
        loadComponent: () =>
          import('./features/kubernetes/k8s-cluster-list').then((m) => m.K8sClusterList),
      },
      {
        path: 'kubernetes/:id',
        title: `${TEXTE.kubernetes.titel} · ${TEXTE.app.name}`,
        loadComponent: () =>
          import('./features/kubernetes/k8s-cluster-detail').then((m) => m.K8sClusterDetail),
      },
      {
        path: 'kubernetes/:id/explorer/:group/:version/:plural/:namespace/:name',
        title: `${TEXTE.kubernetes.titel} · ${TEXTE.app.name}`,
        loadComponent: () =>
          import('./features/kubernetes/k8s-cluster-detail').then((m) => m.K8sClusterDetail),
      },
      // k8s-nodes
      {
        path: 'kubernetes/:id/nodes/:node',
        title: `${TEXTE.k8sNodes.titel} · ${TEXTE.app.name}`,
        loadComponent: () =>
          import('./features/k8s-nodes/k8s-node-page').then((m) => m.K8sNodePage),
      },
      // helm
      { path: 'helm', pathMatch: 'full', redirectTo: 'helm/charts' },
      {
        path: 'helm/repositories',
        title: `${TEXTE.helm.repositories.titel} · ${TEXTE.app.name}`,
        loadComponent: () =>
          import('./features/helm/helm-repositories-page').then((m) => m.HelmRepositoriesPage),
      },
      {
        path: 'helm/charts',
        title: `${TEXTE.helm.katalog.titel} · ${TEXTE.app.name}`,
        loadComponent: () =>
          import('./features/helm/helm-charts-page').then((m) => m.HelmChartsPage),
      },
      {
        path: 'helm/charts/:repositoryId/:chart',
        title: `${TEXTE.helm.katalog.titel} · ${TEXTE.app.name}`,
        loadComponent: () => import('./features/helm/helm-chart-page').then((m) => m.HelmChartPage),
      },
      {
        path: 'helm/install',
        title: `${TEXTE.helm.katalog.titel} · ${TEXTE.app.name}`,
        loadComponent: () =>
          import('./features/helm/helm-install-page').then((m) => m.HelmInstallPage),
      },
      // api-tokens
      {
        path: 'api-tokens',
        title: `${TEXTE.apiTokens.seitenTitel} · ${TEXTE.app.name}`,
        loadComponent: () =>
          import('./features/api-tokens/api-tokens-page').then((m) => m.ApiTokensPage),
      },
      {
        path: 'alerts',
        loadChildren: () => import('./features/alerts/alerts.routes').then((m) => m.ALERTS_ROUTES),
      },
      ...plannedRoutes,
    ],
  },
  { path: '**', redirectTo: 'servers' },
];
