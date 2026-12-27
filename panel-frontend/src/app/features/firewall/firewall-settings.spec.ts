import { TestBed } from '@angular/core/testing';
import {
  DEFAULT_FIREWALL_SETTINGS,
  FIREWALL_SETTINGS,
  type FirewallSettings,
} from './firewall-settings';

describe('FIREWALL_SETTINGS', () => {
  it('provides consistent default settings', () => {
    TestBed.configureTestingModule({});
    const settings = TestBed.inject(FIREWALL_SETTINGS);
    expect(settings).toBe(DEFAULT_FIREWALL_SETTINGS);
    expect(settings.rollbackOptionsSeconds).toContain(settings.defaultRollbackSeconds);
    expect(settings.statusPollMs).toBeGreaterThan(0);
    expect(settings.statusPollMaxBackoffMs).toBeGreaterThanOrEqual(settings.statusPollMs);
    expect(settings.appliesListLimit).toBeGreaterThan(0);
    expect(new RegExp(settings.totpPattern).test('123456')).toBe(true);
    expect(new RegExp(settings.totpPattern).test('12345')).toBe(false);
    expect(settings.limits.maxRules).toBeGreaterThan(0);
    expect(settings.limits.maxPortsPerRule).toBeGreaterThan(0);
    expect(settings.limits.maxAddressesPerRule).toBeGreaterThan(0);
    expect(settings.limits.maxCommentLength).toBeGreaterThan(0);
    expect(settings.limits.templateNameMaxLength).toBeGreaterThan(0);
    expect(settings.limits.descriptionMaxLength).toBeGreaterThan(0);
  });

  it('allows overriding settings via DI', () => {
    const custom: FirewallSettings = {
      ...DEFAULT_FIREWALL_SETTINGS,
      defaultRollbackSeconds: 120,
      statusPollMs: 50,
    };
    TestBed.configureTestingModule({
      providers: [{ provide: FIREWALL_SETTINGS, useValue: custom }],
    });
    expect(TestBed.inject(FIREWALL_SETTINGS)).toBe(custom);
  });
});
