import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import { TestBed } from '@angular/core/testing';
import { By } from '@angular/platform-browser';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import { ZToast } from 'zenit-ui';
import {
  KubernetesService,
  type CreateKubeconfigRequest,
} from '../../../gen/zenitdeck/api/v1/kubernetes_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { PhCodeBlock } from '../../placeholders/code-block/code-block';
import { StepUp, StepUpCanceledError } from '../../shared/step-up/step-up';
import { buttonByText, settle, typeInto } from '../clusters/spec-helpers';
import { KubeconfigDialog } from './kubeconfig-dialog';
import { DEFAULT_KUBERNETES_SETTINGS, KUBERNETES_SETTINGS } from './kubernetes-settings';
import { testToken } from './testing';
import { TEXTE } from '../../i18n/texte';

const T = TEXTE.kubernetes.kubeconfig;
const YAML = [
  'apiVersion: v1',
  'kind: Config',
  'clusters:',
  '- name: prod',
  '  cluster:',
  '    server: https://deck.example.org/k8s/clusters/k1',
  'users:',
  '- name: ada',
  '  user:',
  '    token: zdk_secret_123',
  '',
].join('\n');

async function setup(opts: { fail?: boolean; yaml?: string; omitExpiry?: boolean } = {}) {
  const requests: CreateKubeconfigRequest[] = [];
  const transport = createRouterTransport((router) =>
    router.service(KubernetesService, {
      createKubeconfig: (req) => {
        requests.push(req);
        if (opts.fail) {
          throw new ConnectError('denied', Code.PermissionDenied);
        }
        return {
          kubeconfig: opts.yaml ?? YAML,
          token: opts.omitExpiry ? testToken({ expiresAt: undefined }) : testToken(),
        };
      },
    }),
  );
  const ref = { close: vi.fn() };
  const toast = { success: vi.fn(), error: vi.fn() };
  const stepUp = { run: vi.fn(<R>(action: () => Promise<R>) => action()) };
  TestBed.configureTestingModule({
    providers: [
      { provide: CONNECT_TRANSPORT, useValue: transport },
      { provide: DialogRef, useValue: ref },
      { provide: DIALOG_DATA, useValue: { clusterId: 'k1', clusterName: 'prod' } },
      { provide: ZToast, useValue: toast },
      { provide: StepUp, useValue: stepUp },
      { provide: KUBERNETES_SETTINGS, useValue: DEFAULT_KUBERNETES_SETTINGS },
    ],
  });
  const fixture = TestBed.createComponent(KubeconfigDialog);
  await settle(fixture);
  const el = fixture.nativeElement as HTMLElement;
  const submitForm = async () => {
    el.querySelector('form')!.dispatchEvent(new Event('submit', { cancelable: true }));
    await settle(fixture);
  };
  return { fixture, el, ref, toast, stepUp, requests, submitForm };
}

describe('KubeconfigDialog', () => {
  afterEach(() => vi.restoreAllMocks());

  it('offers the configured lifetimes with the default preselected', async () => {
    const { el } = await setup();
    const select = el.querySelector<HTMLSelectElement>('#k8s-kubeconfig-ttl')!;
    expect([...select.options].map((o) => o.textContent?.trim())).toEqual([
      '1 Stunde',
      '8 Stunden',
      '1 Tag',
      '7 Tage',
    ]);
    expect(select.value).toBe('28800');
  });

  it('rejects a too long label', async () => {
    const { el, fixture, submitForm, requests } = await setup();
    typeInto(el.querySelector<HTMLInputElement>('#k8s-kubeconfig-name')!, 'x'.repeat(65));
    await settle(fixture);
    await submitForm();
    expect(requests).toEqual([]);
    expect(el.textContent).toContain(T.nameZuLang(64));
  });

  it('creates the kubeconfig, shows token and YAML once and downloads the file', async () => {
    const { el, fixture, submitForm, requests, ref, toast } = await setup();
    typeInto(el.querySelector<HTMLInputElement>('#k8s-kubeconfig-name')!, ' Laptop ');
    typeInto(el.querySelector<HTMLSelectElement>('#k8s-kubeconfig-ttl')!, '3600');
    await settle(fixture);
    await submitForm();

    expect(requests.map((r) => [r.clusterId, r.ttlSeconds, r.name])).toEqual([
      ['k1', 3600, 'Laptop'],
    ]);
    const codes = [...el.querySelectorAll<HTMLTextAreaElement>('textarea')].map((t) => t.value);
    expect(codes).toEqual(['zdk_secret_123', YAML]);
    expect(el.textContent).toContain(T.einmaligTitel);

    const createUrl = vi.spyOn(URL, 'createObjectURL').mockReturnValue('blob:x');
    vi.spyOn(URL, 'revokeObjectURL').mockImplementation(() => undefined);
    const click = vi.spyOn(HTMLAnchorElement.prototype, 'click').mockImplementation(function (
      this: HTMLAnchorElement,
    ) {
      expect(this.download).toBe('prod-kubeconfig.yaml');
      expect(this.href).toBe('blob:x');
    });
    buttonByText(el, T.herunterladen).click();
    expect(createUrl).toHaveBeenCalledTimes(1);
    expect(click).toHaveBeenCalledTimes(1);
    expect(toast.success).toHaveBeenCalledWith(T.heruntergeladen('prod-kubeconfig.yaml'));

    buttonByText(el, T.fertig).click();
    expect(ref.close).toHaveBeenCalledWith(true);
  });

  it('creates the token behind the fresh second factor', async () => {
    const { submitForm, requests, stepUp } = await setup();
    await submitForm();
    expect(stepUp.run).toHaveBeenCalledTimes(1);
    expect(requests).toHaveLength(1);
  });

  it('shows no token and no error when the step-up is canceled', async () => {
    const { el, submitForm, requests, stepUp } = await setup();
    stepUp.run.mockRejectedValue(new StepUpCanceledError());
    await submitForm();
    expect(requests).toEqual([]);
    expect(el.querySelectorAll('textarea')).toHaveLength(0);
    expect(el.textContent).not.toContain(T.fehler);
  });

  it('shows an error alert on API failure and closes with false when canceled', async () => {
    const { el, submitForm, ref } = await setup({ fail: true });
    await submitForm();
    expect(el.textContent).toContain(T.fehler);
    expect(el.querySelector('[data-testid="kubeconfig-result"]')).toBeNull();
    buttonByText(el, T.abbrechen).click();
    expect(ref.close).toHaveBeenCalledWith(false);
  });

  it('omits token block and expiry when unavailable and reports copy events', async () => {
    const { fixture, el, submitForm, toast } = await setup({
      yaml: 'apiVersion: v1\nkind: Config\n',
      omitExpiry: true,
    });
    await submitForm();
    expect(el.querySelectorAll('textarea')).toHaveLength(1);
    expect(el.textContent).not.toContain('Gültig bis');

    const block = fixture.debugElement.query(By.directive(PhCodeBlock))
      .componentInstance as PhCodeBlock;
    block.copied.emit();
    block.copyFailed.emit(new Error('denied'));
    expect(toast.success).toHaveBeenCalledWith(T.kopiert);
    expect(toast.error).toHaveBeenCalledWith(T.kopierenFehler);
  });
});
