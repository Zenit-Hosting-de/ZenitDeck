import { create } from '@bufbuild/protobuf';
import {
  GetK8sClusterResponseSchema,
  K8sAgentMode,
  K8sClusterStatus,
} from '../../../gen/zenitdeck/api/v1/kubernetes_pb';
import { formatDateTime } from '../../core/format';
import {
  agentRegistered,
  agentSeenText,
  clusterStatusView,
  distributionLabel,
  kubeconfigFileName,
  kubeconfigToken,
  modeLabel,
  originLabel,
  subjectLabel,
  toBindingGroups,
  toClusterRows,
  toNodeRows,
  toTokenRows,
  tokenState,
} from './k8s-view';
import {
  defaultBindings,
  testBinding,
  testK8sCluster,
  testMembership,
  testToken,
  ts,
} from './testing';
import { TEXTE } from '../../i18n/texte';

const T = TEXTE.kubernetes;

const NOW = new Date('2026-12-07T12:00:00Z');
const LOCALE = 'de-DE';

describe('clusterStatusView', () => {
  it.each([
    [K8sClusterStatus.ONLINE, 'success', T.status.online],
    [K8sClusterStatus.DEGRADED, 'warning', T.status.degraded],
    [K8sClusterStatus.OFFLINE, 'danger', T.status.offline],
    [K8sClusterStatus.PENDING, 'info', T.status.pending],
    [K8sClusterStatus.UNSPECIFIED, 'neutral', T.status.unbekannt],
  ])('maps %s', (status, badge, text) => {
    expect(clusterStatusView(status)).toEqual({ badge, text });
  });
});

describe('labels', () => {
  it.each([
    [K8sAgentMode.FULL, T.modus.full],
    [K8sAgentMode.READONLY, T.modus.readonly],
    [K8sAgentMode.UNSPECIFIED, T.modus.unbekannt],
  ])('mode %s', (mode, text) => {
    expect(modeLabel(mode)).toBe(text);
  });

  it.each([
    ['imported', 'Importiert'],
    ['provisioned', 'Erstellt'],
    ['eks', 'eks'],
    ['', '–'],
  ])('origin %j', (origin, text) => {
    expect(originLabel(origin)).toBe(text);
  });

  it.each([
    ['rke2', 'RKE2'],
    ['other', 'Andere'],
    ['microk8s', 'microk8s'],
  ])('distribution %j', (d, text) => {
    expect(distributionLabel(d)).toBe(text);
  });
});

describe('agent', () => {
  it.each([
    ['connected', testK8sCluster(), T.verbundenJetzt],
    [
      'seen',
      testK8sCluster({ agentConnected: false, lastSeenAt: ts('2026-12-07T11:55:00Z') }),
      'vor 5 Minuten',
    ],
    ['never', testK8sCluster({ agentConnected: false, lastSeenAt: undefined }), T.nie],
  ])('last seen: %s', (_name, cluster, text) => {
    expect(agentSeenText(cluster, NOW, LOCALE)).toBe(text);
  });

  it.each([
    ['undefined', undefined, false],
    ['pending', testK8sCluster({ status: K8sClusterStatus.PENDING, agentConnected: false }), false],
    ['connected', testK8sCluster({ status: K8sClusterStatus.PENDING, agentConnected: true }), true],
    ['online', testK8sCluster({ agentConnected: false }), true],
    [
      'degraded',
      testK8sCluster({ status: K8sClusterStatus.DEGRADED, agentConnected: false }),
      true,
    ],
    ['offline', testK8sCluster({ status: K8sClusterStatus.OFFLINE, agentConnected: false }), false],
  ])('registered: %s', (_name, cluster, want) => {
    expect(agentRegistered(cluster)).toBe(want);
  });
});

describe('toClusterRows', () => {
  it('sorts attention first, then by name, and formats the columns', () => {
    const rows = toClusterRows(
      [
        testK8sCluster({ id: 'a', name: 'zeta' }),
        testK8sCluster({ id: 'b', name: 'alpha' }),
        testK8sCluster({
          id: 'c',
          name: 'beta',
          status: K8sClusterStatus.OFFLINE,
          agentConnected: false,
        }),
        testK8sCluster({
          id: 'd',
          name: 'new',
          status: K8sClusterStatus.PENDING,
          version: '',
          distribution: '',
          agentConnected: false,
          lastSeenAt: undefined,
          nodeCount: 0,
          readyNodeCount: 0,
        }),
      ],
      NOW,
      LOCALE,
    );
    expect(rows.map((r) => r.id)).toEqual(['c', 'd', 'b', 'a']);
    expect(rows[2]).toMatchObject({
      name: 'alpha',
      origin: 'Importiert',
      distribution: 'k3s',
      version: 'v1.31.2+k3s1',
      mode: T.modus.full,
      nodes: '3 von 3',
      agentSeen: T.verbundenJetzt,
    });
    expect(rows[1]).toMatchObject({ version: '–', nodes: '–', agentSeen: T.nie, agentSeenAt: '' });
  });
});

