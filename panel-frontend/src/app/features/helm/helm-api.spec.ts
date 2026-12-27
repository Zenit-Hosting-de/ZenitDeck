import { TestBed } from '@angular/core/testing';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import {
  HelmChangeAction,
  HelmReleaseStatus,
  HelmService,
} from '../../../gen/zenitdeck/api/v1/helm_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import {
  HelmApi,
  type ApplyOptions,
  type InstallInput,
  type ReleaseRef,
  type UpgradeInput,
} from './helm-api';

describe('HelmApi', () => {
  const calls: { method: string; req: unknown; signal?: AbortSignal }[] = [];
  let waitAbort: ((signal: AbortSignal) => Promise<void>) | undefined;

  const ref: ReleaseRef = { clusterId: 'k1', namespace: 'apps', name: 'web' };
  const installInput: InstallInput = {
    clusterId: 'k1',
    namespace: 'apps',
    releaseName: 'web',
    chart: { repositoryId: 'r1', chart: 'nginx', version: '15.0.0' },
    valuesYaml: 'replicaCount: 2\n',
    createNamespace: true,
  };
  const upgradeInput: UpgradeInput = {
    clusterId: 'k1',
    namespace: 'apps',
    releaseName: 'web',
    chart: { repositoryId: 'r1', chart: 'nginx', version: '16.0.0' },
    valuesYaml: 'replicaCount: 3\n',
  };
  const applyOptions: ApplyOptions = { wait: true, atomic: true, timeoutSeconds: 120 };

  beforeEach(() => {
    calls.length = 0;
    waitAbort = undefined;
    const transport = createRouterTransport((router) =>
      router.service(HelmService, {
        listRepositories: async (req, ctx) => {
          calls.push({ method: 'listRepositories', req, signal: ctx.signal });
          if (waitAbort) await waitAbort(ctx.signal);
          return { repositories: [{ id: 'r1', name: 'bitnami' }], ociEnabled: true };
        },
        addRepository: (req) => {
          calls.push({ method: 'addRepository', req });
          return { repository: { id: 'r2', name: req.name, url: req.url, oci: req.oci } };
        },
        updateRepository: (req) => {
          calls.push({ method: 'updateRepository', req });
          return {
            repository: { id: req.id, name: req.name, url: req.url },
            credentialsDropped: req.clearCredentials,
          };
        },
        deleteRepository: (req) => {
          calls.push({ method: 'deleteRepository', req });
          return {};
        },
        refreshRepository: (req) => {
          calls.push({ method: 'refreshRepository', req });
          return { jobId: 'job-refresh' };
        },
        searchCharts: async (req, ctx) => {
          calls.push({ method: 'searchCharts', req, signal: ctx.signal });
          if (waitAbort) await waitAbort(ctx.signal);
          return { charts: [{ repositoryId: 'r1', name: 'nginx' }], truncated: true };
        },
        getChart: async (req, ctx) => {
          calls.push({ method: 'getChart', req, signal: ctx.signal });
          if (waitAbort) await waitAbort(ctx.signal);
          return { version: '15.0.0', valuesYaml: 'replicaCount: 1\n' };
        },
        listReleases: async (req, ctx) => {
          calls.push({ method: 'listReleases', req, signal: ctx.signal });
          if (waitAbort) await waitAbort(ctx.signal);
          return {
            releases: [{ name: 'web', namespace: 'apps', status: HelmReleaseStatus.DEPLOYED }],
          };
        },
        getRelease: async (req, ctx) => {
          calls.push({ method: 'getRelease', req, signal: ctx.signal });
          if (waitAbort) await waitAbort(ctx.signal);
          return {
            release: { name: req.name, namespace: req.namespace, status: HelmReleaseStatus.DEPLOYED },
            valuesYaml: req.includeValues ? 'replicaCount: 2\n' : '',
          };
        },
        planInstall: (req) => {
          calls.push({ method: 'planInstall', req });
          return {
            planDigest: 'sha256:inst',
            chartVersion: req.chart?.version ?? '',
            changes: [{ action: HelmChangeAction.CREATE, kind: 'Deployment', name: 'web' }],
          };
        },
        planUpgrade: (req) => {
          calls.push({ method: 'planUpgrade', req });
          return { planDigest: 'sha256:upg', chartVersion: req.chart?.version ?? '' };
        },
        installRelease: (req) => {
          calls.push({ method: 'installRelease', req });
          return { jobId: 'job-install' };
        },
        upgradeRelease: (req) => {
          calls.push({ method: 'upgradeRelease', req });
          return { jobId: 'job-upgrade' };
        },
        rollbackRelease: (req) => {
          calls.push({ method: 'rollbackRelease', req });
          return { jobId: 'job-rollback' };
        },
        uninstallRelease: (req) => {
          calls.push({ method: 'uninstallRelease', req });
          return { jobId: 'job-uninstall' };
        },
      }),
    );
    TestBed.configureTestingModule({
      providers: [{ provide: CONNECT_TRANSPORT, useValue: transport }],
    });
  });

  afterEach(() => TestBed.resetTestingModule());

  it('wraps repository RPCs and copies optional credentials', async () => {
    const api = TestBed.inject(HelmApi);
    const listRes = await api.listRepositories();
    expect(listRes.ociEnabled).toBe(true);
    expect(listRes.repositories[0].id).toBe('r1');

    const addedNoCreds = await api.addRepository('stable', 'https://charts.example.com', false);
    expect(addedNoCreds.repository?.id).toBe('r2');

    const addedWithCreds = await api.addRepository('priv', 'oci://ghcr.io/org', true, {
      username: 'bot',
      password: 'secret',
    });
    expect(addedWithCreds.repository?.oci).toBe(true);

    const updated = await api.updateRepository(
      'r1',
      'bitnami',
      'https://charts.bitnami.com/bitnami',
      { username: 'u', password: 'p' },
      false,
    );
    expect(updated.credentialsDropped).toBe(false);

    const cleared = await api.updateRepository('r1', 'bitnami', 'https://x.test', undefined, true);
    expect(cleared.credentialsDropped).toBe(true);

    await api.deleteRepository('r1', 'bitnami');
    expect(await api.refreshRepository('r1')).toBe('job-refresh');

    expect(calls.map((c) => c.method)).toEqual([
      'listRepositories',
      'addRepository',
      'addRepository',
      'updateRepository',
      'updateRepository',
      'deleteRepository',
      'refreshRepository',
    ]);
    expect(calls[1].req).toMatchObject({
      name: 'stable',
      url: 'https://charts.example.com',
      oci: false,
    });
    expect((calls[1].req as { credentials?: unknown }).credentials).toBeUndefined();
    expect(calls[2].req).toMatchObject({
      name: 'priv',
      url: 'oci://ghcr.io/org',
      oci: true,
      credentials: { username: 'bot', password: 'secret' },
    });
    expect(calls[3].req).toMatchObject({
      id: 'r1',
      credentials: { username: 'u', password: 'p' },
      clearCredentials: false,
    });
    expect(calls[4].req).toMatchObject({
      id: 'r1',
      clearCredentials: true,
    });
    expect((calls[4].req as { credentials?: unknown }).credentials).toBeUndefined();
    expect(calls[5].req).toMatchObject({ id: 'r1', confirmName: 'bitnami' });
    expect(calls[6].req).toMatchObject({ id: 'r1' });
  });

  it('wraps chart and release read RPCs including includeValues', async () => {
    const api = TestBed.inject(HelmApi);
    const search = await api.searchCharts('nginx', 'r1', true, 50);
    expect(search.truncated).toBe(true);

    const chart = await api.getChart({ repositoryId: 'r1', chart: 'nginx', version: '15.0.0' });
    expect(chart.version).toBe('15.0.0');

    const releases = await api.listReleases('k1', 'apps', true);
    expect(releases.releases).toHaveLength(1);

    const metaOnly = await api.getRelease(ref, 0, false);
    expect(metaOnly.valuesYaml).toBe('');

    const withValues = await api.getRelease(ref, 3, true);
    expect(withValues.valuesYaml).toBe('replicaCount: 2\n');

    expect(calls[0].req).toMatchObject({
      query: 'nginx',
      repositoryId: 'r1',
      includeDeprecated: true,
      limit: 50,
    });
    expect(calls[1].req).toMatchObject({ repositoryId: 'r1', chart: 'nginx', version: '15.0.0' });
    expect(calls[2].req).toMatchObject({ clusterId: 'k1', namespace: 'apps', allStates: true });
    expect(calls[3].req).toMatchObject({
      clusterId: 'k1',
      namespace: 'apps',
      name: 'web',
      revision: 0,
      includeValues: false,
    });
    expect(calls[4].req).toMatchObject({
      clusterId: 'k1',
      namespace: 'apps',
      name: 'web',
      revision: 3,
      includeValues: true,
    });
  });

  it('wraps plan, install, upgrade, rollback and uninstall RPCs and returns jobId', async () => {
    const api = TestBed.inject(HelmApi);
    const pi = await api.planInstall(installInput);
    expect(pi.planDigest).toBe('sha256:inst');

    const pu = await api.planUpgrade(upgradeInput);
    expect(pu.planDigest).toBe('sha256:upg');

    expect(await api.install(installInput, pi.planDigest, applyOptions)).toBe('job-install');
    expect(await api.upgrade(upgradeInput, pu.planDigest, applyOptions)).toBe('job-upgrade');
    expect(await api.rollback(ref, 2, applyOptions)).toBe('job-rollback');
    expect(await api.uninstall(ref, 'web', true, 180)).toBe('job-uninstall');

    expect(calls[0].req).toMatchObject({
      clusterId: 'k1',
      namespace: 'apps',
      releaseName: 'web',
      chart: { repositoryId: 'r1', chart: 'nginx', version: '15.0.0' },
      valuesYaml: 'replicaCount: 2\n',
      createNamespace: true,
    });
    expect(calls[1].req).toMatchObject({
      clusterId: 'k1',
      namespace: 'apps',
      releaseName: 'web',
      chart: { repositoryId: 'r1', chart: 'nginx', version: '16.0.0' },
      valuesYaml: 'replicaCount: 3\n',
    });
    expect(calls[2].req).toMatchObject({
      plan: installInput,
      planDigest: 'sha256:inst',
      options: applyOptions,
    });
    expect(calls[3].req).toMatchObject({
      plan: upgradeInput,
      planDigest: 'sha256:upg',
      options: applyOptions,
    });
    expect(calls[4].req).toMatchObject({
      clusterId: 'k1',
      namespace: 'apps',
      name: 'web',
      revision: 2,
      options: applyOptions,
    });
    expect(calls[5].req).toMatchObject({
      clusterId: 'k1',
      namespace: 'apps',
      name: 'web',
      confirmName: 'web',
      keepHistory: true,
      timeoutSeconds: 180,
    });
  });

  it.each([
    {
      name: 'listRepositories',
      invoke: (api: HelmApi, s: AbortSignal) => api.listRepositories(s),
    },
    {
      name: 'searchCharts',
      invoke: (api: HelmApi, s: AbortSignal) => api.searchCharts('q', '', false, 10, s),
    },
    {
      name: 'getChart',
      invoke: (api: HelmApi, s: AbortSignal) =>
        api.getChart({ repositoryId: 'r1', chart: 'nginx', version: '' }, s),
    },
    {
      name: 'listReleases',
      invoke: (api: HelmApi, s: AbortSignal) => api.listReleases('k1', '', false, s),
    },
    {
      name: 'getRelease',
      invoke: (api: HelmApi, s: AbortSignal) => api.getRelease(ref, 0, false, s),
    },
  ])('forwards AbortSignal for $name', async ({ name, invoke }) => {
    const api = TestBed.inject(HelmApi);
    let sawAbort = false;
    waitAbort = (signal) =>
      new Promise<void>((_resolve, reject) => {
        signal.addEventListener('abort', () => {
          sawAbort = true;
          reject(new ConnectError('aborted', Code.Canceled));
        });
      });

    const controller = new AbortController();
    const pending = invoke(api, controller.signal);
    await new Promise((r) => setTimeout(r, 0));
    controller.abort();

    await expect(pending).rejects.toThrow();
    expect(calls).toHaveLength(1);
    expect(calls[0].method).toBe(name);
    expect(sawAbort).toBe(true);
  });
});
