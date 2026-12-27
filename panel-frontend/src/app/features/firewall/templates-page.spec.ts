import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import { signal } from '@angular/core';
import { TestBed } from '@angular/core/testing';
import { provideRouter } from '@angular/router';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import { of } from 'rxjs';
import { ZDialog, ZToast } from 'zenit-ui';
import { Role } from '../../../gen/zenitdeck/api/v1/auth_pb';
import {
  FirewallPolicy,
  FirewallService,
  type CreateFirewallTemplateRequest,
  type FirewallTemplate,
  type PlanFirewallRequest,
  type UpdateFirewallTemplateRequest,
} from '../../../gen/zenitdeck/api/v1/firewall_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { Session } from '../../core/auth/session';
import { ApplyDialog } from './apply-dialog';
import { ServerPickDialog } from './server-pick-dialog';
import { buttonByLabel, buttonByText, find, settle, typeInto } from './spec-helpers';
import { TemplateDialog, descriptionError, templateNameError } from './template-dialog';
import { TemplatesPage } from './templates-page';
import { testPlan, testRule, testRuleset, testTemplate, testWarning } from './testing';
import { TEXTE } from '../../i18n/texte';

const V = TEXTE.firewall.vorlagen;
const D = TEXTE.firewall.vorlageDialog;

describe('template validation', () => {
  it.each([
    { name: 'webserver', error: undefined },
    { name: '  ', error: D.nameFehlt },
    { name: 'a/b', error: D.nameFormat },
    { name: 'x'.repeat(64), error: D.nameLang(63) },
  ])('templateNameError("$name")', ({ name, error }) => {
    expect(templateNameError(name, 63)).toBe(error);
  });

  it.each([
    { text: 'One\ntwo\tx', error: undefined },
    { text: 'x'.repeat(11), error: D.beschreibungLang(10) },
    { text: '😀'.repeat(10), error: undefined },
    { text: '😀'.repeat(11), error: D.beschreibungLang(10) },
    { text: 'bell\u0007', error: D.beschreibungZeichen },
  ])('descriptionError', ({ text, error }) => {
    expect(descriptionError(text, 10)).toBe(error);
  });
});

interface TransportOptions {
  templates?: FirewallTemplate[];
  listError?: ConnectError;
  planError?: ConnectError;
  deleteError?: ConnectError;
  updateError?: ConnectError;
}

function transportWith(
  calls: {
    lists: number;
    plans: PlanFirewallRequest[];
    creates: CreateFirewallTemplateRequest[];
    updates: UpdateFirewallTemplateRequest[];
    deletes: string[];
  },
  options: TransportOptions = {},
) {
  let failListOnce = !!options.listError;
  return createRouterTransport((router) =>
    router.service(FirewallService, {
      listTemplates: () => {
        calls.lists++;
        if (failListOnce) {
          failListOnce = false;
          throw options.listError;
        }
        return {
          templates: options.templates ?? [
            testTemplate(),
            testTemplate({
              id: 'tpl-2',
              name: 'k3s node',
              description: 'Kubernetes',
              ruleset: testRuleset({ inputPolicy: FirewallPolicy.ACCEPT }),
              createdAt: undefined,
            }),
          ],
        };
      },
      planFirewall: (req) => {
        calls.plans.push(req);
        if (options.planError) {
          throw options.planError;
        }
        return testPlan({
          warnings: [testWarning({ code: 'kubernetes_blocked', kind: 3, port: 6443 })],
        });
      },
      createTemplate: (req) => {
        calls.creates.push(req);
        if (req.name === 'webserver') {
          throw new ConnectError('a template with this name exists', Code.AlreadyExists);
        }
        return { template: testTemplate({ id: 'tpl-3', name: req.name }) };
      },
      updateTemplate: (req) => {
        calls.updates.push(req);
        if (options.updateError) {
          throw options.updateError;
        }
        return { template: testTemplate({ id: req.id, name: req.name }) };
      },
      deleteTemplate: (req) => {
        calls.deletes.push(req.id);
        if (options.deleteError) {
          throw options.deleteError;
        }
        return {};
      },
    }),
  );
}

