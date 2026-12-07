import { ConnectFailure, ConnectStream, type ConnectHandler } from './connect-mock';
import {
  kubernetesHandlers,
  newKubernetesCalls,
  type KubernetesMockOptions,
} from './kubernetes-mock';

/**
 * Mock data and handlers for the e2e tests of Helm (HelmService), on top of
 * the Kubernetes mock (auth, servers, KubernetesService with cluster k1
 * "prod") and the job stream of UpdateService (JobProgress). Messages are
 * in the proto3 JSON form (enums as names, 64-bit integers as strings).
 * Repository changes and uninstalls change the state of the mock.
 */

const created = '2026-12-01T08:00:00Z';

/** Requests the Helm handlers received, for assertions. */
export interface HelmCalls {
  added: Record<string, unknown>[];
  deleted: Record<string, unknown>[];
  refreshed: string[];
  searches: Record<string, unknown>[];
  plans: Record<string, unknown>[];
  installs: Record<string, unknown>[];
  uninstalls: Record<string, unknown>[];
  rollbacks: Record<string, unknown>[];
  valuesRequested: number;
}

export function newHelmCalls(): HelmCalls {
  return {
    added: [],
    deleted: [],
    refreshed: [],
    searches: [],
    plans: [],
    installs: [],
    uninstalls: [],
    rollbacks: [],
    valuesRequested: 0,
  };
}

const CHARTS = [
  {
    repositoryId: 'r1',
    repositoryName: 'bitnami',
    name: 'nginx',
    version: '15.0.0',
    appVersion: '1.25.3',
    description: 'NGINX Open Source is a web server',
    keywords: ['web', 'http'],
  },
  {
    repositoryId: 'r1',
    repositoryName: 'bitnami',
    name: 'postgresql',
    version: '13.2.1',
    appVersion: '16.1.0',
    description: 'PostgreSQL is an object-relational database',
    keywords: ['database'],
  },
];

function jobEvents(jobId: string) {
  const at = (s: number) => new Date(Date.now() - 10_000 + s * 1000).toISOString();
  return [
    { jobId, seq: '1', time: at(0), kind: 'JOB_EVENT_KIND_STATE', state: 'JOB_STATE_RUNNING' },
    {
      jobId,
      seq: '2',
      time: at(1),
      kind: 'JOB_EVENT_KIND_LOG',
      state: 'JOB_STATE_RUNNING',
      message: 'creating 3 resource(s)',
    },
    {
      jobId,
      seq: '3',
      time: at(2),
      kind: 'JOB_EVENT_KIND_STATE',
      state: 'JOB_STATE_SUCCEEDED',
      resultJson: '{}',
    },
  ];
}

