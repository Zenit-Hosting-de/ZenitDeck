import { TestBed } from '@angular/core/testing';
import {
  DEFAULT_K8S_MONITORING_SETTINGS,
  K8S_MONITORING_SETTINGS,
  type K8sMonitoringSettings,
} from './k8s-monitoring-settings';

describe('k8s-monitoring-settings', () => {
  afterEach(() => TestBed.resetTestingModule());

  it('ships coherent default intervals, ranges, thresholds, and link templates', () => {
    const s = DEFAULT_K8S_MONITORING_SETTINGS;
    expect(s.watchBackoffInitialMs).toBeGreaterThan(0);
    expect(s.watchBackoffMaxMs).toBeGreaterThanOrEqual(s.watchBackoffInitialMs);
    expect(s.watchFailuresBeforePolling).toBeGreaterThan(0);
    expect(s.pollIntervalMs).toBeGreaterThan(0);
    expect(s.streamRetryMs).toBeGreaterThan(0);
    expect(s.historyRanges).toContain(s.defaultHistoryRange);
    for (const key of s.historyRanges) {
      expect(s.rangeSeconds[key]).toBeGreaterThan(0);
    }
    expect(s.maxProblems).toBeGreaterThan(0);
    expect(s.usageWarnPercent).toBeLessThan(s.usageDangerPercent);
    expect(s.explorer.podPath).toContain('{cluster}');
    expect(s.explorer.podPath).toContain('{namespace}');
    expect(s.explorer.podPath).toContain('{name}');
    expect(s.explorer.pvcPath).toContain('{name}');
    expect(s.explorer.nodePath).toContain('{name}');
  });

  it('provides defaults via K8S_MONITORING_SETTINGS and allows overrides', () => {
    TestBed.configureTestingModule({});
    expect(TestBed.inject(K8S_MONITORING_SETTINGS)).toBe(DEFAULT_K8S_MONITORING_SETTINGS);

    TestBed.resetTestingModule();
    const override: K8sMonitoringSettings = {
      ...DEFAULT_K8S_MONITORING_SETTINGS,
      widgetRefreshMs: 0,
      maxProblems: 10,
    };
    TestBed.configureTestingModule({
      providers: [{ provide: K8S_MONITORING_SETTINGS, useValue: override }],
    });
    expect(TestBed.inject(K8S_MONITORING_SETTINGS)).toBe(override);
  });
});
