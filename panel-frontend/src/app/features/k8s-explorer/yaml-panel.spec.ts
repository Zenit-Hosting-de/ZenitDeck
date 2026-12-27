import { TestBed } from '@angular/core/testing';
import { create } from '@bufbuild/protobuf';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import { ZToast } from 'zenit-ui';
import {
  ApplyK8sResourceResponseSchema,
  K8sApplyResultSchema,
  K8sResourceService,
  type ApplyK8sResourceResponse,
} from '../../../gen/zenitdeck/api/v1/k8sresources_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { buttonByText, settle, typeInto } from '../clusters/spec-helpers';
import { K8sExplorerApi } from './k8s-explorer-api';
import { DEFAULT_K8S_EXPLORER_SETTINGS, K8S_EXPLORER_SETTINGS } from './k8s-explorer-settings';
import { YamlPanel, resultLines } from './yaml-panel';
import { TEXTE } from '../../i18n/texte';

const T = TEXTE.k8sExplorer.yaml;

function applyRes(
  results: { kind: string; name: string; error?: string }[],
): ApplyK8sResourceResponse {
  return create(ApplyK8sResourceResponseSchema, {
    results: results.map((r) => create(K8sApplyResultSchema, { kind: r.kind, name: r.name, error: r.error ?? '' })),
  });
}

describe('resultLines', () => {
  it('formats successful and failed apply results', () => {
    expect(
      resultLines([
        create(K8sApplyResultSchema, { kind: 'Pod', name: 'web-1', error: '' }),
        create(K8sApplyResultSchema, { kind: 'Service', name: 'web', error: 'invalid port' }),
      ]),
    ).toEqual([
      { text: T.ergebnis('Pod', 'web-1'), failed: false },
      { text: T.ergebnisFehler('Service', 'web', 'invalid port'), failed: true },
    ]);
  });
});

