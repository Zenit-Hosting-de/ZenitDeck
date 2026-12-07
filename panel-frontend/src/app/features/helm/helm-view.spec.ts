import { create } from '@bufbuild/protobuf';
import {
  HelmChangeAction,
  HelmPlanSchema,
  HelmReleaseSchema,
  HelmReleaseStatus,
  HelmRepositorySchema,
  HelmResourceChangeSchema,
} from '../../../gen/zenitdeck/api/v1/helm_pb';
import { DEFAULT_HELM_SETTINGS as S } from './helm-settings';
import {
  byteLength,
  changeActionView,
  changeTitle,
  filterReleaseRows,
  isPending,
  optionalParam,
  parseTimeout,
  planCounts,
  releaseStatusView,
  repositoryIndexView,
  repositoryUrlProblem,
  toReleaseRows,
} from './helm-view';
import { TEXTE } from '../../i18n/texte';

const T = TEXTE.helm;

describe('releaseStatusView', () => {
  it.each([
    {
      status: HelmReleaseStatus.DEPLOYED,
      text: T.status.deployed,
      badge: 'success',
      pending: false,
    },
    { status: HelmReleaseStatus.FAILED, text: T.status.failed, badge: 'danger', pending: false },
    {
      status: HelmReleaseStatus.PENDING_UPGRADE,
      text: T.status.pendingUpgrade,
      badge: 'info',
      pending: true,
    },
    {
      status: HelmReleaseStatus.UNINSTALLING,
      text: T.status.uninstalling,
      badge: 'warning',
      pending: true,
    },
    {
      status: HelmReleaseStatus.SUPERSEDED,
      text: T.status.superseded,
      badge: 'neutral',
      pending: false,
    },
    {
      status: HelmReleaseStatus.UNSPECIFIED,
      text: T.status.unbekannt,
      badge: 'neutral',
      pending: false,
    },
  ])('$status', ({ status, text, badge, pending }) => {
    expect(releaseStatusView(status)).toEqual({ text, badge });
    expect(isPending(status)).toBe(pending);
  });
});

describe('changeActionView', () => {
  it.each([
    { action: HelmChangeAction.CREATE, badge: 'success' },
    { action: HelmChangeAction.UPDATE, badge: 'warning' },
    { action: HelmChangeAction.DELETE, badge: 'danger' },
    { action: HelmChangeAction.UNSPECIFIED, badge: 'neutral' },
  ])('$action', ({ action, badge }) => {
    expect(changeActionView(action).badge).toBe(badge);
  });
});

describe('release rows', () => {
  const release = (name: string, namespace: string, status: HelmReleaseStatus) =>
    create(HelmReleaseSchema, {
      name,
      namespace,
      status,
      revision: 3,
      chart: 'nginx',
      chartVersion: '1.2.3',
    });
  const rows = toReleaseRows(
    [
      release('web', 'default', HelmReleaseStatus.DEPLOYED),
      release('api', 'default', HelmReleaseStatus.PENDING_INSTALL),
      release('db', 'data', HelmReleaseStatus.FAILED),
      release('cache', 'data', HelmReleaseStatus.DEPLOYED),
    ],
    'de-DE',
  );

  it('sorts failed, then pending, then namespace and name', () => {
    expect(rows.map((r) => r.key)).toEqual(['data/db', 'default/api', 'data/cache', 'default/web']);
    expect(rows[0].chart).toBe('nginx-1.2.3');
    expect(rows[0].updated).toBe(T.unbekannt);
  });

  it.each([
    { query: '', count: 4 },
    { query: 'DATA', count: 2 },
    { query: 'web', count: 1 },
    { query: 'nginx-1.2', count: 4 },
    { query: 'zzz', count: 0 },
  ])('filter "$query" keeps $count', ({ query, count }) => {
    expect(filterReleaseRows(rows, query)).toHaveLength(count);
  });
});