describe('toNodeRows', () => {
  it('lists linked nodes first and unlinked nodes with suggestions', () => {
    const res = create(GetK8sClusterResponseSchema, {
      cluster: testK8sCluster(),
      memberships: [
        testMembership({ serverId: 's2', serverName: 'srv-b', nodeName: 'node-b', role: 'worker' }),
        testMembership(),
      ],
      unlinkedNodes: ['node-d', 'node-c', 'node-01'],
      suggestions: [
        {
          nodeName: 'node-c',
          serverId: 's3',
          serverName: 'srv-c',
          matchedBy: 'machine_id',
          role: 'worker',
        },
      ],
    });
    const rows = toNodeRows(res, LOCALE);
    expect(rows.map((r) => r.nodeName)).toEqual(['node-01', 'node-b', 'node-c', 'node-d']);
    expect(rows[0]).toMatchObject({
      serverId: 'srv-1',
      role: 'Control Plane',
      since: formatDateTime(new Date('2026-12-02T08:00:00Z'), LOCALE),
    });
    expect(rows[1]).toMatchObject({ role: 'Worker' });
    expect(rows[2].suggestion).toEqual({
      serverId: 's3',
      serverName: 'srv-c',
      role: 'worker',
      text: T.nodes.vorschlag('srv-c', 'Machine-ID'),
    });
    expect(rows[3]).toMatchObject({ serverId: '', suggestion: undefined, role: '–' });
  });
});

describe('tokens', () => {
  it.each([
    ['active', testToken(), 'aktiv'],
    ['expired', testToken({ expiresAt: ts('2026-12-07T11:00:00Z') }), 'abgelaufen'],
    ['revoked', testToken({ revokedAt: ts('2026-12-07T10:00:00Z') }), 'widerrufen'],
    [
      'revoked and expired',
      testToken({ revokedAt: ts('2026-12-07T10:00:00Z'), expiresAt: ts('2026-12-07T11:00:00Z') }),
      'widerrufen',
    ],
  ])('state: %s', (_name, token, state) => {
    expect(tokenState(token, NOW)).toBe(state);
  });

  it('builds rows newest first', () => {
    const rows = toTokenRows(
      [
        testToken({
          id: 'old',
          name: '',
          createdAt: ts('2026-12-06T08:00:00Z'),
          revokedAt: ts('2026-12-06T09:00:00Z'),
        }),
        testToken({ lastUsedAt: ts('2026-12-07T11:00:00Z') }),
      ],
      NOW,
      LOCALE,
    );
    expect(rows.map((r) => r.id)).toEqual(['t1', 'old']);
    expect(rows[0]).toMatchObject({
      name: 'Laptop',
      lastUsed: 'vor 1 Stunde',
      expiresRelative: 'in 4 Stunden',
      revocable: true,
      status: { badge: 'success', text: T.tokens.zustand.aktiv },
    });
    expect(rows[1]).toMatchObject({
      name: T.tokens.ohneName,
      lastUsed: T.tokens.nieGenutzt,
      revocable: false,
      status: { badge: 'danger', text: T.tokens.zustand.widerrufen },
    });
  });
});

describe('bindings', () => {
  it.each([
    [{ subjectKind: 'role', subject: 'operator' }, 'Rolle Operator'],
    [{ subjectKind: 'role', subject: 'custom' }, 'Rolle custom'],
    [{ subjectKind: 'user', subject: 'ada' }, 'Benutzer ada'],
  ])('subject %j', (b, text) => {
    expect(subjectLabel(b)).toBe(text);
  });

  it('groups cluster wide first, then namespaces; roles before users, defaults first', () => {
    const groups = toBindingGroups([
      testBinding({
        id: 'u',
        subjectKind: 'user',
        subject: 'bob',
        clusterRole: 'edit',
        namespace: 'web',
      }),
      ...defaultBindings().reverse(),
      testBinding({ id: 'x', subject: 'operator', clusterRole: 'admin', namespace: 'apps' }),
      testBinding({ id: 'y', subject: 'operator', clusterRole: 'view' }),
    ]);
    expect(groups.map((g) => g.title)).toEqual([
      T.rbac.gruppeCluster,
      T.rbac.gruppeNamespace('apps'),
      T.rbac.gruppeNamespace('web'),
    ]);
    expect(groups[0].rows.map((r) => `${r.subject}:${r.clusterRole}:${r.source}`)).toEqual([
      'Rolle Admin:cluster-admin:Standard',
      'Rolle Operator:zenitdeck-operator:Standard',
      'Rolle Operator:view:Eigene',
      'Rolle Read-only:view:Standard',
    ]);
    expect(groups[2].rows[0]).toMatchObject({ id: 'u', subject: 'Benutzer bob', isDefault: false });
  });
});

describe('kubeconfig helpers', () => {
  it.each([
    ['prod', 'prod-kubeconfig.yaml'],
    ['Prod EU/1', 'prod-eu-1-kubeconfig.yaml'],
    ['../..', 'cluster-kubeconfig.yaml'],
  ])('file name of %j', (name, file) => {
    expect(kubeconfigFileName(name, '-kubeconfig.yaml')).toBe(file);
  });

  it.each([
    ['users:\n- name: ada\n  user:\n    token: zdk_abc-DEF_123\n', 'zdk_abc-DEF_123'],
    ['    token: "zdk_quoted"\n', 'zdk_quoted'],
    ['token: other\n', ''],
    ['', ''],
  ])('token of %j', (yaml, token) => {
    expect(kubeconfigToken(yaml)).toBe(token);
  });
});
