import { create } from '@bufbuild/protobuf';
import { schema, validate, type Schema } from '@angular/forms/signals';
import {
  RolloutStrategySchema,
  type RolloutStrategy,
} from '../../../gen/zenitdeck/api/v1/clusters_pb';
import type { StrategyDefaults, StrategyLimits } from './rollouts-settings';
import { TEXTE } from '../../i18n/texte';

const S = TEXTE.rollouts.strategie;

/**
 * Form model of {@link RolloutStrategyForm}. Numbers are kept as the text of
 * the inputs, so an empty or half-typed value can be validated with a clear
 * message instead of turning into `NaN`.
 */
export interface RolloutStrategyModel {
  batchSize: string;
  maxFailures: string;
  pauseBetweenSeconds: string;
  requireOnline: boolean;
  /** systemd units separated by commas or blanks. */
  unitsActive: string;
  /** Empty = CPU not checked. */
  maxCpuPercent: string;
  waitSeconds: string;
}

/** The model preselected from the settings. */
export function defaultStrategyModel(defaults: StrategyDefaults): RolloutStrategyModel {
  return {
    batchSize: String(defaults.batchSize),
    maxFailures: String(defaults.maxFailures),
    pauseBetweenSeconds: String(defaults.pauseBetweenSeconds),
    requireOnline: defaults.requireOnline,
    unitsActive: '',
    maxCpuPercent: '',
    waitSeconds: String(defaults.waitSeconds),
  };
}

/** systemd unit names with a known unit type suffix. */
const UNIT_PATTERN =
  /^[A-Za-z0-9:_.\\@-]+\.(service|socket|target|timer|mount|automount|path|swap|slice|scope|device)$/;

/** Splits the units text into names, dropping empty entries. */
export function parseUnits(text: string): string[] {
  return text
    .split(/[\s,]+/)
    .map((u) => u.trim())
    .filter((u) => u !== '');
}

/** True if `unit` is a valid systemd unit name of at most `maxLength` characters. */
export function isUnitName(unit: string, maxLength: number): boolean {
  return unit.length <= maxLength && UNIT_PATTERN.test(unit) && !unit.includes('..');
}

const INTEGER = /^\d+$/;

/** Error of an integer field within [min, max]; `undefined` if valid. */
export function integerError(value: string, min: number, max: number): string | undefined {
  const text = value.trim();
  if (!INTEGER.test(text)) {
    return S.ganzzahl;
  }
  const n = Number(text);
  return n < min || n > max ? S.bereich(min, max) : undefined;
}

/** Error of the units field; `undefined` if valid. */
export function unitsError(text: string, limits: StrategyLimits): string | undefined {
  const units = parseUnits(text);
  if (units.length > limits.unitsMax) {
    return S.zuVieleUnits(limits.unitsMax);
  }
  const invalid = units.find((u) => !isUnitName(u, limits.unitMaxLength));
  return invalid === undefined ? undefined : S.unitUngueltig(invalid);
}

/** Error of the CPU limit; empty is valid (not checked). */
export function cpuError(text: string): string | undefined {
  const value = text.trim().replace(',', '.');
  if (value === '') {
    return undefined;
  }
  const n = Number(value);
  return /^\d+(\.\d+)?$/.test(value) && n >= 1 && n <= 100 ? undefined : S.prozent;
}

/** Validation of the strategy form for Signal Forms, bounded by `limits`. */
export function rolloutStrategySchema(limits: StrategyLimits): Schema<RolloutStrategyModel> {
  return schema<RolloutStrategyModel>((p) => {
    const integer = (min: number, max: number) => (ctx: { value: () => string }) => {
      const message = integerError(ctx.value(), min, max);
      return message ? { kind: 'integer', message } : undefined;
    };
    validate(p.batchSize, integer(0, limits.batchSizeMax));
    validate(p.maxFailures, integer(0, limits.maxFailuresMax));
    validate(p.pauseBetweenSeconds, integer(0, limits.pauseMaxSeconds));
    validate(p.waitSeconds, integer(0, limits.waitMaxSeconds));
    validate(p.unitsActive, ({ value }) => {
      const message = unitsError(value(), limits);
      return message ? { kind: 'units', message } : undefined;
    });
    validate(p.maxCpuPercent, ({ value }) => {
      const message = cpuError(value());
      return message ? { kind: 'cpu', message } : undefined;
    });
  });
}

/** Converts a valid model into the request message. */
export function toRolloutStrategy(model: RolloutStrategyModel): RolloutStrategy {
  const cpu = model.maxCpuPercent.trim().replace(',', '.');
  return create(RolloutStrategySchema, {
    batchSize: Number(model.batchSize.trim()),
    maxFailures: Number(model.maxFailures.trim()),
    pauseBetweenSeconds: Number(model.pauseBetweenSeconds.trim()),
    healthCheck: {
      requireOnline: model.requireOnline,
      unitsActive: parseUnits(model.unitsActive),
      maxCpuPercent: cpu === '' ? undefined : Number(cpu),
      waitSeconds: Number(model.waitSeconds.trim()),
    },
  });
}
