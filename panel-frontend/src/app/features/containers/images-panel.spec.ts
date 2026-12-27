import { create } from '@bufbuild/protobuf';
import { TestBed, type ComponentFixture } from '@angular/core/testing';
import { Code, ConnectError } from '@connectrpc/connect';
import { of } from 'rxjs';
import { ZDialog, ZToast } from 'zenit-ui';
import {
  PruneContainerImagesResponseSchema,
  PullContainerImageResponseSchema,
  RemoveContainerImageResponseSchema,
  type ContainerImage,
} from '../../../gen/zenitdeck/api/v1/containers_pb';
import { TEXTE } from '../../i18n/texte';
import { ContainersApi } from './containers-api';
import { CONTAINERS_SETTINGS, DEFAULT_CONTAINERS_SETTINGS } from './containers-settings';
import { ContainerImages } from './images-panel';
import { PruneImagesDialog, type PruneChoice } from './prune-images-dialog';
import { testImage } from './testing';

function deferred<T>() {
  let resolve!: (v: T) => void;
  let reject!: (err: unknown) => void;
  const promise = new Promise<T>((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

async function settle(fixture: ComponentFixture<unknown>): Promise<void> {
  for (let i = 0; i < 4; i++) {
    await fixture.whenStable();
    fixture.detectChanges();
  }
}

interface SetupOptions {
  canWrite?: boolean;
  confirm?: boolean;
  pruneChoice?: PruneChoice | undefined;
  listImages?: () => Promise<ContainerImage[]>;
  pullImage?: (serverId: string, ref: string) => Promise<{ output: string }>;
  removeImage?: (serverId: string, id: string, force: boolean) => Promise<Record<string, never>>;
  pruneImages?: (serverId: string, all: boolean) => Promise<{ deleted: string[]; reclaimedBytes: bigint }>;
}

async function setup(options: SetupOptions = {}, waitForInitial = true) {
  const defaultImages = [
    testImage({ id: 'sha256:' + 'aa'.repeat(32), repoTags: ['nginx:1.27'], containers: 2 }),
    testImage({ id: 'sha256:' + 'bb'.repeat(32), repoTags: ['<none>:<none>'], containers: 0 }),
  ];
  const api = {
    listImages: vi.fn(options.listImages ?? (async () => defaultImages)),
    pullImage: vi.fn(
      options.pullImage ??
        (async () => create(PullContainerImageResponseSchema, { output: 'Status: Downloaded' })),
    ),
    removeImage: vi.fn(
      options.removeImage ?? (async () => create(RemoveContainerImageResponseSchema, {})),
    ),
    pruneImages: vi.fn(
      options.pruneImages ??
        (async () =>
          create(PruneContainerImagesResponseSchema, {
            deleted: ['img-1', 'img-2'],
            reclaimedBytes: 4096n,
          })),
    ),
  };
  const toast = { success: vi.fn(), error: vi.fn() };
  const dialog = {
    confirm: vi.fn(() => of(options.confirm ?? true)),
    open: vi.fn((component: unknown) =>
      component === PruneImagesDialog ? { closed: of(options.pruneChoice) } : { closed: of(undefined) },
    ),
  };
  TestBed.configureTestingModule({
    providers: [
      { provide: ContainersApi, useValue: api },
      { provide: ZToast, useValue: toast },
      { provide: ZDialog, useValue: dialog },
      { provide: CONTAINERS_SETTINGS, useValue: DEFAULT_CONTAINERS_SETTINGS },
    ],
  });
  const fixture = TestBed.createComponent(ContainerImages);
  fixture.componentRef.setInput('serverId', 'srv-1');
  fixture.componentRef.setInput('canWrite', options.canWrite ?? true);
  if (waitForInitial) {
    await settle(fixture);
  } else {
    fixture.detectChanges();
  }
  return { fixture, el: fixture.nativeElement as HTMLElement, api, toast, dialog };
}

describe('ContainerImages', () => {
  const T = TEXTE.container.images;

  it('hides pull form, prune, and remove actions for read-only users', async () => {
    const { el } = await setup({ canWrite: false });
    expect(el.querySelector('#ct-pull-ref')).toBeNull();
    expect(el.textContent).not.toContain(T.aufraeumen);
    expect(el.querySelector(`button[aria-label="${T.entfernen('nginx:1.27')}"]`)).toBeNull();
    expect(el.textContent).toContain('nginx:1.27');
  });

  it('shows pull form, prune, and remove actions for writable users', async () => {
    const { el } = await setup({ canWrite: true });
    expect(el.querySelector('#ct-pull-ref')).not.toBeNull();
    expect(el.textContent).toContain(T.aufraeumen);
    expect(el.querySelector(`button[aria-label="${T.entfernen('nginx:1.27')}"]`)).not.toBeNull();
    expect(el.textContent).toContain(T.ohneTag);
    expect(el.textContent).toContain(T.unbenutzt);
  });

  it('shows loading skeletons before initial images arrive', async () => {
    const pending = deferred<ContainerImage[]>();
    const { fixture, el } = await setup({ listImages: () => pending.promise }, false);
    expect(el.querySelectorAll('z-skeleton').length).toBeGreaterThan(0);

    pending.resolve([]);
    await settle(fixture);
    expect(el.textContent).toContain(T.leer);
  });

  it('renders load error alert and reloads on retry', async () => {
    let calls = 0;
    const { fixture, el, api } = await setup({
      listImages: async () => {
        calls++;
        if (calls === 1) {
          throw new ConnectError('offline', Code.Unavailable);
        }
        return [testImage()];
      },
    });
    expect(el.textContent).toContain(T.ladeFehler);
    expect(el.textContent).toContain(TEXTE.container.fehler.offline);

    const retryBtn = [...el.querySelectorAll('button')].find(
      (b) => b.textContent?.trim() === TEXTE.container.erneutLaden,
    ) as HTMLButtonElement;
    retryBtn.click();
    await settle(fixture);

    expect(api.listImages).toHaveBeenCalledTimes(2);
    expect(el.textContent).toContain('nginx:1.27');
  });

  it('validates image reference for empty, invalid, too long, and valid values', async () => {
    const { fixture, el } = await setup();
    const input = el.querySelector('#ct-pull-ref') as HTMLInputElement;
    const submitBtn = el.querySelector('form button[type="submit"]') as HTMLButtonElement;

    expect(submitBtn.disabled).toBe(true);
    expect(el.textContent).not.toContain(T.referenzUngueltig);

    input.value = 'Nginx;rm';
    input.dispatchEvent(new Event('input'));
    fixture.detectChanges();
    expect(submitBtn.disabled).toBe(true);
    expect(el.textContent).toContain(T.referenzUngueltig);

    const max = DEFAULT_CONTAINERS_SETTINGS.patterns.imageRefMaxLength;
    input.value = 'a'.repeat(max + 1);
    input.dispatchEvent(new Event('input'));
    fixture.detectChanges();
    expect(submitBtn.disabled).toBe(true);
    expect(el.textContent).toContain(T.referenzZuLang(max));

    input.value = '  alpine:3.20  ';
    input.dispatchEvent(new Event('input'));
    fixture.detectChanges();
    expect(submitBtn.disabled).toBe(false);
    expect(el.textContent).not.toContain(T.referenzUngueltig);
  });

  it('pulls a trimmed image reference, shows output, toasts, clears input, and reloads', async () => {
    const { fixture, el, api, toast } = await setup();
    const initialLoads = api.listImages.mock.calls.length;
    const input = el.querySelector('#ct-pull-ref') as HTMLInputElement;
    input.value = '  alpine:3.20  ';
    input.dispatchEvent(new Event('input'));
    fixture.detectChanges();

    await fixture.componentInstance.pull();
    await settle(fixture);

    expect(api.pullImage).toHaveBeenCalledWith('srv-1', 'alpine:3.20');
    expect(toast.success).toHaveBeenCalledWith(T.gezogen('alpine:3.20'));
    expect(el.querySelector(`[aria-label="${T.ausgabe}"]`)?.textContent).toContain(
      'Status: Downloaded',
    );
    expect(input.value).toBe('');
    expect(api.listImages.mock.calls.length).toBeGreaterThan(initialLoads);
  });

  it('ignores invalid pull submit and reports pull failure with detail', async () => {
    const { fixture, el, api, toast } = await setup({
      pullImage: async () => {
        throw new ConnectError('registry timeout', Code.FailedPrecondition);
      },
    });
    await fixture.componentInstance.pull();
    expect(api.pullImage).not.toHaveBeenCalled();

    const input = el.querySelector('#ct-pull-ref') as HTMLInputElement;
    input.value = 'alpine:3.20';
    input.dispatchEvent(new Event('input'));
    fixture.detectChanges();

    await fixture.componentInstance.pull();
    fixture.detectChanges();
    expect(toast.error).toHaveBeenCalledWith(
      `${TEXTE.container.fehler.abgelehnt} (registry timeout)`,
      { title: T.ziehenFehler('alpine:3.20') },
    );
    expect((el.querySelector('form button[type="submit"]') as HTMLButtonElement).disabled).toBe(
      false,
    );
  });

  it('removes an image only after confirmation and reports errors', async () => {
    const canceled = await setup({ confirm: false });
    const delBtn = canceled.el.querySelector(
      `button[aria-label="${T.entfernen('nginx:1.27')}"]`,
    ) as HTMLButtonElement;
    delBtn.click();
    await settle(canceled.fixture);
    expect(canceled.api.removeImage).not.toHaveBeenCalled();
    TestBed.resetTestingModule();

    const ok = await setup({ confirm: true });
    const okLoads = ok.api.listImages.mock.calls.length;
    (
      ok.el.querySelector(
        `button[aria-label="${T.entfernen('nginx:1.27')}"]`,
      ) as HTMLButtonElement
    ).click();
    await settle(ok.fixture);
    expect(ok.api.removeImage).toHaveBeenCalledWith('srv-1', 'sha256:' + 'aa'.repeat(32), false);
    expect(ok.toast.success).toHaveBeenCalledWith(T.entfernt('nginx:1.27'));
    expect(ok.api.listImages.mock.calls.length).toBeGreaterThan(okLoads);
    TestBed.resetTestingModule();

    const fail = await setup({
      confirm: true,
      removeImage: async () => {
        throw new ConnectError('in use', Code.Aborted);
      },
    });
    (
      fail.el.querySelector(
        `button[aria-label="${T.entfernen('nginx:1.27')}"]`,
      ) as HTMLButtonElement
    ).click();
    await settle(fail.fixture);
    expect(fail.toast.error).toHaveBeenCalledWith(`${TEXTE.container.fehler.konflikt} (in use)`, {
      title: T.entfernenFehler('nginx:1.27'),
    });
  });

  it('prunes images according to dialog choice and handles dismiss and error', async () => {
    const dismissed = await setup({ pruneChoice: undefined });
    await dismissed.fixture.componentInstance.prune();
    expect(dismissed.dialog.open).toHaveBeenCalledWith(PruneImagesDialog);
    expect(dismissed.api.pruneImages).not.toHaveBeenCalled();
    TestBed.resetTestingModule();

    const ok = await setup({ pruneChoice: { all: true } });
    const okLoads = ok.api.listImages.mock.calls.length;
    await ok.fixture.componentInstance.prune();
    await settle(ok.fixture);
    expect(ok.api.pruneImages).toHaveBeenCalledWith('srv-1', true);
    expect(ok.toast.success).toHaveBeenCalledWith(expect.stringContaining('2 Images entfernt'));
    expect(ok.api.listImages.mock.calls.length).toBeGreaterThan(okLoads);
    TestBed.resetTestingModule();

    const fail = await setup({
      pruneChoice: { all: false },
      pruneImages: async () => {
        throw new ConnectError('boom', Code.PermissionDenied);
      },
    });
    await fail.fixture.componentInstance.prune();
    expect(fail.toast.error).toHaveBeenCalledWith(TEXTE.container.fehler.keineBerechtigung, {
      title: T.aufraeumenFehler,
    });
  });
});
