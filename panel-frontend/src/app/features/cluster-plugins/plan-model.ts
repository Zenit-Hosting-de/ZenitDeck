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
