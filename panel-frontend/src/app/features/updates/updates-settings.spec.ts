import { TestBed } from '@angular/core/testing';
import defaults from './updates-settings.json';
import {
  DEFAULT_UPDATES_SETTINGS,
  UPDATES_SETTINGS,
  type UpdatesSettings,
} from './updates-settings';

describe('UPDATES_SETTINGS', () => {
  it('provides the defaults from updates-settings.json', () => {
    TestBed.configureTestingModule({});
    expect(DEFAULT_UPDATES_SETTINGS).toEqual(defaults);
    expect(TestBed.inject(UPDATES_SETTINGS)).toEqual(defaults);
  });

  it('can be overridden through DI', () => {
    const override: UpdatesSettings = {
      ...DEFAULT_UPDATES_SETTINGS,
      fleetRefreshMs: 5000,
    };
    TestBed.configureTestingModule({
      providers: [{ provide: UPDATES_SETTINGS, useValue: override }],
    });
    expect(TestBed.inject(UPDATES_SETTINGS).fleetRefreshMs).toBe(5000);
  });

  it('has coherent default limits and intervals', () => {
    const s = DEFAULT_UPDATES_SETTINGS;
    expect(s.bulkRefreshConcurrency).toBeGreaterThan(0);
    expect(s.searchMaxLength).toBeGreaterThan(0);
    expect(s.jobs.maxLines).toBeGreaterThan(0);
    expect(s.jobs.watchBackoffInitialMs).toBeGreaterThan(0);
    expect(s.jobs.watchBackoffMaxMs).toBeGreaterThanOrEqual(s.jobs.watchBackoffInitialMs);
    expect(s.install.maxNames).toBeGreaterThan(0);
    expect(s.install.defaultScheduleLeadMinutes).toBeGreaterThanOrEqual(
      s.install.scheduleMinLeadMinutes,
    );
    expect(s.install.scheduleMaxAheadDays).toBeGreaterThan(0);
    expect(s.agentUpdate.maxServers).toBeGreaterThan(0);
    expect(s.agentUpdate.statusPollMs).toBeGreaterThan(0);
  });
});
