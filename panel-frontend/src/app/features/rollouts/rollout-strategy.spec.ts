import { Injector, signal } from '@angular/core';
import { TestBed } from '@angular/core/testing';
import { apply, form } from '@angular/forms/signals';
import {
  cpuError,
  defaultStrategyModel,
  integerError,
  isUnitName,
  parseUnits,
  rolloutStrategySchema,
  toRolloutStrategy,
  unitsError,
  type RolloutStrategyModel,
} from './rollout-strategy';
import { DEFAULT_ROLLOUTS_SETTINGS } from './rollouts-settings';
import { TEXTE } from '../../i18n/texte';

const S = TEXTE.rollouts.strategie;
const LIMITS = DEFAULT_ROLLOUTS_SETTINGS.strategy.limits;

describe('strategy validation', () => {
  it.each([
    ['5', 0, 10, undefined],
    [' 0 ', 0, 10, undefined],
    ['', 0, 10, S.ganzzahl],
    ['1.5', 0, 10, S.ganzzahl],
    ['-1', 0, 10, S.ganzzahl],
    ['11', 0, 10, S.bereich(0, 10)],
  ])('integerError(%j)', (value, min, max, want) => {
    expect(integerError(value, min, max)).toBe(want);
  });

  it.each([
    ['', undefined],
    ['80', undefined],
    ['12,5', undefined],
    ['0', S.prozent],
    ['101', S.prozent],
    ['abc', S.prozent],
  ])('cpuError(%j)', (value, want) => {
    expect(cpuError(value)).toBe(want);
  });

  it.each([
    ['nginx.service', true],
    ['docker.socket', true],
    ['getty@tty1.service', true],
    ['nginx', false],
    ['../etc.service', false],
    ['rm -rf.service', false],
  ])('isUnitName(%j)', (unit, want) => {
    expect(isUnitName(unit, 256)).toBe(want);
  });

  it('parses and validates units', () => {
    expect(parseUnits(' nginx.service, docker.socket  cron.service ')).toEqual([
      'nginx.service',
      'docker.socket',
      'cron.service',
    ]);
    expect(unitsError('nginx.service bad', LIMITS)).toBe(S.unitUngueltig('bad'));
    expect(unitsError('a.service b.service', { ...LIMITS, unitsMax: 1 })).toBe(S.zuVieleUnits(1));
    expect(unitsError('', LIMITS)).toBeUndefined();
  });
});

describe('toRolloutStrategy', () => {
  it('converts the model', () => {
    const s = toRolloutStrategy({
      batchSize: '3',
      maxFailures: '1',
      pauseBetweenSeconds: '30',
      requireOnline: true,
      unitsActive: 'nginx.service',
      maxCpuPercent: '85,5',
      waitSeconds: '120',
    });
    expect(s.batchSize).toBe(3);
    expect(s.maxFailures).toBe(1);
    expect(s.pauseBetweenSeconds).toBe(30);
    expect(s.healthCheck).toMatchObject({
      requireOnline: true,
      unitsActive: ['nginx.service'],
      maxCpuPercent: 85.5,
      waitSeconds: 120,
    });
  });

  it('leaves the CPU limit unset when empty', () => {
    const s = toRolloutStrategy(defaultStrategyModel(DEFAULT_ROLLOUTS_SETTINGS.strategy.defaults));
    expect(s.healthCheck?.maxCpuPercent).toBeUndefined();
    expect(s.batchSize).toBe(DEFAULT_ROLLOUTS_SETTINGS.strategy.defaults.batchSize);
  });
});

describe('rolloutStrategySchema', () => {
  it('marks invalid fields', () => {
    const injector = TestBed.inject(Injector);
    const model = signal<{ strategy: RolloutStrategyModel }>({
      strategy: {
        ...defaultStrategyModel(DEFAULT_ROLLOUTS_SETTINGS.strategy.defaults),
        batchSize: '1000',
        unitsActive: 'nope',
      },
    });
    const f = form(model, (p) => apply(p.strategy, rolloutStrategySchema(LIMITS)), { injector });
    expect(f.strategy.batchSize().errors()[0]?.message).toBe(S.bereich(0, LIMITS.batchSizeMax));
    expect(f.strategy.unitsActive().errors()[0]?.message).toBe(S.unitUngueltig('nope'));
    expect(f.strategy.waitSeconds().valid()).toBe(true);
    expect(f().valid()).toBe(false);
  });
});
