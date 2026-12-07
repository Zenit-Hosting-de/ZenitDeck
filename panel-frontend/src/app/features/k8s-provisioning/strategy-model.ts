import type { UpgradeStrategyInput } from './provisioning-api';
import type { UpgradeSettings } from './k8s-provisioning-settings';
import { TEXTE } from '../../i18n/texte';

/** Form values of the upgrade strategy (text, as typed). */
export interface StrategyModel {
  readonly batchSize: string;
  readonly maxFailures: string;
  readonly pauseBetweenSeconds: string;
  readonly healthWaitSeconds: string;
}

/** Errors per field ('' = fine). */
export type StrategyErrors = Readonly<Record<keyof StrategyModel, string>>;

/** Defaults of the form from the settings. */
export function defaultStrategy(s: UpgradeSettings): StrategyModel {
  return {
    batchSize: String(s.defaultBatchSize),
    maxFailures: String(s.defaultMaxFailures),
    pauseBetweenSeconds: String(s.defaultPauseSeconds),
    healthWaitSeconds: '0',
  };
}

function intError(text: string, min: number, max: number): string {
  const t = text.trim();
  if (!/^\d+$/.test(t) || Number(t) < min || Number(t) > max) {
    return TEXTE.k8sProvisioning.upgrade.zahlFehler(min, max);
  }
  return '';
}

/** Validates the strategy against the limits of the settings. */
export function strategyErrors(m: StrategyModel, s: UpgradeSettings): StrategyErrors {
  return {
    batchSize: intError(m.batchSize, 1, s.batchSizeMax),
    maxFailures: intError(m.maxFailures, 0, s.maxFailuresMax),
    pauseBetweenSeconds: intError(m.pauseBetweenSeconds, 0, s.pauseMaxSeconds),
    healthWaitSeconds: intError(m.healthWaitSeconds, 0, s.healthWaitMaxSeconds),
  };
}

/** True if no field has an error. */
export function strategyValid(e: StrategyErrors): boolean {
  return Object.values(e).every((v) => v === '');
}

/** The request values of a valid model. */
export function toStrategyInput(m: StrategyModel): UpgradeStrategyInput {
  return {
    batchSize: Number(m.batchSize.trim()),
    maxFailures: Number(m.maxFailures.trim()),
    pauseBetweenSeconds: Number(m.pauseBetweenSeconds.trim()),
    healthWaitSeconds: Number(m.healthWaitSeconds.trim()),
  };
}