describe('YamlPanel', () => {
  afterEach(() => TestBed.resetTestingModule());

  function setup(
    opts: {
      yaml?: string;
      canChange?: boolean;
      masked?: boolean;
      maxYamlBytes?: number;
      diffMaxLines?: number;
    } = {},
  ) {
    const transport = createRouterTransport((router) =>
      router.service(K8sResourceService, {
        applyResource: () => ({ results: [] }),
      }),
    );
    const toast = { success: vi.fn(), error: vi.fn(), info: vi.fn() };
    TestBed.configureTestingModule({
      providers: [
        { provide: CONNECT_TRANSPORT, useValue: transport },
        { provide: ZToast, useValue: toast },
        {
          provide: K8S_EXPLORER_SETTINGS,
          useValue: {
            ...DEFAULT_K8S_EXPLORER_SETTINGS,
            maxYamlBytes: opts.maxYamlBytes ?? DEFAULT_K8S_EXPLORER_SETTINGS.maxYamlBytes,
            diffMaxLines: opts.diffMaxLines ?? DEFAULT_K8S_EXPLORER_SETTINGS.diffMaxLines,
          },
        },
      ],
    });
    const api = TestBed.inject(K8sExplorerApi);
    const applySpy = vi
      .spyOn(api, 'apply')
      .mockResolvedValue(applyRes([{ kind: 'ConfigMap', name: 'cfg' }]));

    const fixture = TestBed.createComponent(YamlPanel);
    fixture.componentRef.setInput('clusterId', 'k1');
    fixture.componentRef.setInput('namespace', 'default');
    fixture.componentRef.setInput('yaml', opts.yaml ?? 'kind: ConfigMap\nmetadata:\n  name: cfg\n');
    fixture.componentRef.setInput('label', 'ConfigMap cfg');
    fixture.componentRef.setInput('canChange', opts.canChange ?? true);
    fixture.componentRef.setInput('masked', opts.masked ?? false);
    const applied = vi.fn();
    fixture.componentInstance.applied.subscribe(applied);
    fixture.detectChanges();
    return { fixture, el: fixture.nativeElement as HTMLElement, applySpy, toast, applied };
  }

  it('shows edit button only when canChange is true and YAML is not masked', () => {
    const editable = setup({ canChange: true, masked: false });
    expect(editable.el.querySelector('[data-testid="code-view"]')?.textContent).toContain('name: cfg');
    expect(buttonByText(editable.el, T.bearbeiten)).toBeDefined();
    expect(editable.el.textContent).not.toContain(T.maskiert);
    TestBed.resetTestingModule();

    const readonlyUser = setup({ canChange: false, masked: false });
    expect(readonlyUser.el.querySelector('button')).toBeNull();
    expect(readonlyUser.el.textContent).not.toContain(T.maskiert);
    TestBed.resetTestingModule();

    const maskedSecret = setup({ canChange: true, masked: true });
    expect(maskedSecret.el.querySelector('button')).toBeNull();
    expect(maskedSecret.el.textContent).toContain(T.maskiert);
    TestBed.resetTestingModule();

    const maskedReadonly = setup({ canChange: false, masked: true });
    expect(maskedReadonly.el.querySelector('button')).toBeNull();
    expect(maskedReadonly.el.textContent).not.toContain(T.maskiert);
  });

  it('shows empty text when YAML is empty', () => {
    const { el } = setup({ yaml: '', canChange: false });
    expect(el.querySelector('[data-testid="code-view"]')).toBeNull();
    expect(el.textContent).toContain(T.leer);
  });

  it('notices unchanged draft without calling dry-run', async () => {
    const { fixture, el, applySpy } = setup();
    buttonByText(el, T.bearbeiten).click();
    await settle(fixture, 2);

    buttonByText(el, T.pruefen).click();
    await settle(fixture, 2);

    expect(applySpy).not.toHaveBeenCalled();
    expect(el.textContent).toContain(T.keineAenderung);
  });

  it('rejects oversized YAML based on UTF-8 byte length', async () => {
    const { fixture, el } = setup({ yaml: 'a', maxYamlBytes: 4 });
    buttonByText(el, T.bearbeiten).click();
    await settle(fixture, 2);

    // "äää" is 3 chars but 6 UTF-8 bytes.
    typeInto(el.querySelector<HTMLTextAreaElement>('[data-testid="code-editor"]')!, 'äää');
    await settle(fixture, 2);

    expect(buttonByText(el, T.pruefen).disabled).toBe(true);
    expect(el.textContent).toMatch(/größer als 4\sB/);
  });

  it('runs dry-run with force flag, shows diff (including truncation notice), and applies', async () => {
    const { fixture, el, applySpy, toast, applied } = setup({
      yaml: 'line1\nline2\nline3\n',
      diffMaxLines: 2,
    });
    buttonByText(el, T.bearbeiten).click();
    await settle(fixture, 2);

    typeInto(el.querySelector<HTMLTextAreaElement>('[data-testid="code-editor"]')!, 'line1\nchanged\nline3\n');
    el.querySelector<HTMLInputElement>('input[type="checkbox"]')!.click();
    await settle(fixture, 2);

    buttonByText(el, T.pruefen).click();
    await settle(fixture, 2);

    expect(applySpy).toHaveBeenCalledWith('k1', 'line1\nchanged\nline3\n', 'default', true, true);
    expect(el.textContent).toContain(T.pruefungOk);
    expect(el.textContent).toContain(T.diffGekuerzt);
    expect(el.querySelector('[data-testid="diff-view"]')?.textContent).toContain('+changed');

    buttonByText(el, T.anwenden).click();
    await settle(fixture, 2);

    expect(applySpy).toHaveBeenLastCalledWith('k1', 'line1\nchanged\nline3\n', 'default', false, true);
    expect(toast.success).toHaveBeenCalledWith(T.angewendet('cfg'));
    expect(applied).toHaveBeenCalledTimes(1);
    expect(buttonByText(el, T.bearbeiten)).toBeDefined();
  });

  it('stays in edit mode on per-document dry-run failure or RPC error', async () => {
    const { fixture, el, applySpy } = setup();
    applySpy.mockResolvedValueOnce(
      applyRes([{ kind: 'ConfigMap', name: 'cfg', error: 'bad field' }]),
    );
    buttonByText(el, T.bearbeiten).click();
    await settle(fixture, 2);

    typeInto(el.querySelector<HTMLTextAreaElement>('[data-testid="code-editor"]')!, 'kind: ConfigMap\n');
    await settle(fixture, 2);
    buttonByText(el, T.pruefen).click();
    await settle(fixture, 2);

    expect(el.querySelector('[data-testid="yaml-results"] li.k8s-yaml__failed')?.textContent).toContain(
      'bad field',
    );
    expect(el.querySelector('[data-testid="code-editor"]')).not.toBeNull();

    applySpy.mockRejectedValueOnce(new ConnectError('cluster is readonly', Code.FailedPrecondition));
    buttonByText(el, T.pruefen).click();
    await settle(fixture, 2);

    expect(el.querySelector('[data-testid="yaml-error"]')?.textContent).toContain(
      TEXTE.k8sExplorer.fehler.nurLesen,
    );
    expect(el.querySelector('[data-testid="yaml-error"]')?.textContent).toContain(
      'cluster is readonly',
    );
  });

  it('returns to edit mode and toasts error on partial apply failure or RPC error', async () => {
    const { fixture, el, applySpy, toast, applied } = setup();
    buttonByText(el, T.bearbeiten).click();
    await settle(fixture, 2);
    typeInto(el.querySelector<HTMLTextAreaElement>('[data-testid="code-editor"]')!, 'kind: ConfigMap\n');
    await settle(fixture, 2);
    buttonByText(el, T.pruefen).click();
    await settle(fixture, 2);

    // RPC error keeps user in checked view.
    applySpy.mockRejectedValueOnce(new ConnectError('conflict', Code.Aborted));
    buttonByText(el, T.anwenden).click();
    await settle(fixture, 2);
    expect(toast.error).toHaveBeenCalledWith(
      `${TEXTE.k8sExplorer.fehler.konflikt} (conflict)`,
      { title: T.anwendenFehler },
    );
    expect(applied).not.toHaveBeenCalled();
    expect(el.querySelector('[data-testid="diff-view"]')).not.toBeNull();

    // Per-document apply failure sends user back to editor with failed results.
    applySpy.mockResolvedValueOnce(
      applyRes([{ kind: 'ConfigMap', name: 'cfg', error: 'immutable' }]),
    );
    buttonByText(el, T.anwenden).click();
    await settle(fixture, 2);
    expect(el.querySelector('[data-testid="code-editor"]')).not.toBeNull();
    expect(el.querySelector('[data-testid="yaml-results"]')?.textContent).toContain('immutable');
    expect(toast.error).toHaveBeenCalledWith('immutable', { title: T.anwendenFehler });
    expect(applied).not.toHaveBeenCalled();
  });

  it('supports returning to editor from checked view and canceling back to view mode', async () => {
    const { fixture, el } = setup({ yaml: 'a: 1\n' });
    buttonByText(el, T.bearbeiten).click();
    await settle(fixture, 2);
    typeInto(el.querySelector<HTMLTextAreaElement>('[data-testid="code-editor"]')!, 'a: 2\n');
    await settle(fixture, 2);
    buttonByText(el, T.pruefen).click();
    await settle(fixture, 2);

    buttonByText(el, T.zurueckZumEditor).click();
    await settle(fixture, 2);
    expect(el.querySelector<HTMLTextAreaElement>('[data-testid="code-editor"]')?.value).toBe('a: 2\n');

    buttonByText(el, T.verwerfen).click();
    await settle(fixture, 2);
    expect(el.querySelector('[data-testid="code-view"]')?.textContent).toBe('a: 1\n');
    expect(el.querySelector('[data-testid="yaml-results"]')).toBeNull();
  });
});
