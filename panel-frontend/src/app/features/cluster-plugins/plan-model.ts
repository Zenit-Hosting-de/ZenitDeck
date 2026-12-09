import { Code, ConnectError } from '@connectrpc/connect';
import {
  PluginMemberOperation,
  type PluginPlan,
  type PluginPlanStep,
} from '../../../gen/zenitdeck/api/v1/clusterplugins_pb';
import { TEXTE } from '../../i18n/texte';

/**
 * Pure view model of the membership plan dialog (PlanMembers/ExecutePlan):
 * operation mapping, steps grouped into batches, step kinds and the agent
 * actions as readable JSON. No Angular, so everything is unit-testable.
 */

const P = TEXTE.clusterPlugins.plan;

/** What the dialog plans: servers join the cluster or members leave it. */
export type PlanOperation = 'join' | 'remove';

export function toProtoOperation(op: PlanOperation): PluginMemberOperation {
  return op === 'join' ? PluginMemberOperation.JOIN : PluginMemberOperation.REMOVE;
}

/** One step of the plan as shown in the table. */
export interface PlanStepView {
  readonly name: string;
  readonly kind: string;
  readonly kindText: string;
  /** Server id, empty for panel steps. */
  readonly serverId: string;
  /** Server name (or id if unknown); "Panel" for panel steps without server. */
  readonly server: string;
  readonly role: string;
  readonly needsSecret: boolean;
}

/** Steps of one batch; they run in parallel, the batches in order. */
export interface PlanBatchView {
  /** 1-based position of the batch. */
  readonly number: number;
  readonly steps: readonly PlanStepView[];
}

export interface PlanView {
  readonly operation: string;
  readonly operationText: string;
  readonly summary: string;
  readonly warnings: readonly string[];
  readonly destructive: boolean;
  readonly batches: readonly PlanBatchView[];
  readonly stepCount: number;
  /** True if a step needs the Proxmox VE root password. */
  readonly needsSecret: boolean;
  /** The agent actions as pretty JSON, one block per step; empty if none. */
  readonly actionsJson: string;
  readonly actionCount: number;
}

export function stepKindText(kind: string): string {
  return P.schrittArten[kind] ?? kind;
}

/** Pretty JSON of an action; invalid JSON is returned unchanged. */
export function prettyJson(json: string): string {
  try {
    return JSON.stringify(JSON.parse(json), null, 2);
  } catch {
    return json;
  }
}

function stepView(s: PluginPlanStep, names: ReadonlyMap<string, string>): PlanStepView {
  return {
    name: s.name,
    kind: s.kind,
    kindText: stepKindText(s.kind),
    serverId: s.serverId,
    server: s.serverId ? (names.get(s.serverId) ?? s.serverId) : P.panel,
    role: s.role,
    needsSecret: s.needsSecret,
  };
}

/** Builds the view of a plan; `names` maps server ids to names. */
export function planView(plan: PluginPlan, names: ReadonlyMap<string, string>): PlanView {
  const byBatch = new Map<number, PluginPlanStep[]>();
  for (const s of plan.steps) {
    const list = byBatch.get(s.batch) ?? [];
    list.push(s);
    byBatch.set(s.batch, list);
  }
  const batches = [...byBatch.entries()]
    .sort(([a], [b]) => a - b)
    .map(([, steps], i) => ({ number: i + 1, steps: steps.map((s) => stepView(s, names)) }));
  const actions = plan.steps.filter((s) => s.actionJson.trim() !== '');
  return {
    operation: plan.operation,
    operationText: P.art[plan.operation] ?? plan.operation,
    summary: plan.summary,
    warnings: plan.warnings,
    destructive: plan.destructive,
    batches,
    stepCount: plan.steps.length,
    needsSecret: plan.steps.some((s) => s.needsSecret),
    actionsJson: actions.map((s) => `// ${s.name}\n${prettyJson(s.actionJson)}`).join('\n\n'),
    actionCount: actions.length,
  };
}

/** Toggles `id` in a set and returns a new set. */
export function toggledSet(set: ReadonlySet<string>, id: string, on: boolean): ReadonlySet<string> {
  const next = new Set(set);
  if (on) {
    next.add(id);
  } else {
    next.delete(id);
  }
  return next;
}

/**
 * Why ExecutePlan refused a plan that the dialog showed: the panel plans
 * again when it executes, so the cluster may have changed in between.
 * - `destructive`: the plan became destructive (confirm_name or the role
 *   admin missing, because the shown plan did not ask for them),
 * - `secret`: a step now needs the Proxmox VE root password,
 * - `changed`: the plugin refused the new plan (quorum, preflight, membership).
 */
export type PlanStaleReason = 'destructive' | 'secret' | 'changed';

/**
 * Classifies an ExecutePlan error against the shown plan; undefined for
 * errors that a new plan would not fix (validation, permissions, a running
 * plan, network). Relies on the messages of panel/internal/clusterpluginsapi
 * (plans.go).
 */
export function planStaleReason(
  err: unknown,
  shown: Pick<PlanView, 'destructive' | 'needsSecret'>,
): PlanStaleReason | undefined {
  if (!(err instanceof ConnectError)) {
    return undefined;
  }
  const raw = err.rawMessage;
  switch (err.code) {
    case Code.FailedPrecondition:
      if (raw.startsWith('plan:')) {
        return 'changed';
      }
      return !shown.destructive && raw.includes('confirm_name') ? 'destructive' : undefined;
    case Code.PermissionDenied:
      return !shown.destructive && raw.includes('destructive plan') ? 'destructive' : undefined;
    case Code.InvalidArgument:
      return !shown.needsSecret && raw.startsWith('the plan needs ') ? 'secret' : undefined;
    default:
      return undefined;
  }
}

/** A server offered by the dialog, with its labels for the filter. */
export interface FilterableServer {
  readonly name: string;
  readonly labels?: Readonly<Record<string, string>>;
}

/**
 * True if the server matches every whitespace-separated term of `query`
 * (case-insensitive): `key=value` matches a label exactly (value as
 * prefix), any other term a part of the name, a label key or a label value.
 */
export function matchesServerFilter(server: FilterableServer, query: string): boolean {
  const labels = Object.entries(server.labels ?? {}).map(
    ([k, v]) => [k.toLowerCase(), v.toLowerCase()] as const,
  );
  const name = server.name.toLowerCase();
  return query
    .toLowerCase()
    .split(/\s+/)
    .filter((t) => t !== '')
    .every((term) => {
      const eq = term.indexOf('=');
      if (eq > 0) {
        const key = term.slice(0, eq);
        const value = term.slice(eq + 1);
        return labels.some(([k, v]) => k === key && v.startsWith(value));
      }
      return name.includes(term) || labels.some(([k, v]) => k.includes(term) || v.includes(term));
    });
}

/** Labels as sorted `key=value` texts for display. */
export function labelTexts(labels: Readonly<Record<string, string>> | undefined): string[] {
  return Object.entries(labels ?? {})
    .map(([k, v]) => (v === '' ? k : `${k}=${v}`))
    .sort((a, b) => a.localeCompare(b));
}
