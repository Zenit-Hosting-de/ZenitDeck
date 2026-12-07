import { create, type MessageInitShape } from '@bufbuild/protobuf';
import { apply, schema, validate, type Schema } from '@angular/forms/signals';
import {
  RolloutActionSchema,
  RolloutStepStatus,
  RolloutTargetSchema,
  StartRolloutRequestSchema,
  type Rollout,
  type StartRolloutRequest,
} from '../../../gen/zenitdeck/api/v1/clusters_pb';
import { InstallMode, RebootPolicy } from '../../../gen/zenitdeck/api/v1/updates_pb';
import {
  integerError,
  isUnitName,
  rolloutStrategySchema,
  toRolloutStrategy,
  type RolloutStrategyModel,
} from './rollout-strategy';
import type { StartRolloutLimits, StrategyLimits } from './rollouts-settings';
import { TEXTE } from '../../i18n/texte';

const S = TEXTE.rollouts.start;

/** Action of a rollout started from the UI (reconcile is started from the drift tab). */
export type StartActionValue = 'install' | 'restart' | 'reboot';
/** Install scope of the "install updates" action. */
export type StartInstallMode = 'all' | 'security';
/** Reboot policy of the "install updates" action. */
export type StartRebootPolicy = 'never' | 'if_required' | 'always';
/** Target: the members of a cluster (optionally by role) or explicitly selected servers. */
export type StartTargetValue = 'cluster' | 'servers';

/** Form model of the "Rollout starten" dialog. */
export interface StartRolloutModel {
  /** Optional display name. */
  name: string;
  action: StartActionValue;
  installMode: StartInstallMode;
  autoremove: boolean;
  rebootPolicy: StartRebootPolicy;
  /** systemd unit of the "restart unit" action. */
  unit: string;
  /** Reboot delay in seconds as typed; 0 = agent default. */
  rebootDelaySeconds: string;
  target: StartTargetValue;
  /** Cluster roles (target "cluster"); empty = all members. */
  roles: string[];
  /** Selected server ids (target "servers"). */
  serverIds: string[];
  includeMaintenance: boolean;
  strategy: RolloutStrategyModel;
}

/** The context the request is built for. */
export interface StartRolloutContext {
  /** Cluster of the target "cluster"; empty when the dialog has no cluster. */
  readonly clusterId: string;
}

/** Bounds the dialog validates against. */
export interface StartRolloutValidationLimits {
  readonly start: StartRolloutLimits;
  readonly strategy: StrategyLimits;
}

const INSTALL_MODES: Readonly<Record<StartInstallMode, InstallMode>> = {
  all: InstallMode.ALL,
  security: InstallMode.SECURITY,
};

const REBOOT_POLICIES: Readonly<Record<StartRebootPolicy, RebootPolicy>> = {
  never: RebootPolicy.NEVER,
  if_required: RebootPolicy.IF_REQUIRED,
  always: RebootPolicy.ALWAYS,
};

/** True if the chosen action may restart servers (admin role and fresh second factor). */
export function modelRebootsServers(
  model: Pick<StartRolloutModel, 'action' | 'rebootPolicy'>,
): boolean {
  return (
    model.action === 'reboot' || (model.action === 'install' && model.rebootPolicy !== 'never')
  );
}

/** Error of the reboot delay; `undefined` if valid (0 or 5..max). */
export function rebootDelayError(value: string, max: number): string | undefined {
  const integer = integerError(value, 0, max);
  if (integer) {
    return integer;
  }
  const n = Number(value.trim());
  return n !== 0 && n < 5 ? S.verzoegerungBereich(max) : undefined;
}

/** Error of the unit to restart; `undefined` if valid. */
export function restartUnitError(value: string, maxLength: number): string | undefined {
  const unit = value.trim();
  if (unit === '') {
    return S.dienstFehlt;
  }
  return isUnitName(unit, maxLength) ? undefined : TEXTE.rollouts.strategie.unitUngueltig(unit);
}