function newCalls() {
  return {
    lists: 0,
    plans: [] as PlanFirewallRequest[],
    creates: [] as CreateFirewallTemplateRequest[],
    updates: [] as UpdateFirewallTemplateRequest[],
    deletes: [] as string[],
  };
}

describe('TemplatesPage', () => {
  async function setup(
    role = Role.OPERATOR,
    results: unknown[] = [],
    options: TransportOptions & { confirmResult?: boolean } = {},
  ) {
    const calls = newCalls();
    const queue = [...results];
    const dialog = {
      open: vi.fn(() => ({ closed: of(queue.shift()) })),
      confirm: vi.fn(() => of(options.confirmResult ?? true)),
    };
    const toast = { success: vi.fn(), error: vi.fn() };
    TestBed.configureTestingModule({
      providers: [
        provideRouter([]),
        { provide: CONNECT_TRANSPORT, useValue: transportWith(calls, options) },
        { provide: ZDialog, useValue: dialog },
        { provide: ZToast, useValue: toast },
        { provide: Session, useValue: { user: signal({ role }) } },
      ],
    });
    const fixture = TestBed.createComponent(TemplatesPage);
    await settle(fixture, 6);
    return { fixture, el: fixture.nativeElement as HTMLElement, calls, dialog, toast };
  }

  it('lists the templates sorted by name with policy and fallback date', async () => {
    const { el } = await setup();
    expect(
      [...el.querySelectorAll('[data-testid="template-name"]')].map((n) => n.textContent?.trim()),
    ).toEqual(['k3s node', 'webserver']);
    expect(el.textContent).toContain(TEXTE.firewall.richtlinie.accept);
    expect(el.textContent).toContain(TEXTE.firewall.richtlinie.drop);
    expect(el.textContent).toContain('–');
    expect(el.querySelector('[data-testid="template-new"]')).not.toBeNull();
  });

  it('grants write actions for ADMIN and hides all changes for READONLY', async () => {
    const admin = await setup(Role.ADMIN);
    expect(admin.el.querySelector('[data-testid="template-new"]')).not.toBeNull();
    expect(admin.el.querySelector('[data-testid="template-apply"]')).not.toBeNull();

    TestBed.resetTestingModule();
    const readonly = await setup(Role.READONLY);
    expect(readonly.el.querySelector('[data-testid="template-new"]')).toBeNull();
    expect(readonly.el.querySelector('[data-testid="template-apply"]')).toBeNull();
    expect(readonly.el.querySelector(`button[aria-label="${V.loeschen('webserver')}"]`)).toBeNull();
  });

  it('shows skeleton while loading templates initially', async () => {
    let resolveTemplates!: (value: { templates: FirewallTemplate[] }) => void;
    const transport = createRouterTransport((router) =>
      router.service(FirewallService, {
        listTemplates: () =>
          new Promise<{ templates: FirewallTemplate[] }>((resolve) => {
            resolveTemplates = resolve;
          }),
      }),
    );
    TestBed.configureTestingModule({
      providers: [
        provideRouter([]),
        { provide: CONNECT_TRANSPORT, useValue: transport },
        { provide: ZDialog, useValue: { open: vi.fn(), confirm: vi.fn() } },
        { provide: ZToast, useValue: { success: vi.fn(), error: vi.fn() } },
        { provide: Session, useValue: { user: signal({ role: Role.OPERATOR }) } },
      ],
    });
    const fixture = TestBed.createComponent(TemplatesPage);
    fixture.detectChanges();
    await new Promise((r) => setTimeout(r, 0));
    fixture.detectChanges();
    expect((fixture.nativeElement as HTMLElement).querySelectorAll('z-skeleton').length).toBe(3);
    resolveTemplates({ templates: [] });
    await settle(fixture, 4);
    expect((fixture.nativeElement as HTMLElement).textContent).toContain(V.leerTitel);
    fixture.destroy();
  });

  it('shows empty state without create button for READONLY and with button for OPERATOR', async () => {
    const op = await setup(Role.OPERATOR, [], { templates: [] });
    expect(op.el.textContent).toContain(V.leerTitel);
    expect(buttonByText(op.el, V.neu)).toBeTruthy();

    TestBed.resetTestingModule();
    const ro = await setup(Role.READONLY, [], { templates: [] });
    expect(ro.el.textContent).toContain(V.leerTitel);
    expect(ro.el.querySelector('[data-testid="template-new"]')).toBeNull();
  });

  it('shows load error and retries on button click', async () => {
    const ctx = await setup(Role.OPERATOR, [], {
      listError: new ConnectError('panel down', Code.Unavailable),
    });
    expect(ctx.el.textContent).toContain(TEXTE.firewall.fehler.offline);
    buttonByText(ctx.el, TEXTE.firewall.erneutLaden).click();
    await settle(ctx.fixture, 6);
    expect(ctx.calls.lists).toBe(2);
    expect(ctx.el.querySelectorAll('[data-testid="template-row"]')).toHaveLength(2);
  });

  it('opens TemplateDialog on create and edit and reloads only when saved', async () => {
    const saved = testTemplate({ id: 'tpl-3', name: 'mail' });
    const ctx = await setup(Role.OPERATOR, [undefined, saved]);
    find<HTMLButtonElement>(ctx.el, '[data-testid="template-new"]').click();
    await settle(ctx.fixture, 6);
    expect(ctx.toast.success).not.toHaveBeenCalled();
    expect(ctx.calls.lists).toBe(1);

    buttonByLabel(ctx.el, V.bearbeiten('webserver')).click();
    await settle(ctx.fixture, 6);
    expect(ctx.toast.success).toHaveBeenCalledWith(V.gespeichert('mail'));
    expect(ctx.calls.lists).toBe(2);
  });

  it('deletes a template after confirmation and handles cancel and errors', async () => {
    const canceled = await setup(Role.OPERATOR, [], { confirmResult: false });
    buttonByLabel(canceled.el, V.loeschen('webserver')).click();
    await settle(canceled.fixture, 6);
    expect(canceled.calls.deletes).toHaveLength(0);

    TestBed.resetTestingModule();
    const failed = await setup(Role.OPERATOR, [], {
      deleteError: new ConnectError('still referenced', Code.FailedPrecondition),
    });
    buttonByLabel(failed.el, V.loeschen('webserver')).click();
    await settle(failed.fixture, 6);
    expect(failed.toast.error).toHaveBeenCalledWith(TEXTE.firewall.fehler.vorbedingung, {
      title: V.loeschenFehler,
    });

    TestBed.resetTestingModule();
    const { fixture, el, calls, toast } = await setup();
    buttonByLabel(el, V.loeschen('webserver')).click();
    await settle(fixture, 6);
    expect(calls.deletes).toEqual(['tpl-1']);
    expect(toast.success).toHaveBeenCalledWith(V.geloescht('webserver'));
  });

  it('clears the active plan when its template is deleted', async () => {
    const { fixture, el } = await setup(Role.OPERATOR, [{ id: 'srv-2', name: 'node-1' }]);
    buttonByLabel(el, V.anwenden('k3s node')).click();
    await settle(fixture, 6);
    expect(el.querySelector('[data-testid="plan-view"]')).not.toBeNull();
    buttonByLabel(el, V.loeschen('k3s node')).click();
    await settle(fixture, 6);
    expect(el.querySelector('[data-testid="plan-view"]')).toBeNull();
  });

  it('handles canceled ServerPickDialog, plan errors, and canceled ApplyDialog', async () => {
    const cancelPick = await setup(Role.OPERATOR, [undefined]);
    buttonByLabel(cancelPick.el, V.anwenden('k3s node')).click();
    await settle(cancelPick.fixture, 6);
    expect(cancelPick.calls.plans).toHaveLength(0);

    TestBed.resetTestingModule();
    const planFail = await setup(Role.OPERATOR, [{ id: 'srv-2', name: 'node-1' }], {
      planError: new ConnectError('backend unreachable', Code.Unavailable),
    });
    buttonByLabel(planFail.el, V.anwenden('k3s node')).click();
    await settle(planFail.fixture, 6);
    const err = find(planFail.el, '[data-testid="plan-error"]');
    expect(err.textContent).toContain(TEXTE.firewall.fehler.offline);
    expect(err.textContent).toContain('backend unreachable');

    TestBed.resetTestingModule();
    const cancelApply = await setup(Role.OPERATOR, [{ id: 'srv-2', name: 'node-1' }, undefined]);
    buttonByLabel(cancelApply.el, V.anwenden('k3s node')).click();
    await settle(cancelApply.fixture, 6);
    find<HTMLButtonElement>(cancelApply.el, '[data-testid="plan-apply"]').click();
    await settle(cancelApply.fixture, 6);
    expect(cancelApply.el.querySelector('[data-testid="plan-view"]')).not.toBeNull();
    expect(cancelApply.el.querySelector('[data-testid="apply-status"]')).toBeNull();
  });

  it('applies a template: server, plan with warnings, apply dialog, status', async () => {
    const { fixture, el, calls, dialog } = await setup(Role.OPERATOR, [
      { id: 'srv-2', name: 'node-1' },
      { applyId: 'apply-5', jobId: 'job-5', warnings: [] },
    ]);
    buttonByLabel(el, V.anwenden('k3s node')).click();
    await settle(fixture, 6);
    expect((dialog.open.mock.calls[0] as unknown as unknown[])[0]).toBe(ServerPickDialog);
    expect(calls.plans).toEqual([
      expect.objectContaining({ serverId: 'srv-2', templateName: 'k3s node' }),
    ]);
    const plan = find(el, '[data-testid="plan-view"]');
    expect(plan.textContent).toContain(V.planFuer('k3s node', 'node-1'));
    expect(find(el, '[data-testid="plan-warnings"]').textContent).toContain(
      'Ein Kubernetes-Port wird für alle Adressen blockiert.',
    );

    find<HTMLButtonElement>(el, '[data-testid="plan-apply"]').click();
    await settle(fixture, 6);
    const [component, config] = dialog.open.mock.calls[1] as unknown as [
      unknown,
      { data: Record<string, unknown> },
    ];
    expect(component).toBe(ApplyDialog);
    expect(config.data).toEqual(
      expect.objectContaining({
        serverId: 'srv-2',
        serverName: 'node-1',
        source: { templateName: 'k3s node' },
      }),
    );
    expect(el.querySelector('[data-testid="plan-view"]')).toBeNull();
    expect(el.querySelector('[data-testid="apply-status"]')).not.toBeNull();
    buttonByLabel(el, TEXTE.firewall.anwendung.schliessen).click();
    await settle(fixture);
    expect(el.querySelector('[data-testid="apply-status"]')).toBeNull();
    fixture.destroy();
  });
});

