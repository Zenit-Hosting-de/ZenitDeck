import { DialogRef } from '@angular/cdk/dialog';
import { TestBed } from '@angular/core/testing';
import { By } from '@angular/platform-browser';
import { provideRouter } from '@angular/router';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import { Subject } from 'rxjs';
import { ZToast } from 'zenit-ui';
import {
  K8sAgentMode,
  K8sClusterStatus,
  KubernetesService,
  type CreateK8sImportRequest,
} from '../../../gen/zenitdeck/api/v1/kubernetes_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { PhCodeBlock } from '../../placeholders/code-block/code-block';
import { StepUp, StepUpCanceledError } from '../../shared/step-up/step-up';
import { buttonByText, settle, typeInto } from '../clusters/spec-helpers';
import { ImportDialog } from './import-dialog';
import { DEFAULT_KUBERNETES_SETTINGS, KUBERNETES_SETTINGS } from './kubernetes-settings';
import { testK8sCluster, ts } from './testing';
import { TEXTE } from '../../i18n/texte';

const T = TEXTE.kubernetes.import;

const pending = testK8sCluster({
  id: 'k9',
  name: 'edge',
  status: K8sClusterStatus.PENDING,
  agentConnected: false,
  version: '',
  nodeCount: 0,
  readyNodeCount: 0,
});

async function setup(
  opts: { failCreate?: boolean; failPoll?: boolean; expiresAt?: string; importPollMs?: number } = {},
) {
  const requests: CreateK8sImportRequest[] = [];
  let connected = false;
  let polls = 0;
  const transport = createRouterTransport((router) =>
    router.service(KubernetesService, {
      createImport: (req) => {
        requests.push(req);
        if (opts.failCreate) {
          throw new ConnectError('cluster name exists', Code.AlreadyExists);
        }
        return {
          cluster: pending,
          token: 'zdi_x',
          expiresAt: ts(opts.expiresAt ?? new Date(Date.now() + 3_600_000).toISOString()),
          manifestUrl: 'https://deck.example.org/import/zdi_x.yaml',
          kubectlCommand: 'kubectl apply -f https://deck.example.org/import/zdi_x.yaml',
        };
      },
      getCluster: () => {
        polls++;
        if (opts.failPoll) {
          throw new ConnectError('transient', Code.Unavailable);
        }
        return {
          cluster: connected
            ? testK8sCluster({ id: 'k9', name: 'edge', version: 'v1.31.2', nodeCount: 2 })
            : pending,
        };
      },
    }),
  );
  const ref = { close: vi.fn(), closed: new Subject<string | undefined>() };
  const toast = { success: vi.fn(), error: vi.fn() };
  const stepUp = { run: vi.fn(<R>(action: () => Promise<R>) => action()) };
  TestBed.configureTestingModule({
    providers: [
      provideRouter([]),
      { provide: CONNECT_TRANSPORT, useValue: transport },
      { provide: DialogRef, useValue: ref },
      { provide: ZToast, useValue: toast },
      { provide: StepUp, useValue: stepUp },
      {
        provide: KUBERNETES_SETTINGS,
        useValue: { ...DEFAULT_KUBERNETES_SETTINGS, importPollMs: opts.importPollMs ?? 10 },
      },
    ],
  });
  const fixture = TestBed.createComponent(ImportDialog);
  await settle(fixture);
  const el = fixture.nativeElement as HTMLElement;
  const submitForm = async () => {
    el.querySelector('form')!.dispatchEvent(new Event('submit', { cancelable: true }));
    await settle(fixture);
  };
  return {
    fixture,
    el,
    ref,
    toast,
    stepUp,
    requests,
    submitForm,
    connect: () => (connected = true),
    polls: () => polls,
  };
}

const text = (el: Element | null) => el?.textContent?.replace(/\s+/g, ' ').trim() ?? '';