/** Validation of the whole dialog for Signal Forms. */
export function startRolloutSchema(
  limits: StartRolloutValidationLimits,
): Schema<StartRolloutModel> {
  return schema<StartRolloutModel>((p) => {
    validate(p.name, ({ value }) => {
      const name = value().trim();
      if (name.length > limits.start.nameMaxLength) {
        return { kind: 'name', message: S.nameZuLang(limits.start.nameMaxLength) };
      }
      // eslint-disable-next-line no-control-regex
      return /[\u0000-\u001f\u007f]/.test(name)
        ? { kind: 'name', message: S.nameUngueltig }
        : undefined;
    });
    validate(p.unit, ({ value, valueOf }) => {
      if (valueOf(p.action) !== 'restart') {
        return undefined;
      }
      const message = restartUnitError(value(), limits.strategy.unitMaxLength);
      return message ? { kind: 'unit', message } : undefined;
    });
    validate(p.rebootDelaySeconds, ({ value, valueOf }) => {
      if (valueOf(p.action) !== 'reboot') {
        return undefined;
      }
      const message = rebootDelayError(value(), limits.start.rebootDelayMaxSeconds);
      return message ? { kind: 'delay', message } : undefined;
    });
    validate(p.serverIds, ({ value, valueOf }) => {
      if (valueOf(p.target) !== 'servers') {
        return undefined;
      }
      if (value().length === 0) {
        return { kind: 'servers', message: S.keineServer };
      }
      return value().length > limits.start.serversMax
        ? { kind: 'servers', message: S.zuVieleServer(limits.start.serversMax) }
        : undefined;
    });
    apply(p.strategy, rolloutStrategySchema(limits.strategy));
  });
}

/** The rollout action of a valid model. */
export function toRolloutAction(
  model: StartRolloutModel,
): MessageInitShape<typeof RolloutActionSchema>['action'] {
  switch (model.action) {
    case 'install':
      return {
        case: 'installUpdates',
        value: {
          mode: INSTALL_MODES[model.installMode],
          names: [],
          autoremove: model.autoremove,
          rebootPolicy: REBOOT_POLICIES[model.rebootPolicy],
        },
      };
    case 'restart':
      return { case: 'restartUnit', value: { unit: model.unit.trim() } };
    case 'reboot':
      return { case: 'reboot', value: { delaySeconds: Number(model.rebootDelaySeconds.trim()) } };
  }
}

/** The rollout target of a valid model. */
export function toRolloutTarget(
  model: StartRolloutModel,
  context: StartRolloutContext,
): MessageInitShape<typeof RolloutTargetSchema>['target'] {
  if (model.target === 'cluster' && context.clusterId) {
    return { case: 'cluster', value: { clusterId: context.clusterId, roles: [...model.roles] } };
  }
  return { case: 'servers', value: { serverIds: [...model.serverIds] } };
}

/** Builds StartRolloutRequest from a valid model; the plan preview sets `dryRun`. */
export function toStartRolloutRequest(
  model: StartRolloutModel,
  context: StartRolloutContext,
  dryRun: boolean,
): StartRolloutRequest {
  return create(StartRolloutRequestSchema, {
    name: model.name.trim(),
    target: { target: toRolloutTarget(model, context) },
    action: { action: toRolloutAction(model) },
    strategy: toRolloutStrategy(model.strategy),
    includeMaintenance: model.includeMaintenance,
    dryRun,
  });
}

/** A planned batch of the preview. */
export interface PlanBatch {
  /** 1-based number. */
  readonly number: number;
  readonly servers: readonly string[];
}

/** A server the plan leaves out, with the panel's reason. */
export interface PlanSkipped {
  readonly server: string;
  readonly reason: string;
}

/** The dry-run plan prepared for display. */
export interface PlanView {
  readonly batches: readonly PlanBatch[];
  readonly skipped: readonly PlanSkipped[];
  readonly servers: number;
  readonly warnings: readonly string[];
}

/** Prepares the plan StartRollout returned for `dry_run`. */
export function toPlanView(plan: Rollout): PlanView {
  const batches: PlanBatch[] = [];
  const skipped: PlanSkipped[] = [];
  let servers = 0;
  for (const batch of [...plan.batches].sort((a, b) => a.index - b.index)) {
    const names: string[] = [];
    for (const step of [...batch.steps].sort((a, b) => a.index - b.index)) {
      const name = step.serverName || step.serverId;
      if (step.status === RolloutStepStatus.SKIPPED) {
        skipped.push({ server: name, reason: step.message });
      } else {
        names.push(name);
      }
    }
    if (names.length > 0) {
      servers += names.length;
      batches.push({ number: batches.length + 1, servers: names });
    }
  }
  return { batches, skipped, servers, warnings: [...plan.warnings] };
}