describe('repositoryIndexView', () => {
  it.each([
    { repo: { oci: true }, badge: 'neutral' },
    { repo: { indexError: 'boom' }, badge: 'danger' },
    { repo: {}, badge: 'info' },
    { repo: { indexFetchedAt: { seconds: 1_800_000_000n } }, badge: 'success' },
  ])('$repo -> $badge', ({ repo, badge }) => {
    expect(repositoryIndexView(create(HelmRepositorySchema, repo), 'de-DE').badge).toBe(badge);
  });
});

describe('repositoryUrlProblem', () => {
  const pattern = new RegExp(S.repositoryUrlPattern);
  const F = T.repositoryDialog;
  const all = { ociEnabled: true, httpAllowed: true };
  it.each([
    { url: 'https://charts.example.com', oci: false, allowed: all, expected: '' },
    { url: '  https://charts.example.com  ', oci: false, allowed: all, expected: '' },
    { url: 'ftp://charts.example.com', oci: false, allowed: all, expected: F.urlUngueltig },
    { url: 'not a url', oci: false, allowed: all, expected: F.urlUngueltig },
    {
      url: 'http://charts.local',
      oci: false,
      allowed: { ...all, httpAllowed: false },
      expected: F.httpAus,
    },
    { url: 'oci://ghcr.io/org', oci: false, allowed: all, expected: F.ociWaehlen },
    { url: 'oci://ghcr.io/org', oci: true, allowed: all, expected: '' },
    { url: 'https://ghcr.io/org', oci: true, allowed: all, expected: F.ociSchema },
    {
      url: 'oci://ghcr.io/org',
      oci: true,
      allowed: { ...all, ociEnabled: false },
      expected: F.ociAus,
    },
  ])('$url (oci $oci)', ({ url, oci, allowed, expected }) => {
    expect(repositoryUrlProblem(url, oci, pattern, allowed)).toBe(expected);
  });
});

describe('plan helpers', () => {
  const change = (action: HelmChangeAction, namespace = 'web') =>
    create(HelmResourceChangeSchema, { action, kind: 'Deployment', namespace, name: 'nginx' });

  it('counts changes by action', () => {
    const plan = create(HelmPlanSchema, {
      changes: [
        change(HelmChangeAction.CREATE),
        change(HelmChangeAction.CREATE),
        change(HelmChangeAction.UPDATE),
        change(HelmChangeAction.DELETE),
      ],
    });
    expect(planCounts(plan)).toEqual({ create: 2, update: 1, remove: 1 });
  });

  it.each([
    { namespace: 'web', expected: 'Deployment web/nginx' },
    { namespace: '', expected: 'Deployment nginx' },
  ])('titles "$namespace"', ({ namespace, expected }) => {
    expect(changeTitle(change(HelmChangeAction.CREATE, namespace))).toBe(expected);
  });
});

describe('byteLength', () => {
  it.each([
    { text: '', bytes: 0 },
    { text: 'abc', bytes: 3 },
    { text: 'ä', bytes: 2 },
  ])('"$text" is $bytes bytes', ({ text, bytes }) => {
    expect(byteLength(text)).toBe(bytes);
  });
});

describe('parseTimeout', () => {
  it.each([
    { text: '', expected: 0 },
    { text: '  ', expected: 0 },
    { text: '300', expected: 300 },
    { text: '3600', expected: 3600 },
    { text: '3601', expected: Number.NaN },
    { text: '-1', expected: Number.NaN },
    { text: '1.5', expected: Number.NaN },
    { text: '5m', expected: Number.NaN },
  ])('"$text"', ({ text, expected }) => {
    expect(parseTimeout(text, 3600)).toBe(expected);
  });
});

describe('optionalParam', () => {
  it.each([
    { value: undefined, expected: '' },
    { value: null, expected: '' },
    { value: '', expected: '' },
    { value: 'k1', expected: 'k1' },
  ])('$value', ({ value, expected }) => {
    expect(optionalParam(value)).toBe(expected);
  });
});
