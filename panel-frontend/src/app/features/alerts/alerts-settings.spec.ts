import { TestBed } from '@angular/core/testing';
import { ALERTS_SETTINGS, DEFAULT_ALERTS_SETTINGS, type AlertsSettings } from './alerts-settings';

describe('ALERTS_SETTINGS', () => {
  it('provides DEFAULT_ALERTS_SETTINGS by default', () => {
    expect(TestBed.inject(ALERTS_SETTINGS)).toBe(DEFAULT_ALERTS_SETTINGS);
  });

  it('can be overridden via dependency injection', () => {
    const custom: AlertsSettings = {
      ...DEFAULT_ALERTS_SETTINGS,
      pollIntervalMs: 5000,
      commentMaxLength: 100,
    };
    TestBed.configureTestingModule({
      providers: [{ provide: ALERTS_SETTINGS, useValue: custom }],
    });
    expect(TestBed.inject(ALERTS_SETTINGS)).toBe(custom);
    expect(TestBed.inject(ALERTS_SETTINGS).pollIntervalMs).toBe(5000);
  });

  it('ships consistent default bounds and presets', () => {
    const s = DEFAULT_ALERTS_SETTINGS;
    expect(s.watchBackoffInitialMs).toBeGreaterThan(0);
    expect(s.watchBackoffMaxMs).toBeGreaterThanOrEqual(s.watchBackoffInitialMs);
    expect(s.watchFailuresBeforePolling).toBeGreaterThan(0);
    expect(s.pollIntervalMs).toBeGreaterThan(0);
    expect(s.streamRetryMs).toBeGreaterThan(0);
    expect(s.openLimit).toBeGreaterThan(0);
    expect(s.resolvedLimit).toBeGreaterThan(0);
    expect(s.silenceDurationsSeconds).toContain(s.silenceDefaultSeconds);
    expect(s.silenceMaxDays).toBeGreaterThan(0);
    expect(s.rules.defaults['cpu']).toBeGreaterThan(0);
    expect(s.channels.smtpDefaultPort).toBeGreaterThanOrEqual(1);
    expect(s.channels.smtpDefaultPort).toBeLessThanOrEqual(65535);
  });
});
