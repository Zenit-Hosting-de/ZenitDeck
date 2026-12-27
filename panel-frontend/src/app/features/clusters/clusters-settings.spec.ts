import { TestBed } from '@angular/core/testing';
import { CLUSTERS_SETTINGS, DEFAULT_CLUSTERS_SETTINGS, type ClustersSettings } from './clusters-settings';

describe('CLUSTERS_SETTINGS', () => {
  it('provides DEFAULT_CLUSTERS_SETTINGS with positive bounds', () => {
    const settings = TestBed.inject(CLUSTERS_SETTINGS);
    expect(settings).toBe(DEFAULT_CLUSTERS_SETTINGS);
    expect(settings.listRefreshMs).toBeGreaterThan(0);
    expect(settings.detailRefreshMs).toBeGreaterThan(0);
    expect(settings.healthConcurrency).toBeGreaterThan(0);
    expect(settings.limits.nameMaxLength).toBeGreaterThan(0);
    expect(settings.limits.rolesPerMember).toBeGreaterThan(0);
    expect(settings.maintenance.maxDurationDays).toBeGreaterThan(0);
  });

  it('allows overriding settings via DI', () => {
    const custom: ClustersSettings = {
      ...DEFAULT_CLUSTERS_SETTINGS,
      listRefreshMs: 0,
      detailRefreshMs: 5000,
    };
    TestBed.configureTestingModule({
      providers: [{ provide: CLUSTERS_SETTINGS, useValue: custom }],
    });
    expect(TestBed.inject(CLUSTERS_SETTINGS)).toBe(custom);
  });
});
