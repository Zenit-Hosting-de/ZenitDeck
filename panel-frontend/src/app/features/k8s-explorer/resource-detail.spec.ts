import { TestBed } from '@angular/core/testing';
import { create } from '@bufbuild/protobuf';
import { createRouterTransport } from '@connectrpc/connect';
import {
  GetK8sResourceResponseSchema,
  K8sResourceService,
  type GetK8sResourceResponse,
} from '../../../gen/zenitdeck/api/v1/k8sresources_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { settle } from '../clusters/spec-helpers';
import { K8sExplorerApi } from './k8s-explorer-api';
import { ResourceActions } from './resource-actions';
import { ResourceDetail } from './resource-detail';
import { apiResource, podJson } from './testing';
import { toResourceTypes } from './resource-types';
import { DEFAULT_K8S_EXPLORER_SETTINGS } from './k8s-explorer-settings';

function deferred<T>() {
  let resolve!: (v: T) => void;
  const promise = new Promise<T>((r) => (resolve = r));
  return { promise, resolve };
}

describe('ResourceDetail', () => {
  afterEach(() => TestBed.resetTestingModule());

  it('ignores stale get responses after target inputs change', async () => {
    const first = deferred<GetK8sResourceResponse>();
    const second = deferred<GetK8sResourceResponse>();
    const transport = createRouterTransport((router) =>
      router.service(K8sResourceService, {
        listEvents: () => ({ events: [] }),
      }),
    );
    TestBed.configureTestingModule({
      providers: [{ provide: CONNECT_TRANSPORT, useValue: transport }],
    });
    const api = TestBed.inject(K8sExplorerApi);
    vi.spyOn(api, 'get').mockImplementation((_clusterId, ref) =>
      ref.name === 'pod-1' ? first.promise : second.promise,
    );

    const podType = toResourceTypes([apiResource()], DEFAULT_K8S_EXPLORER_SETTINGS)[0];
    const fixture = TestBed.createComponent(ResourceDetail);
    fixture.componentRef.setInput('clusterId', 'k1');
    fixture.componentRef.setInput('type', podType);
    fixture.componentRef.setInput('namespace', 'default');
    fixture.componentRef.setInput('name', 'pod-1');
    fixture.detectChanges();

    fixture.componentRef.setInput('name', 'pod-2');
    fixture.detectChanges();

    second.resolve(
      create(GetK8sResourceResponseSchema, {
        json: podJson('pod-2'),
        yaml: 'metadata:\n  name: pod-2\n',
        kind: 'Pod',
        resourceVersion: '2',
      }),
    );
    await settle(fixture, 6);

    first.resolve(
      create(GetK8sResourceResponseSchema, {
        json: podJson('pod-1'),
        yaml: 'metadata:\n  name: pod-1\n',
        kind: 'Pod',
        resourceVersion: '1',
      }),
    );
    await settle(fixture, 6);

    const el = fixture.nativeElement as HTMLElement;
    expect(el.querySelector('[data-testid="code-view"]')?.textContent).toContain('name: pod-2');
    expect(el.querySelector('[data-testid="code-view"]')?.textContent).not.toContain('name: pod-1');
  });

  it('does not emit back when a stale delete finishes after target inputs change', async () => {
    const pendingDelete = deferred<boolean>();
    const transport = createRouterTransport((router) =>
      router.service(K8sResourceService, {
        getResource: (req) => ({
          json: podJson(req.name),
          yaml: `metadata:\n  name: ${req.name}\n`,
          kind: 'Pod',
          resourceVersion: '1',
        }),
        listEvents: () => ({ events: [] }),
      }),
    );
    const actions = {
      scale: vi.fn(() => Promise.resolve(false)),
      restart: vi.fn(() => Promise.resolve(false)),
      delete: vi.fn(() => pendingDelete.promise),
    };
    TestBed.configureTestingModule({
      providers: [
        { provide: CONNECT_TRANSPORT, useValue: transport },
        { provide: ResourceActions, useValue: actions },
      ],
    });
    const podType = toResourceTypes([apiResource()], DEFAULT_K8S_EXPLORER_SETTINGS)[0];
    const fixture = TestBed.createComponent(ResourceDetail);
    const back = vi.fn();
    fixture.componentInstance.back.subscribe(back);
    fixture.componentRef.setInput('clusterId', 'k1');
    fixture.componentRef.setInput('type', podType);
    fixture.componentRef.setInput('namespace', 'default');
    fixture.componentRef.setInput('name', 'pod-1');
    await settle(fixture, 6);

    const removing = (
      fixture.componentInstance as unknown as { remove(): Promise<void> }
    ).remove();
    fixture.componentRef.setInput('name', 'pod-2');
    await settle(fixture, 4);
    pendingDelete.resolve(true);
    await removing;

    expect(back).not.toHaveBeenCalled();
  });
});