describe('ImportDialog', () => {
  it.each([
    ['', T.nameFehlt],
    ['Prod', T.nameFormat],
    ['-prod', T.nameFormat],
    ['a'.repeat(64), T.nameZuLang(63)],
  ])('rejects the name %j', async (name, message) => {
    const { el, fixture, submitForm, requests } = await setup();
    typeInto(el.querySelector<HTMLInputElement>('#k8s-import-name')!, name);
    await settle(fixture);
    await submitForm();
    expect(requests).toEqual([]);
    expect(text(el)).toContain(message);
  });

  it('creates the import, shows the command and waits for the agent', async () => {
    const { el, fixture, submitForm, requests, connect, polls, ref } = await setup();
    typeInto(el.querySelector<HTMLInputElement>('#k8s-import-name')!, 'edge');
    el.querySelector<HTMLInputElement>('input[type="radio"][value="readonly"]')!.click();
    await settle(fixture);
    await submitForm();

    expect(requests.map((r) => ({ name: r.name, mode: r.mode }))).toEqual([
      { name: 'edge', mode: K8sAgentMode.READONLY },
    ]);
    const codes = [...el.querySelectorAll<HTMLTextAreaElement>('textarea')].map((t) => t.value);
    expect(codes).toContain('kubectl apply -f https://deck.example.org/import/zdi_x.yaml');
    expect(text(el.querySelector('[data-testid="import-status"]'))).toContain(T.wartet);
    expect(el.querySelector('[aria-current="step"]')?.textContent).toContain(T.schritte[1]);

    connect();
    await vi.waitFor(async () => {
      await settle(fixture, 1);
      expect(el.querySelector('[data-testid="import-connected"]')).not.toBeNull();
    });
    expect(polls()).toBeGreaterThan(0);
    expect(text(el.querySelector('[data-testid="import-connected"]'))).toContain(
      T.verbundenText('v1.31.2', 2),
    );
    buttonByText(el, T.fertig).click();
    expect(ref.close).toHaveBeenCalledWith('k9');
  });

  it('reports an expired token', async () => {
    const { el, fixture, submitForm } = await setup({ expiresAt: '2020-01-01T00:00:00Z' });
    typeInto(el.querySelector<HTMLInputElement>('#k8s-import-name')!, 'edge');
    await settle(fixture);
    await submitForm();
    expect(text(el.querySelector('[data-testid="import-status"]'))).toContain(T.abgelaufenTitel);
  });

  it('shows a failure and keeps the form', async () => {
    const { el, fixture, submitForm, ref } = await setup({ failCreate: true });
    typeInto(el.querySelector<HTMLInputElement>('#k8s-import-name')!, 'edge');
    await settle(fixture);
    await submitForm();
    expect(text(el)).toContain(T.fehler);
    expect(el.querySelector('#k8s-import-name')).not.toBeNull();
    buttonByText(el, T.abbrechen).click();
    expect(ref.close).toHaveBeenCalledWith(undefined);
  });

  it('creates the import behind the fresh second factor', async () => {
    const { el, fixture, submitForm, requests, stepUp } = await setup();
    typeInto(el.querySelector<HTMLInputElement>('#k8s-import-name')!, 'edge');
    await settle(fixture);
    await submitForm();
    expect(stepUp.run).toHaveBeenCalledTimes(1);
    expect(requests).toHaveLength(1);
  });

  it('keeps the form without an error when the step-up is canceled', async () => {
    const { el, fixture, submitForm, requests, stepUp } = await setup();
    stepUp.run.mockRejectedValue(new StepUpCanceledError());
    typeInto(el.querySelector<HTMLInputElement>('#k8s-import-name')!, 'edge');
    await settle(fixture);
    await submitForm();
    expect(requests).toEqual([]);
    expect(text(el)).not.toContain(T.fehler);
    expect(el.querySelector('#k8s-import-name')).not.toBeNull();
  });

  it('stops polling when destroyed or closed externally', async () => {
    const { el, fixture, submitForm, polls, ref } = await setup();
    typeInto(el.querySelector<HTMLInputElement>('#k8s-import-name')!, 'edge');
    await settle(fixture);
    await submitForm();
    await new Promise((r) => setTimeout(r, 30));
    const beforeClose = polls();
    expect(beforeClose).toBeGreaterThan(0);

    ref.closed.next(undefined);
    await new Promise((r) => setTimeout(r, 40));
    expect(polls()).toBe(beforeClose);
    fixture.destroy();
  });

  it('does not start polling if createImport resolves after destroy', async () => {
    const { el, fixture, submitForm, polls, stepUp } = await setup();
    let resolveCreate!: (v: unknown) => void;
    stepUp.run.mockReturnValue(new Promise<unknown>((r) => (resolveCreate = r)) as Promise<never>);

    typeInto(el.querySelector<HTMLInputElement>('#k8s-import-name')!, 'edge');
    await settle(fixture);
    await submitForm();

    fixture.destroy();
    resolveCreate({
      cluster: pending,
      token: 'zdi_x',
      expiresAt: ts(new Date(Date.now() + 3_600_000).toISOString()),
      manifestUrl: 'https://deck.example.org/import/zdi_x.yaml',
      kubectlCommand: 'kubectl apply -f https://deck.example.org/import/zdi_x.yaml',
    });
    await new Promise((r) => setTimeout(r, 40));
    expect(polls()).toBe(0);
  });

  it('defaults to full mode, shows poll errors and handles copy feedback', async () => {
    const { el, fixture, submitForm, requests, toast } = await setup({
      failPoll: true,
      importPollMs: 0,
    });
    typeInto(el.querySelector<HTMLInputElement>('#k8s-import-name')!, 'edge');
    await settle(fixture);
    await submitForm();
    expect(requests[0].mode).toBe(K8sAgentMode.FULL);
    expect(text(el.querySelector('[data-testid="import-status"]'))).toContain(T.abfrageFehler);

    const block = fixture.debugElement.query(By.directive(PhCodeBlock))
      .componentInstance as PhCodeBlock;
    block.copied.emit();
    block.copyFailed.emit(new Error('denied'));
    expect(toast.success).toHaveBeenCalledWith(T.kopiert);
    expect(toast.error).toHaveBeenCalledWith(T.kopierenFehler);
  });

  it('pauses polling while hidden, resumes when visible and cleans up on destroy', async () => {
    let visibilityState: DocumentVisibilityState = 'visible';
    const descriptor = Object.getOwnPropertyDescriptor(document, 'visibilityState');
    Object.defineProperty(document, 'visibilityState', {
      configurable: true,
      get: () => visibilityState,
    });
    vi.useFakeTimers({ toFake: ['setInterval', 'clearInterval'] });
    try {
      const { el, fixture, submitForm, polls } = await setup({ importPollMs: 1000 });
      typeInto(el.querySelector<HTMLInputElement>('#k8s-import-name')!, 'edge');
      await settle(fixture);
      await submitForm();
      expect(polls()).toBe(1);

      await vi.advanceTimersByTimeAsync(1000);
      await settle(fixture);
      expect(polls()).toBe(2);

      visibilityState = 'hidden';
      document.dispatchEvent(new Event('visibilitychange'));
      await vi.advanceTimersByTimeAsync(5000);
      await settle(fixture);
      expect(polls()).toBe(2);

      visibilityState = 'visible';
      document.dispatchEvent(new Event('visibilitychange'));
      await settle(fixture);
      expect(polls()).toBe(3);

      fixture.destroy();
      await vi.advanceTimersByTimeAsync(3000);
      visibilityState = 'hidden';
      document.dispatchEvent(new Event('visibilitychange'));
      visibilityState = 'visible';
      document.dispatchEvent(new Event('visibilitychange'));
      expect(polls()).toBe(3);
    } finally {
      vi.useRealTimers();
      if (descriptor) {
        Object.defineProperty(document, 'visibilityState', descriptor);
      } else {
        delete (document as { visibilityState?: DocumentVisibilityState }).visibilityState;
      }
    }
  });
});
