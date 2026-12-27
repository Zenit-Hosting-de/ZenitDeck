import { TestBed } from '@angular/core/testing';
import {
  DEFAULT_ROLLOUTS_SETTINGS,
  ROLLOUTS_SETTINGS,
  type RolloutsSettings,
} from './rollouts-settings';

describe('ROLLOUTS_SETTINGS', () => {
  it('provides valid default settings by default', () => {
    const settings = TestBed.inject(ROLLOUTS_SETTINGS);
    expect(settings).toBe(DEFAULT_ROLLOUTS_SETTINGS);
    expect(settings.listPageSize).toBeGreaterThan(0);
    expect(settings.listRefreshMs).toBeGreaterThanOrEqual(0);
    expect(settings.watch.backoffInitialMs).toBeGreaterThan(0);
    expect(settings.watch.backoffMaxMs).toBeGreaterThanOrEqual(settings.watch.backoffInitialMs);
    expect(settings.watch.pollMs).toBeGreaterThan(0);

    const { defaults, limits } = settings.strategy;
    expect(defaults.batchSize).toBeGreaterThanOrEqual(0);
    expect(defaults.batchSize).toBeLessThanOrEqual(limits.batchSizeMax);
    expect(defaults.maxFailures).toBeGreaterThanOrEqual(0);
    expect(defaults.maxFailures).toBeLessThanOrEqual(limits.maxFailuresMax);
    expect(defaults.pauseBetweenSeconds).toBeGreaterThanOrEqual(0);
    expect(defaults.pauseBetweenSeconds).toBeLessThanOrEqual(limits.pauseMaxSeconds);
    expect(defaults.waitSeconds).toBeGreaterThanOrEqual(0);
    expect(defaults.waitSeconds).toBeLessThanOrEqual(limits.waitMaxSeconds);
    expect(limits.unitsMax).toBeGreaterThan(0);
    expect(limits.unitMaxLength).toBeGreaterThan(0);

    expect(settings.start.nameMaxLength).toBeGreaterThan(0);
    expect(settings.start.rebootDelayMaxSeconds).toBeGreaterThanOrEqual(5);
    expect(settings.start.serversMax).toBeGreaterThan(0);
  });

  it('supports overriding settings via DI', () => {
    const custom: RolloutsSettings = {
      ...DEFAULT_ROLLOUTS_SETTINGS,
      listPageSize: 10,
      listRefreshMs: 0,
    };
    TestBed.configureTestingModule({
      providers: [{ provide: ROLLOUTS_SETTINGS, useValue: custom }],
    });
    expect(TestBed.inject(ROLLOUTS_SETTINGS)).toBe(custom);
  });
});
