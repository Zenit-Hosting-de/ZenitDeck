import { DEFAULT_K8S_EXPLORER_SETTINGS as S } from './k8s-explorer-settings';
import {
  CUSTOM_CATEGORY,
  canRestart,
  canScale,
  categorize,
  filterCategories,
  isBuiltinGroup,
  isUnwatchable,
  toResourceTypes,
} from './resource-types';
import { discovery } from './testing';

describe('toResourceTypes', () => {
  const types = toResourceTypes(discovery(), S);
  const keys = types.map((t) => t.key);

  it('drops subresources, unlistable and hidden resources', () => {
    expect(keys).not.toContain('/pods/log');
    expect(keys).not.toContain('/bindings');
  });

  it('keeps one entry per group/resource with the preferred version', () => {
    const deployments = types.filter((t) => t.key === 'apps/deployments');
    expect(deployments).toHaveLength(1);
    expect(deployments[0].gvr.version).toBe('v1');
  });
});

describe('categorize', () => {
  const categories = categorize(toResourceTypes(discovery(), S), S);
  const byId = (id: string, group = '') =>
    categories.find((c) => c.id === id && c.apiGroup === group)?.types.map((t) => t.key);

  it.each([
    { id: 'workloads', expected: ['/pods', 'apps/deployments'] },
    { id: 'network', expected: ['networking.k8s.io/ingresses'] },
    { id: 'config', expected: ['/configmaps', '/secrets'] },
    // Unlisted built-in resources fall back to "cluster", after the listed ones.
    { id: 'cluster', expected: ['/namespaces', 'coordination.k8s.io/leases'] },
  ])('puts $expected into $id in configured order', ({ id, expected }) => {
    expect(byId(id)).toEqual(expected);
  });

  it('groups custom resources by API group, last', () => {
    expect(byId(CUSTOM_CATEGORY, 'cert-manager.io')).toEqual(['cert-manager.io/certificates']);
    expect(categories.at(-1)?.id).toBe(CUSTOM_CATEGORY);
  });

  it('leaves out empty categories', () => {
    expect(categories.find((c) => c.id === 'storage')).toBeUndefined();
  });
});

describe('filterCategories', () => {
  const categories = categorize(toResourceTypes(discovery(), S), S);
  it.each([
    { query: '', count: 8 },
    { query: 'deploy', count: 1 },
    { query: 'cert', count: 1 },
    { query: 'networking', count: 1 },
    { query: 'nothing-like-this', count: 0 },
  ])('"$query" keeps $count types', ({ query, count }) => {
    const n = filterCategories(categories, query).reduce((a, c) => a + c.types.length, 0);
    expect(n).toBe(count);
  });
});

describe('capabilities', () => {
  const types = toResourceTypes(discovery(), S);
  const t = (key: string) => types.find((x) => x.key === key)!;
  it.each([
    { key: 'apps/deployments', scale: true, restart: true, unwatchable: false },
    { key: '/pods', scale: false, restart: false, unwatchable: false },
    { key: '/secrets', scale: false, restart: false, unwatchable: true },
  ])('$key', ({ key, scale, restart, unwatchable }) => {
    expect(canScale(t(key))).toBe(scale);
    expect(canRestart(t(key), S)).toBe(restart);
    expect(isUnwatchable(t(key), S)).toBe(unwatchable);
  });

  it.each([
    { group: '', builtin: true },
    { group: 'apps', builtin: true },
    { group: 'storage.k8s.io', builtin: true },
    { group: 'cert-manager.io', builtin: false },
    { group: 'monitoring.coreos.com', builtin: false },
  ])('group "$group" built in: $builtin', ({ group, builtin }) => {
    expect(isBuiltinGroup(group, S)).toBe(builtin);
  });
});
