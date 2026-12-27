import { TestBed } from '@angular/core/testing';
import { createRouterTransport } from '@connectrpc/connect';
import { ZToast } from 'zenit-ui';
import { K8sResourceService } from '../../../gen/zenitdeck/api/v1/k8sresources_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { StepUp } from '../../shared/step-up/step-up';
import { DEFAULT_K8S_EXPLORER_SETTINGS, K8S_EXPLORER_SETTINGS } from './k8s-explorer-settings';
import { SecretValues } from './secret-values';

function deferred<T>() {
  let resolve!: (v: T) => void;
  const promise = new Promise<T>((r) => (resolve = r));
  return { promise, resolve };
}

function setup(
  revealImpl?: () => Promise<{ isUtf8: boolean; value: string; valueBase64: string }>,
  hideMs = 5000,
) {
  const transport = createRouterTransport((router) =>
    router.service(K8sResourceService, {
      revealSecret: revealImpl ?? (() => ({ isUtf8: true, value: 's3cr3t', valueBase64: '' })),
    }),
  );
  const toast = { success: vi.fn(), error: vi.fn(), info: vi.fn() };
  const stepUp = { run: vi.fn(<R>(action: () => Promise<R>) => action()) };
  TestBed.configureTestingModule({
    providers: [
      { provide: CONNECT_TRANSPORT, useValue: transport },
      { provide: ZToast, useValue: toast },
      { provide: StepUp, useValue: stepUp },
      {
        provide: K8S_EXPLORER_SETTINGS,
        useValue: { ...DEFAULT_K8S_EXPLORER_SETTINGS, secretRevealHideMs: hideMs },
      },
    ],
  });
  const fixture = TestBed.createComponent(SecretValues);
  fixture.componentRef.setInput('clusterId', 'k1');
  fixture.componentRef.setInput('namespace', 'default');
  fixture.componentRef.setInput('name', 'db-creds');
  fixture.componentRef.setInput('keys', ['password']);
  fixture.componentRef.setInput('canReveal', true);
  fixture.detectChanges();
  const revealed = () =>
    (
      fixture.componentInstance as unknown as {
        revealed(): Readonly<Record<string, { value: string; binary: boolean }>>;
      }
    ).revealed();
  return { fixture, toast, stepUp, revealed };
}

describe('SecretValues', () => {
  afterEach(() => {
    vi.restoreAllMocks();
    vi.useRealTimers();
    TestBed.resetTestingModule();
  });

  it('auto-hides revealed values after secretRevealHideMs', async () => {
    vi.useFakeTimers();
    const { fixture, revealed } = setup(undefined, 1000);
    await fixture.componentInstance.reveal('password');
    expect(revealed()['password']).toEqual({ value: 's3cr3t', binary: false });

    vi.advanceTimersByTime(1000);
    expect(revealed()['password']).toBeUndefined();
  });

  it('clears active reveal timeouts on destroy', async () => {
    vi.useFakeTimers();
    const { fixture, revealed } = setup(undefined, 1000);
    const setSpy = vi.spyOn(globalThis, 'setTimeout');
    const clearSpy = vi.spyOn(globalThis, 'clearTimeout');
    const hideSpy = vi.spyOn(fixture.componentInstance, 'hide');

    await fixture.componentInstance.reveal('password');
    expect(revealed()['password']).toEqual({ value: 's3cr3t', binary: false });
    const callIndex = setSpy.mock.calls.findIndex((args) => args[1] === 1000);
    expect(callIndex).toBeGreaterThanOrEqual(0);
    const handle = setSpy.mock.results[callIndex]?.value;

    fixture.destroy();
    expect(clearSpy).toHaveBeenCalledWith(handle);
    expect(revealed()).toEqual({});

    vi.advanceTimersByTime(1000);
    expect(hideSpy).not.toHaveBeenCalled();
  });

  it('does not retain values or schedule a timeout if reveal resolves after destroy', async () => {
    vi.useFakeTimers();
    const pending = deferred<{ isUtf8: boolean; value: string; valueBase64: string }>();
    const { fixture, revealed } = setup(() => pending.promise, 1000);
    const setSpy = vi.spyOn(globalThis, 'setTimeout');
    const hideSpy = vi.spyOn(fixture.componentInstance, 'hide');

    const req = fixture.componentInstance.reveal('password');
    fixture.destroy();
    pending.resolve({ isUtf8: true, value: 'late-secret', valueBase64: '' });
    await req;

    expect(revealed()).toEqual({});
    expect(setSpy.mock.calls.filter((args) => args[1] === 1000)).toHaveLength(0);

    vi.advanceTimersByTime(1000);
    expect(hideSpy).not.toHaveBeenCalled();
  });

  it('ignores a reveal response if the target secret changed while in flight', async () => {
    vi.useFakeTimers();
    const pending = deferred<{ isUtf8: boolean; value: string; valueBase64: string }>();
    const { fixture, revealed } = setup(() => pending.promise, 1000);
    const setSpy = vi.spyOn(globalThis, 'setTimeout');

    const req = fixture.componentInstance.reveal('password');
    fixture.componentRef.setInput('name', 'other-secret');
    fixture.detectChanges();
    pending.resolve({ isUtf8: true, value: 'stale-secret', valueBase64: '' });
    await req;

    expect(revealed()).toEqual({});
    expect(setSpy.mock.calls.filter((args) => args[1] === 1000)).toHaveLength(0);
  });
});
