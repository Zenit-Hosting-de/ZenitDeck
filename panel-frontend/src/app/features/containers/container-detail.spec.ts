import { create } from '@bufbuild/protobuf';
import { TestBed, type ComponentFixture } from '@angular/core/testing';
import {
  ContainerDetailsSchema,
  type ContainerDetails,
} from '../../../gen/zenitdeck/api/v1/containers_pb';
import { ContainerDetail } from './container-detail';
import { ContainersApi } from './containers-api';
import { testContainer } from './testing';

function deferred<T>() {
  let resolve!: (v: T) => void;
  const promise = new Promise<T>((res) => {
    resolve = res;
  });
  return { promise, resolve };
}

async function settle(fixture: ComponentFixture<unknown>): Promise<void> {
  for (let i = 0; i < 4; i++) {
    await fixture.whenStable();
    fixture.detectChanges();
  }
}

function detailsFor(id: string, name: string, image: string): ContainerDetails {
  return create(ContainerDetailsSchema, {
    container: testContainer({ id, name, image }),
    envKeys: [],
    mounts: [],
    command: [],
    entrypoint: [],
    networks: [],
  });
}

describe('ContainerDetail', () => {
  it('ignores stale inspect responses after containerId changes', async () => {
    const first = deferred<ContainerDetails | undefined>();
    const second = deferred<ContainerDetails | undefined>();
    const api = {
      inspect: vi.fn((_serverId: string, containerId: string) =>
        containerId === 'ctr-1' ? first.promise : second.promise,
      ),
    };
    TestBed.configureTestingModule({
      providers: [{ provide: ContainersApi, useValue: api }],
    });
    const fixture = TestBed.createComponent(ContainerDetail);
    fixture.componentRef.setInput('serverId', 'srv-1');
    fixture.componentRef.setInput('containerId', 'ctr-1');
    fixture.detectChanges();

    fixture.componentRef.setInput('containerId', 'ctr-2');
    fixture.detectChanges();
    second.resolve(detailsFor('ctr-2', 'fresh-container', 'redis:7'));
    await settle(fixture);
    const el = fixture.nativeElement as HTMLElement;
    expect(el.textContent).toContain('redis:7');

    first.resolve(detailsFor('ctr-1', 'stale-container', 'nginx:stale'));
    await settle(fixture);
    expect(el.textContent).toContain('redis:7');
    expect(el.textContent).not.toContain('nginx:stale');
    fixture.destroy();
  });

  it('ignores stale inspect responses after serverId changes with the same containerId', async () => {
    const srv1 = deferred<ContainerDetails | undefined>();
    const srv2 = deferred<ContainerDetails | undefined>();
    const api = {
      inspect: vi.fn((serverId: string) =>
        serverId === 'srv-1' ? srv1.promise : srv2.promise,
      ),
    };
    TestBed.configureTestingModule({
      providers: [{ provide: ContainersApi, useValue: api }],
    });
    const fixture = TestBed.createComponent(ContainerDetail);
    fixture.componentRef.setInput('serverId', 'srv-1');
    fixture.componentRef.setInput('containerId', 'same-id');
    fixture.detectChanges();

    fixture.componentRef.setInput('serverId', 'srv-2');
    fixture.detectChanges();
    srv2.resolve(detailsFor('same-id', 'srv2-app', 'postgres:17'));
    await settle(fixture);
    const el = fixture.nativeElement as HTMLElement;
    expect(el.textContent).toContain('postgres:17');

    srv1.resolve(detailsFor('same-id', 'srv1-app', 'mysql:stale'));
    await settle(fixture);
    expect(el.textContent).toContain('postgres:17');
    expect(el.textContent).not.toContain('mysql:stale');
    fixture.destroy();
  });
});
