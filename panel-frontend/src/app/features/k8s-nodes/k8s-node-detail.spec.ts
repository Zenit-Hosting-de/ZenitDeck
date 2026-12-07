import { TestBed } from '@angular/core/testing';
import { provideRouter } from '@angular/router';
import { create } from '@bufbuild/protobuf';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import { of } from 'rxjs';
import { ZDialog, ZToast } from 'zenit-ui';
import { Role, UserSchema } from '../../../gen/zenitdeck/api/v1/auth_pb';
import { K8sNodeService } from '../../../gen/zenitdeck/api/v1/k8snodes_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { SessionStore } from '../../core/auth/session-store';
import { buttonByText, label, settle } from '../clusters/spec-helpers';
import { DrainDialog } from './drain-dialog';
import { K8sNodeDetail } from './k8s-node-detail';
import { DEFAULT_K8S_NODES_SETTINGS, K8S_NODES_SETTINGS } from './k8s-nodes-settings';
import { LabelsDialog } from './labels-dialog';
import { TaintsDialog } from './taints-dialog';
import { testNode, testPod } from './testing';
import { TEXTE } from '../../i18n/texte';

const T = TEXTE.k8sNodes;

async function setup(opts: { role?: Role; readonly?: boolean; fail?: boolean } = {}) {
  const calls: string[] = [];
  const node = testNode({
    unschedulable: true,
    conditions: [
      { type: 'Ready', status: 'True', reason: 'KubeletReady' },
      {
        type: 'DiskPressure',
        status: 'True',
        reason: 'KubeletHasDiskPressure',
        message: 'disk full',
      },
    ],
    taints: [
      { key: 'node.kubernetes.io/unschedulable', effect: 'NoSchedule', protected: true },
      { key: 'dedicated', value: 'db', effect: 'NoExecute' },
    ],
  });
  const transport = createRouterTransport((router) =>
    router.service(K8sNodeService, {
      getNode: (req) => {
        calls.push(`get:${req.clusterId}:${req.name}`);
        if (opts.fail) {
          throw new ConnectError('node "x" not found', Code.NotFound);
        }
        return {
          node,
          pods: [
            testPod(),
            testPod({ name: 'ds-1', ownerKind: 'DaemonSet', ownerName: 'ds' }),
            testPod({
              name: 'crash',
              reason: 'CrashLoopBackOff',
              restarts: 7,
              ready: false,
              usesEmptyDir: true,
            }),
          ],
          readonly: opts.readonly ?? false,
        };
      },
      uncordonNode: (req) => {
        calls.push(`uncordon:${req.name}`);
        return { node: testNode({ name: req.name, unschedulable: false }) };
      },
    }),
  );
  const dialog = {
    confirm: vi.fn(() => of(true)),
    open: vi.fn(() => ({ closed: of(undefined) })),
  };
  const toast = { success: vi.fn(), error: vi.fn(), info: vi.fn() };
  TestBed.configureTestingModule({
    providers: [
      provideRouter([]),
      { provide: CONNECT_TRANSPORT, useValue: transport },
      { provide: ZDialog, useValue: dialog },
      { provide: ZToast, useValue: toast },
      {
        provide: K8S_NODES_SETTINGS,
        useValue: { ...DEFAULT_K8S_NODES_SETTINGS, detailRefreshMs: 0 },
      },
    ],
  });
  TestBed.inject(SessionStore).set(
    create(UserSchema, { username: 'ada', role: opts.role ?? Role.OPERATOR }),
  );
  const fixture = TestBed.createComponent(K8sNodeDetail);
  fixture.componentRef.setInput('clusterId', 'k1');
  fixture.componentRef.setInput('nodeName', 'node-01');
  await settle(fixture, 6);
  const el = fixture.nativeElement as HTMLElement;
  return { fixture, el, calls, dialog, toast };
}

const text = (el: Element | null) => el?.textContent?.replace(/\s+/g, ' ').trim() ?? '';

describe('K8sNodeDetail', () => {
  it('shows state, server, conditions, labels, taints and pods', async () => {
    const { el, calls } = await setup();
    expect(calls).toEqual(['get:k1:node-01']);
    expect(text(el.querySelector('[data-testid="k8s-node-detail-status"]'))).toBe(T.status.bereit);
    expect(text(el)).toContain(T.detail.gesperrtTitel);
    expect(el.querySelector('[data-testid="k8s-node-server-link"]')?.getAttribute('href')).toBe(
      '/servers/srv-1',
    );
    const conditions = [...el.querySelectorAll('[data-testid="k8s-node-condition"]')].map(text);
    expect(conditions[0]).toContain('Ready');
    expect(conditions[1]).toContain('disk full');
    expect(text(el.querySelector('[data-testid="k8s-node-labels"]'))).toContain('env=prod');
    expect(text(el.querySelector('[data-testid="k8s-node-taints"]'))).toContain(
      'dedicated=db:NoExecute',
    );
    const pods = [...el.querySelectorAll('[data-testid="k8s-node-pod"]')].map(text);
    expect(pods).toHaveLength(3);
    expect(pods.join('|')).toContain('CrashLoopBackOff');
    expect(text(el.querySelector('[data-testid="k8s-node-metrics"]'))).toContain('3 von 110');
  });

  it.each([
    ['operator', Role.OPERATOR, false, true],
    ['reader', Role.READONLY, false, false],
    ['readonly cluster', Role.ADMIN, true, false],
  ])('%s sees the actions: %s', async (_n, role, readonly, visible) => {
    const { el } = await setup({ role, readonly });
    const labels = [...el.querySelectorAll('button')].map(label);
    expect(labels.includes(T.drain)).toBe(visible);
    expect(labels.includes(T.detail.labelsBearbeiten)).toBe(visible);
    expect(labels.includes(T.detail.taintsBearbeiten)).toBe(visible);
  });

  it('uncordons and opens drain, label and taint dialogs', async () => {
    const { el, fixture, calls, dialog } = await setup();
    buttonByText(el, T.uncordon).click();
    await settle(fixture, 6);
    expect(calls).toContain('uncordon:node-01');

    buttonByText(el, T.drain).click();
    await settle(fixture, 6);
    expect(dialog.open).toHaveBeenCalledWith(DrainDialog, {
      data: {
        clusterId: 'k1',
        nodeName: 'node-01',
        impact: { pods: 2, emptyDir: 1, unmanaged: 0 },
      },
    });

    buttonByText(el, T.detail.labelsBearbeiten).click();
    await settle(fixture);
    expect(dialog.open).toHaveBeenCalledWith(
      LabelsDialog,
      expect.objectContaining({
        data: expect.objectContaining({ nodeName: 'node-01' }),
      }),
    );
    buttonByText(el, T.detail.taintsBearbeiten).click();
    await settle(fixture);
    expect(dialog.open).toHaveBeenCalledWith(
      TaintsDialog,
      expect.objectContaining({
        data: expect.objectContaining({ clusterId: 'k1', nodeName: 'node-01' }),
      }),
    );
  });

  it('shows a load error', async () => {
    const { el } = await setup({ fail: true });
    expect(text(el)).toContain(T.detail.ladeFehler);
    expect(text(el)).toContain(T.fehler.nichtGefunden);
  });
});
