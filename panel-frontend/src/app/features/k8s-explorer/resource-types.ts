import type { K8sAPIResource } from '../../../gen/zenitdeck/api/v1/k8sresources_pb';
import type { Gvr } from './k8s-explorer-api';
import type { K8sExplorerSettings } from './k8s-explorer-settings';

/** Id of the navigator group of custom resources. */
export const CUSTOM_CATEGORY = 'custom';

/** A resource type as the navigator lists it. */
export interface ResourceType {
  /** "group/resource", the key used by settings and selection. */
  readonly key: string;
  readonly gvr: Gvr;
  readonly kind: string;
  readonly namespaced: boolean;
  readonly verbs: readonly string[];
  readonly subresources: readonly string[];
  readonly shortNames: readonly string[];
  /** Label in the navigator: the kind, for custom resources with the group. */
  readonly label: string;
}

/** One group of the navigator. */
export interface ResourceCategory {
  /** Category id (settings) or {@link CUSTOM_CATEGORY}. */
  readonly id: string;
  /** API group for custom resources (sub heading); empty otherwise. */
  readonly apiGroup: string;
  readonly types: readonly ResourceType[];
}

/** "group/resource" of a GVR or API resource. */
export function typeKey(group: string, resource: string): string {
  return `${group}/${resource}`;
}

/** True if the group belongs to Kubernetes itself. */
export function isBuiltinGroup(group: string, settings: K8sExplorerSettings): boolean {
  return (
    settings.builtinGroups.includes(group) ||
    settings.builtinGroupSuffixes.some((suffix) => group.endsWith(suffix))
  );
}

/**
 * Reduces the discovery result to one entry per "group/resource" (the
 * preferred version wins), without subresources, hidden resources and
 * resources that cannot be listed.
 */
export function toResourceTypes(
  resources: readonly K8sAPIResource[],
  settings: K8sExplorerSettings,
): ResourceType[] {
  const hidden = new Set(settings.hiddenResources);
  const byKey = new Map<string, K8sAPIResource>();
  for (const r of resources) {
    if (r.resource.includes('/') || !r.verbs.includes('list')) {
      continue;
    }
    const key = typeKey(r.group, r.resource);
    if (hidden.has(key)) {
      continue;
    }
    const known = byKey.get(key);
    if (!known || (r.preferred && !known.preferred)) {
      byKey.set(key, r);
    }
  }
  return [...byKey.entries()].map(([key, r]) => ({
    key,
    gvr: { group: r.group, version: r.version, resource: r.resource },
    kind: r.kind,
    namespaced: r.namespaced,
    verbs: r.verbs,
    subresources: r.subresources,
    shortNames: r.shortNames,
    label: r.kind || r.resource,
  }));
}

/**
 * Groups the types for the navigator: the categories of the settings in
 * their order (well-known resources first, in the configured order, then
 * other built-in resources under "cluster"), then custom resources by API
 * group (alphabetical). Empty categories are left out.
 */
export function categorize(
  types: readonly ResourceType[],
  settings: K8sExplorerSettings,
): ResourceCategory[] {
  const assigned = new Map<string, string>();
  settings.categories.forEach((c) => c.resources.forEach((key) => assigned.set(key, c.id)));
  const fallback = settings.categories.some((c) => c.id === 'cluster')
    ? 'cluster'
    : (settings.categories.at(-1)?.id ?? CUSTOM_CATEGORY);

  const buckets = new Map<string, ResourceType[]>();
  const custom = new Map<string, ResourceType[]>();
  for (const t of types) {
    const category =
      assigned.get(t.key) ?? (isBuiltinGroup(t.gvr.group, settings) ? fallback : undefined);
    if (category === undefined) {
      const list = custom.get(t.gvr.group) ?? [];
      list.push(t);
      custom.set(t.gvr.group, list);
      continue;
    }
    const list = buckets.get(category) ?? [];
    list.push(t);
    buckets.set(category, list);
  }

  const out: ResourceCategory[] = [];
  for (const c of settings.categories) {
    const list = buckets.get(c.id);
    if (!list?.length) {
      continue;
    }
    const order = (t: ResourceType) => {
      const i = c.resources.indexOf(t.key);
      return i < 0 ? Number.MAX_SAFE_INTEGER : i;
    };
    list.sort((a, b) => order(a) - order(b) || a.label.localeCompare(b.label));
    out.push({ id: c.id, apiGroup: '', types: list });
  }
  for (const group of [...custom.keys()].sort()) {
    const list = custom.get(group) ?? [];
    list.sort((a, b) => a.label.localeCompare(b.label));
    out.push({ id: CUSTOM_CATEGORY, apiGroup: group, types: list });
  }
  return out;
}

/** Filters the categories by kind, resource name, short name or group (case-insensitive). */
export function filterCategories(
  categories: readonly ResourceCategory[],
  query: string,
): ResourceCategory[] {
  const q = query.trim().toLowerCase();
  if (!q) {
    return [...categories];
  }
  return categories
    .map((c) => ({
      ...c,
      types: c.types.filter(
        (t) =>
          t.label.toLowerCase().includes(q) ||
          t.gvr.resource.includes(q) ||
          t.gvr.group.includes(q) ||
          t.shortNames.some((s) => s.toLowerCase() === q),
      ),
    }))
    .filter((c) => c.types.length > 0);
}

/** True if the type supports the verb ("delete", "patch", "watch", ...). */
export function can(type: ResourceType, verb: string): boolean {
  return type.verbs.includes(verb);
}

/** True if the type has the scale subresource. */
export function canScale(type: ResourceType): boolean {
  return type.subresources.includes('scale');
}

/** True if "Neu starten" applies (configured workloads). */
export function canRestart(type: ResourceType, settings: K8sExplorerSettings): boolean {
  return settings.restartable.includes(type.key);
}

/** True for core/v1 pods. */
export function isPod(type: Pick<ResourceType, 'key'>): boolean {
  return type.key === '/pods';
}

/** True for core/v1 secrets. */
export function isSecret(type: Pick<ResourceType, 'key'>): boolean {
  return type.key === '/secrets';
}

/** True for core/v1 namespaces (deletion needs a fresh second factor). */
export function isNamespace(type: Pick<ResourceType, 'key'>): boolean {
  return type.key === '/namespaces';
}

/** True if the panel refuses WatchResources for the type; the table polls it. */
export function isUnwatchable(type: ResourceType, settings: K8sExplorerSettings): boolean {
  return settings.unwatchable.includes(type.key) || !can(type, 'watch');
}