export function helmHandlers(
  calls: HelmCalls,
  opts: KubernetesMockOptions = {},
): Record<string, ConnectHandler> {
  let repositories: Record<string, unknown>[] = [
    {
      id: 'r1',
      name: 'bitnami',
      url: 'https://charts.bitnami.com/bitnami',
      oci: false,
      hasCredentials: false,
      chartCount: 2,
      versionCount: 14,
      createdAt: created,
      indexFetchedAt: '2026-12-07T06:00:00Z',
    },
  ];
  let releases: Record<string, unknown>[] = [
    {
      name: 'web',
      namespace: 'default',
      revision: 3,
      status: 'HELM_RELEASE_STATUS_DEPLOYED',
      chart: 'nginx',
      chartVersion: '15.0.0',
      appVersion: '1.25.3',
      firstDeployedAt: created,
      lastDeployedAt: '2026-12-06T10:00:00Z',
      description: 'Upgrade complete',
    },
    {
      name: 'db',
      namespace: 'data',
      revision: 1,
      status: 'HELM_RELEASE_STATUS_FAILED',
      chart: 'postgresql',
      chartVersion: '13.2.1',
      appVersion: '16.1.0',
      firstDeployedAt: created,
      description: 'Release "db" failed: timed out waiting for the condition',
    },
  ];
  const jobKinds: Record<string, string> = {};
  let jobs = 0;
  const job = (kind: string) => {
    const id = `job-${++jobs}`;
    jobKinds[id] = kind;
    return { jobId: id };
  };

  return {
    ...kubernetesHandlers(newKubernetesCalls(), { requireFreshMfa: false, ...opts }),

    'HelmService/ListRepositories': () => ({ repositories, ociEnabled: true, httpAllowed: false }),
    'HelmService/AddRepository': (body) => {
      const req = body as { name: string; url: string; oci?: boolean };
      calls.added.push(req as unknown as Record<string, unknown>);
      const repository = {
        id: `r${repositories.length + 1}`,
        name: req.name,
        url: req.url,
        oci: !!req.oci,
        hasCredentials: false,
        createdAt: created,
      };
      repositories = [...repositories, repository];
      return { repository, ...(req.oci ? {} : job('helm.index_refresh')) };
    },
    'HelmService/DeleteRepository': (body) => {
      const req = body as { id: string; confirmName: string };
      calls.deleted.push(req as unknown as Record<string, unknown>);
      repositories = repositories.filter((r) => r['id'] !== req.id);
      return {};
    },
    'HelmService/RefreshRepository': (body) => {
      calls.refreshed.push((body as { id: string }).id);
      return job('helm.index_refresh');
    },
    'HelmService/SearchCharts': (body) => {
      const req = body as { query?: string };
      calls.searches.push(req as unknown as Record<string, unknown>);
      const q = (req.query ?? '').toLowerCase();
      return {
        charts: CHARTS.filter(
          (c) => !q || c.name.includes(q) || c.description.toLowerCase().includes(q),
        ),
      };
    },
    'HelmService/GetChart': (body) => {
      const req = body as { chart: string; version?: string };
      const chart = CHARTS.find((c) => c.name === req.chart);
      if (!chart) {
        return new ConnectFailure('not_found', 'chart not found', 404);
      }
      return {
        chart,
        versions: [
          {
            version: chart.version,
            appVersion: chart.appVersion,
            createdAt: '2026-11-20T00:00:00Z',
          },
          { version: '14.2.0', appVersion: '1.25.2', createdAt: '2026-10-01T00:00:00Z' },
        ],
        version: req.version || chart.version,
        appVersion: chart.appVersion,
        home: 'https://example.org/nginx',
        type: 'application',
        valuesYaml: 'replicaCount: 1\nservice:\n  type: ClusterIP\n',
        readme: '# NGINX\n\nThis chart bootstraps an NGINX deployment.\n',
      };
    },
    'HelmService/ListReleases': () => ({ releases }),
    'HelmService/GetRelease': (body) => {
      const req = body as { namespace: string; name: string; includeValues?: boolean };
      const release = releases.find(
        (r) => r['name'] === req.name && r['namespace'] === req.namespace,
      );
      if (!release) {
        return new ConnectFailure('not_found', 'release not found', 404);
      }
      if (req.includeValues) {
        calls.valuesRequested++;
      }
      return {
        release,
        manifest: '---\napiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: web-nginx\n',
        notes: 'NGINX can be accessed through the service web-nginx.',
        history: [
          {
            revision: 3,
            status: 'HELM_RELEASE_STATUS_DEPLOYED',
            chart: 'nginx',
            chartVersion: '15.0.0',
            updatedAt: '2026-12-06T10:00:00Z',
            description: 'Upgrade complete',
          },
          {
            revision: 2,
            status: 'HELM_RELEASE_STATUS_SUPERSEDED',
            chart: 'nginx',
            chartVersion: '14.2.0',
            updatedAt: '2026-12-03T10:00:00Z',
            description: 'Upgrade complete',
          },
          {
            revision: 1,
            status: 'HELM_RELEASE_STATUS_SUPERSEDED',
            chart: 'nginx',
            chartVersion: '14.2.0',
            updatedAt: created,
            description: 'Install complete',
          },
        ],
        valuesKeys: ['replicaCount', 'service.type'],
        valuesYaml: req.includeValues ? 'replicaCount: 2\nservice:\n  type: LoadBalancer\n' : '',
        repositoryId: 'r1',
      };
    },
    'HelmService/PlanInstall': (body) => {
      calls.plans.push(body as Record<string, unknown>);
      return {
        planDigest: 'sha256:plan-1',
        chartVersion: '15.0.0',
        changes: [
          {
            action: 'HELM_CHANGE_ACTION_CREATE',
            apiVersion: 'apps/v1',
            kind: 'Deployment',
            namespace: 'default',
            name: 'nginx',
            diff: '+kind: Deployment\n+metadata:\n+  name: nginx\n',
          },
          {
            action: 'HELM_CHANGE_ACTION_CREATE',
            apiVersion: 'v1',
            kind: 'Service',
            namespace: 'default',
            name: 'nginx',
            diff: '+kind: Service\n',
          },
        ],
        manifest: '---\nkind: Deployment\n---\nkind: Service\n',
        notes: 'Thanks for installing nginx.',
        valuesSha256: 'e3b0c442',
      };
    },
    'HelmService/InstallRelease': (body) => {
      calls.installs.push(body as Record<string, unknown>);
      return job('helm.install');
    },
    'HelmService/RollbackRelease': (body) => {
      calls.rollbacks.push(body as Record<string, unknown>);
      return job('helm.rollback');
    },
    'HelmService/UninstallRelease': (body) => {
      const req = body as { namespace: string; name: string };
      calls.uninstalls.push(req as unknown as Record<string, unknown>);
      releases = releases.filter(
        (r) => !(r['name'] === req.name && r['namespace'] === req.namespace),
      );
      return job('helm.uninstall');
    },

    'UpdateService/GetJob': (body) => {
      const id = (body as { jobId: string }).jobId;
      return {
        job: {
          id,
          kind: jobKinds[id] ?? 'helm.install',
          state: 'JOB_STATE_RUNNING',
          targetKind: 'cluster',
          targetId: 'k1',
          createdBy: 'admin',
          createdAt: new Date().toISOString(),
          percent: -1,
        },
      };
    },
    'UpdateService/WatchJob': (body) =>
      new ConnectStream(jobEvents((body as { jobId: string }).jobId)),
  };
}
