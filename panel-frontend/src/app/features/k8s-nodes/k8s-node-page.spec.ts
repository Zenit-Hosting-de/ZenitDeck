import { TestBed } from '@angular/core/testing';
import { provideRouter } from '@angular/router';
import { create } from '@bufbuild/protobuf';
import { createRouterTransport } from '@connectrpc/connect';
import { of } from 'rxjs';
import { ZDialog, ZToast } from 'zenit-ui';
import { Role, UserSchema } from '../../../gen/zenitdeck/api/v1/auth_pb';
import { K8sNodeService } from '../../../gen/zenitdeck/api/v1/k8snodes_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { SessionStore } from '../../core/auth/session-store';
import { TEXTE } from '../../i18n/texte';
import { label, settle } from '../clusters/spec-helpers';
import { K8sNodePage } from './k8s-node-page';
import { DEFAULT_K8S_NODES_SETTINGS, K8S_NODES_SETTINGS } from './k8s-nodes-settings';
import { testNode } from './testing';

const T = TEXTE.k8sNodes;

async function setup(id: string, node: string) {
  const calls: string[] = [];
  const transport = createRouterTransport((router) =>
    router.service(K8sNodeService, {
      getNode: (req) => {
        calls.push(`${req.clusterId}:${req.name}`);
        return { node: testNode({ name: req.name }), pods: [], readonly: false };
      },
    }),
  );
  TestBed.configureTestingModule({
    providers: [
      provideRouter([]),
      { provide: CONNECT_TRANSPORT, useValue: transport },
      { provide: ZDialog, useValue: { confirm: vi.fn(() => of(true)), open: vi.fn() } },
      { provide: ZToast, useValue: { success: vi.fn(), error: vi.fn(), info: vi.fn() } },
      {
        provide: K8S_NODES_SETTINGS,
        useValue: { ...DEFAULT_K8S_NODES_SETTINGS, detailRefreshMs: 0 },
      },
    ],
  });
  TestBed.inject(SessionStore).set(create(UserSchema, { username: 'ada', role: Role.OPERATOR }));
  const fixture = TestBed.createComponent(K8sNodePage);
  fixture.componentRef.setInput('id', id);
  fixture.componentRef.setInput('node', node);
  await settle(fixture, 6);
  return { fixture, el: fixture.nativeElement as HTMLElement, calls };
}

describe('K8sNodePage', () => {
  it.each(['node-01', 'a', 'worker-1.eu-central.internal', 'a'.repeat(253)])(
    'renders K8sNodeDetail without back button for valid node name "%s"',
    async (nodeName) => {
      const { el, calls } = await setup('k1', nodeName);

      expect(el.querySelector('z-page-header')?.textContent).toContain(nodeName);
      expect(el.querySelector('z-page-header')?.textContent).toContain(T.detail.untertitel('k1'));
      expect(el.querySelector('z-page-header a')?.getAttribute('href')).toBe('/kubernetes/k1');
      expect(el.querySelector('app-k8s-node-detail')).not.toBeNull();
      expect(el.querySelector('z-alert')).toBeNull();
      expect([...el.querySelectorAll('button')].map(label)).not.toContain(T.zurueck);
      expect(calls).toEqual([`k1:${nodeName}`]);
    },
  );

  it.each([
    '../secret',
    'Node-Upper',
    '-leading-dash',
    'trailing-dash-',
    'bad name',
    '',
    'a'.repeat(254),
  ])('shows an error alert and skips getNode for invalid node name "%s"', async (nodeName) => {
    const { el, calls } = await setup('k1', nodeName);

    expect(el.querySelector('app-k8s-node-detail')).toBeNull();
    expect(el.querySelector('z-alert')?.textContent).toContain(T.detail.nichtGefunden);
    expect(calls).toEqual([]);
  });

  it('reacts to route parameter changes for cluster id and node validity', async () => {
    const { fixture, el, calls } = await setup('k1', 'node-01');
    expect(calls).toEqual(['k1:node-01']);

    fixture.componentRef.setInput('id', 'k2');
    fixture.componentRef.setInput('node', 'node-02');
    await settle(fixture, 6);
    expect(el.querySelector('z-page-header a')?.getAttribute('href')).toBe('/kubernetes/k2');
    expect(el.querySelector('z-page-header')?.textContent).toContain(T.detail.untertitel('k2'));
    expect(calls).toEqual(['k1:node-01', 'k2:node-02']);

    fixture.componentRef.setInput('node', 'INVALID_NODE');
    await settle(fixture, 4);
    expect(el.querySelector('app-k8s-node-detail')).toBeNull();
    expect(el.querySelector('z-alert')?.textContent).toContain(T.detail.nichtGefunden);
    expect(calls).toEqual(['k1:node-01', 'k2:node-02']);

    fixture.componentRef.setInput('node', 'node-03');
    await settle(fixture, 6);
    expect(el.querySelector('app-k8s-node-detail')).not.toBeNull();
    expect(calls).toEqual(['k1:node-01', 'k2:node-02', 'k2:node-03']);
  });
});