describe('TemplateDialog', () => {
  async function setup(template?: ReturnType<typeof testTemplate>, options: TransportOptions = {}) {
    const calls = newCalls();
    const ref = { close: vi.fn() };
    TestBed.configureTestingModule({
      providers: [
        { provide: CONNECT_TRANSPORT, useValue: transportWith(calls, options) },
        { provide: DialogRef, useValue: ref },
        { provide: DIALOG_DATA, useValue: { template } },
        { provide: ZDialog, useValue: { open: vi.fn() } },
      ],
    });
    const fixture = TestBed.createComponent(TemplateDialog);
    await settle(fixture);
    const el = fixture.nativeElement as HTMLElement;
    const submit = async () => {
      find<HTMLFormElement>(el, 'form').dispatchEvent(new Event('submit'));
      await settle(fixture, 6);
    };
    return { fixture, el, calls, ref, submit };
  }

  it('creates a template with the trimmed fields and edited ruleset', async () => {
    const { fixture, el, calls, ref, submit } = await setup();
    expect(el.textContent).toContain(D.titelNeu);
    await submit();
    expect(el.textContent).toContain(D.nameFehlt);
    expect(calls.creates).toHaveLength(0);

    typeInto(find(el, '#fw-template-name'), ' mail ');
    typeInto(find(el, '#fw-template-description'), ' SMTP and IMAP ');
    await settle(fixture);
    await submit();
    expect(calls.creates).toHaveLength(1);
    expect(calls.creates[0]).toEqual(
      expect.objectContaining({ name: 'mail', description: 'SMTP and IMAP' }),
    );
    expect(calls.creates[0]?.ruleset?.inputPolicy).toBe(2);
    expect(ref.close).toHaveBeenCalledWith(expect.objectContaining({ name: 'mail' }));
  });

  it('rejects invalid descriptions and disables saving when ruleset draft is invalid', async () => {
    const badDesc = await setup();
    typeInto(find(badDesc.el, '#fw-template-name'), 'mail');
    typeInto(find(badDesc.el, '#fw-template-description'), 'bad\u0007text');
    await settle(badDesc.fixture);
    await badDesc.submit();
    expect(badDesc.el.textContent).toContain(D.beschreibungZeichen);
    expect(badDesc.calls.creates).toHaveLength(0);

    TestBed.resetTestingModule();
    const dup = testTemplate({
      ruleset: testRuleset({
        rules: [testRule({ id: 'a' }), testRule({ id: 'b' })],
      }),
    });
    const invalidDraft = await setup(dup);
    expect(find<HTMLButtonElement>(invalidDraft.el, '[data-testid="template-save"]').disabled).toBe(
      true,
    );
    await invalidDraft.submit();
    expect(invalidDraft.calls.updates).toHaveLength(0);
  });

  it('shows a name conflict in the dialog', async () => {
    const { fixture, el, ref, submit } = await setup();
    typeInto(find(el, '#fw-template-name'), 'webserver');
    await settle(fixture);
    await submit();
    expect(ref.close).not.toHaveBeenCalled();
    expect(find(el, '[data-testid="template-error"]').textContent).toContain(
      TEXTE.firewall.fehler.existiert,
    );
  });

  it('updates an existing template and shows update errors in the dialog', async () => {
    const ok = await setup(testTemplate());
    expect(find<HTMLInputElement>(ok.el, '#fw-template-name').value).toBe('webserver');
    expect(ok.el.querySelectorAll('[data-testid="rule-row"]')).toHaveLength(2);
    await ok.submit();
    expect(ok.calls.updates[0]).toEqual(expect.objectContaining({ id: 'tpl-1', name: 'webserver' }));
    expect(ok.calls.updates[0]?.ruleset?.rules).toHaveLength(2);
    expect(ok.ref.close).toHaveBeenCalled();

    TestBed.resetTestingModule();
    const fail = await setup(testTemplate(), {
      updateError: new ConnectError('invalid ruleset', Code.InvalidArgument),
    });
    await fail.submit();
    expect(fail.ref.close).not.toHaveBeenCalled();
    expect(find(fail.el, '[data-testid="template-error"]').textContent).toContain(
      TEXTE.firewall.fehler.ungueltig,
    );

    buttonByText(fail.el, D.abbrechen).click();
    expect(fail.ref.close).toHaveBeenCalledWith();
  });
});
