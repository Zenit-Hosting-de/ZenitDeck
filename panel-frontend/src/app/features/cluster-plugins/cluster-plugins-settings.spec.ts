import { TestBed } from '@angular/core/testing';
import {
  CLUSTER_PLUGINS_SETTINGS,
  DEFAULT_CLUSTER_PLUGINS_SETTINGS,
  type ClusterPluginsSettings,
} from './cluster-plugins-settings';
import {
  CephPluginStatus,
  ClusterPluginStatus,
  ClusterPluginsApi,
  KeepalivedPluginStatus,
  MemberPlanDialog,
  PatroniPluginStatus,
  PvePluginStatus,
  RedisPluginStatus,
  isPluginClusterType,
  CLUSTER_PLUGINS_SETTINGS as EXPORTED_SETTINGS,
  DEFAULT_CLUSTER_PLUGINS_SETTINGS as EXPORTED_DEFAULTS,
} from './index';

describe('CLUSTER_PLUGINS_SETTINGS', () => {
  it('provides DEFAULT_CLUSTER_PLUGINS_SETTINGS by default', () => {
    TestBed.configureTestingModule({});
    expect(TestBed.inject(CLUSTER_PLUGINS_SETTINGS)).toBe(DEFAULT_CLUSTER_PLUGINS_SETTINGS);
  });

  it('allows overriding settings through DI', () => {
    const custom: ClusterPluginsSettings = {
      ...DEFAULT_CLUSTER_PLUGINS_SETTINGS,
      refreshMs: 0,
      patroniLagWarnBytes: 1024,
    };
    TestBed.configureTestingModule({
      providers: [{ provide: CLUSTER_PLUGINS_SETTINGS, useValue: custom }],
    });
    expect(TestBed.inject(CLUSTER_PLUGINS_SETTINGS)).toBe(custom);
  });

  it('ships valid defaults matching the five plugin cluster types', () => {
    expect(DEFAULT_CLUSTER_PLUGINS_SETTINGS.refreshMs).toBeGreaterThan(0);
    expect(DEFAULT_CLUSTER_PLUGINS_SETTINGS.patroniLagWarnBytes).toBeGreaterThan(0);
    expect(DEFAULT_CLUSTER_PLUGINS_SETTINGS.pluginTypes).toEqual([
      'proxmox',
      'ceph',
      'ha-keepalived',
      'ha-patroni',
      'ha-redis-sentinel',
    ]);
  });

  describe('name patterns', () => {
    const patroniRe = new RegExp(DEFAULT_CLUSTER_PLUGINS_SETTINGS.patroniMemberPattern);
    const redisRe = new RegExp(DEFAULT_CLUSTER_PLUGINS_SETTINGS.redisMasterPattern);

    it.each([
      ['a', true],
      ['pg-01.prod_a', true],
      ['A'.repeat(128), true],
      ['A'.repeat(129), false],
      ['', false],
      ['-pg1', false],
      ['.pg1', false],
      ['pg 1', false],
      ['pg1!', false],
    ])('patroniMemberPattern %j -> %s', (name, expected) => {
      expect(patroniRe.test(name)).toBe(expected);
    });

    it.each([
      ['a', true],
      ['mymaster-01.prod_a', true],
      ['m'.repeat(64), true],
      ['m'.repeat(65), false],
      ['', false],
      ['-master', false],
      ['_master', false],
      ['bad name', false],
      ['master;rm', false],
    ])('redisMasterPattern %j -> %s', (name, expected) => {
      expect(redisRe.test(name)).toBe(expected);
    });
  });

  it('re-exports the public feature API from index.ts', () => {
    expect(ClusterPluginStatus).toBeDefined();
    expect(CephPluginStatus).toBeDefined();
    expect(KeepalivedPluginStatus).toBeDefined();
    expect(PatroniPluginStatus).toBeDefined();
    expect(PvePluginStatus).toBeDefined();
    expect(RedisPluginStatus).toBeDefined();
    expect(ClusterPluginsApi).toBeDefined();
    expect(MemberPlanDialog).toBeDefined();
    expect(isPluginClusterType).toBeTypeOf('function');
    expect(EXPORTED_SETTINGS).toBe(CLUSTER_PLUGINS_SETTINGS);
    expect(EXPORTED_DEFAULTS).toBe(DEFAULT_CLUSTER_PLUGINS_SETTINGS);
  });
});
