import { TestBed } from '@angular/core/testing';
import defaults from './k8s-nodes-settings.json';
import {
  DEFAULT_K8S_NODES_SETTINGS,
  K8S_NODES_SETTINGS,
  type K8sNodesSettings,
} from './k8s-nodes-settings';

describe('K8S_NODES_SETTINGS', () => {
  it('ships defaults matching k8s-nodes-settings.json with valid regexes and bounds', () => {
    expect(DEFAULT_K8S_NODES_SETTINGS).toEqual(defaults);
    expect(() => new RegExp(DEFAULT_K8S_NODES_SETTINGS.labels.keyPattern)).not.toThrow();
    expect(() => new RegExp(DEFAULT_K8S_NODES_SETTINGS.labels.valuePattern)).not.toThrow();
    expect(() => new RegExp(DEFAULT_K8S_NODES_SETTINGS.nodeNamePattern)).not.toThrow();
    expect(DEFAULT_K8S_NODES_SETTINGS.drain.gracePeriodMinSeconds).toBeLessThanOrEqual(
      DEFAULT_K8S_NODES_SETTINGS.drain.gracePeriodMaxSeconds,
    );
    expect(DEFAULT_K8S_NODES_SETTINGS.drain.timeoutMinSeconds).toBeLessThanOrEqual(
      DEFAULT_K8S_NODES_SETTINGS.drain.timeoutMaxSeconds,
    );
    expect(DEFAULT_K8S_NODES_SETTINGS.taints.effects.length).toBeGreaterThan(0);
    expect(DEFAULT_K8S_NODES_SETTINGS.podsPageSize).toBeGreaterThan(0);
  });

  it('provides DEFAULT_K8S_NODES_SETTINGS by default and supports DI overrides', () => {
    TestBed.configureTestingModule({});
    expect(TestBed.inject(K8S_NODES_SETTINGS)).toBe(DEFAULT_K8S_NODES_SETTINGS);

    const custom: K8sNodesSettings = {
      ...DEFAULT_K8S_NODES_SETTINGS,
      listRefreshMs: 0,
      podsPageSize: 10,
    };
    TestBed.resetTestingModule();
    TestBed.configureTestingModule({
      providers: [{ provide: K8S_NODES_SETTINGS, useValue: custom }],
    });
    expect(TestBed.inject(K8S_NODES_SETTINGS)).toBe(custom);
  });
});
