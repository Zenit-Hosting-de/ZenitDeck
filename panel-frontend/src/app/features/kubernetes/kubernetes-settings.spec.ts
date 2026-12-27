import { TestBed } from '@angular/core/testing';
import defaults from './kubernetes-settings.json';
import {
  DEFAULT_KUBERNETES_SETTINGS,
  KUBERNETES_SETTINGS,
  type KubernetesSettings,
} from './kubernetes-settings';

describe('KUBERNETES_SETTINGS', () => {
  it('provides the defaults from kubernetes-settings.json', () => {
    TestBed.configureTestingModule({});
    expect(DEFAULT_KUBERNETES_SETTINGS).toEqual(defaults);
    expect(TestBed.inject(KUBERNETES_SETTINGS)).toEqual(defaults);
  });

  it('can be overridden through DI', () => {
    const override: KubernetesSettings = { ...DEFAULT_KUBERNETES_SETTINGS, importPollMs: 500 };
    TestBed.configureTestingModule({
      providers: [{ provide: KUBERNETES_SETTINGS, useValue: override }],
    });
    expect(TestBed.inject(KUBERNETES_SETTINGS).importPollMs).toBe(500);
  });

  it('keeps the default kubeconfig TTL within the offered options', () => {
    expect(DEFAULT_KUBERNETES_SETTINGS.kubeconfigTtlOptionsSeconds).toContain(
      DEFAULT_KUBERNETES_SETTINGS.kubeconfigDefaultTtlSeconds,
    );
  });

  it('ships valid validation patterns matching expected names', () => {
    const s = DEFAULT_KUBERNETES_SETTINGS;
    const clusterRe = new RegExp(s.clusterNamePattern);
    const nsRe = new RegExp(s.namespacePattern);
    const roleRe = new RegExp(s.clusterRolePattern);
    const userRe = new RegExp(s.usernamePattern);

    expect(clusterRe.test('prod-eu-1')).toBe(true);
    expect(clusterRe.test('a'.repeat(s.clusterNameMaxLength))).toBe(true);
    expect(clusterRe.test('a'.repeat(s.clusterNameMaxLength + 1))).toBe(false);
    expect(clusterRe.test('Prod')).toBe(false);
    expect(clusterRe.test('-prod')).toBe(false);

    expect(nsRe.test('kube-system')).toBe(true);
    expect(nsRe.test('Bad_NS')).toBe(false);

    expect(roleRe.test('system:aggregate-to-edit')).toBe(true);
    expect(roleRe.test('Edit Role')).toBe(false);

    expect(userRe.test('ada.lovelace+1@example')).toBe(true);
    expect(userRe.test('ada lovelace')).toBe(false);
    expect(s.roles).toEqual(['admin', 'operator', 'readonly']);
  });
});
