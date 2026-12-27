import { TestBed } from '@angular/core/testing';
import {
  DEFAULT_K8S_EXPLORER_SETTINGS,
  K8S_EXPLORER_SETTINGS,
  type K8sExplorerSettings,
} from './k8s-explorer-settings';

describe('k8s-explorer-settings', () => {
  afterEach(() => TestBed.resetTestingModule());

  it('ships valid default settings and resource lists', () => {
    const s = DEFAULT_K8S_EXPLORER_SETTINGS;
    expect(s.defaultResource).toBe('/pods');
    expect(s.unwatchable).toContain('/secrets');
    expect(s.restartable).toContain('apps/deployments');
    expect(s.hiddenResources).toContain('/bindings');
    expect(s.categories.some((c) => c.resources.includes(s.defaultResource))).toBe(true);
    expect(s.watch.backoffMaxMs).toBeGreaterThanOrEqual(s.watch.backoffInitialMs);
    expect(s.maxYamlBytes).toBeGreaterThan(0);
    expect(s.diffMaxLines).toBeGreaterThan(0);
    expect(s.scaleMax).toBeGreaterThan(0);
    expect(s.secretRevealHideMs).toBeGreaterThan(0);
    expect(s.logs.tailOptions).toContain(s.logs.tailLines);
    expect(s.exec.commandOptions).toContain(s.exec.defaultCommand);
  });

  it('ships compilable validation patterns for names, namespaces, selectors, and exec args', () => {
    const s = DEFAULT_K8S_EXPLORER_SETTINGS;
    const nameRe = new RegExp(s.namePattern);
    const nsRe = new RegExp(s.namespacePattern);
    const selRe = new RegExp(s.labelSelectorPattern);
    const argRe = new RegExp(s.exec.argumentPattern);

    expect(nameRe.test('web-1.example')).toBe(true);
    expect(nameRe.test('UPPER')).toBe(false);
    expect(nameRe.test('../etc')).toBe(false);

    expect(nsRe.test('kube-system')).toBe(true);
    expect(nsRe.test('bad.ns')).toBe(false);
    expect(nsRe.test('-lead')).toBe(false);

    expect(selRe.test('app=web,env!=prod')).toBe(true);
    expect(selRe.test('app=web;rm')).toBe(false);

    expect(argRe.test('/bin/sh')).toBe(true);
    expect(argRe.test('sh;id')).toBe(false);
    expect(argRe.test('')).toBe(false);
  });

  it('provides defaults via K8S_EXPLORER_SETTINGS and allows overrides', () => {
    TestBed.configureTestingModule({});
    expect(TestBed.inject(K8S_EXPLORER_SETTINGS)).toBe(DEFAULT_K8S_EXPLORER_SETTINGS);

    TestBed.resetTestingModule();
    const override: K8sExplorerSettings = { ...DEFAULT_K8S_EXPLORER_SETTINGS, scaleMax: 50 };
    TestBed.configureTestingModule({
      providers: [{ provide: K8S_EXPLORER_SETTINGS, useValue: override }],
    });
    expect(TestBed.inject(K8S_EXPLORER_SETTINGS).scaleMax).toBe(50);
  });
});
