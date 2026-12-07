import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import { signal } from '@angular/core';
import { TestBed } from '@angular/core/testing';
import { provideRouter } from '@angular/router';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import { of } from 'rxjs';
import { ZDialog, ZToast } from 'zenit-ui';
import { Role } from '../../../gen/zenitdeck/api/v1/auth_pb';
import {
  FirewallService,
  type CreateFirewallTemplateRequest,
  type PlanFirewallRequest,
  type UpdateFirewallTemplateRequest,
} from '../../../gen/zenitdeck/api/v1/firewall_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { Session } from '../../core/auth/session';
import { ApplyDialog } from './apply-dialog';
import { ServerPickDialog } from './server-pick-dialog';
import { buttonByLabel, find, settle, typeInto } from './spec-helpers';
import { TemplateDialog, descriptionError, templateNameError } from './template-dialog';
import { TemplatesPage } from './templates-page';
import { testPlan, testTemplate, testWarning } from './testing';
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
    { text: 'bell\u0007', error: D.beschreibungZeichen },
  ])('descriptionError', ({ text, error }) => {
    expect(descriptionError(text, 10)).toBe(error);
  });
});

function transportWith(calls: {
  plans: PlanFirewallRequest[];
  creates: CreateFirewallTemplateRequest[];
  updates: UpdateFirewallTemplateRequest[];
  deletes: string[];
}) {
  return createRouterTransport((router) =>
    router.service(FirewallService, {
      listTemplates: () => ({
        templates: [
          testTemplate(),
          testTemplate({ id: 'tpl-2', name: 'k3s node', description: 'Kubernetes' }),
        ],
      }),
      planFirewall: (req) => {
        calls.plans.push(req);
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
        return { template: testTemplate({ id: req.id, name: req.name }) };
      },
      deleteTemplate: (req) => {
        calls.deletes.push(req.id);
        return {};
      },
    }),
  );
}

function newCalls() {
  return {
    plans: [] as PlanFirewallRequest[],
    creates: [] as CreateFirewallTemplateRequest[],
    updates: [] as UpdateFirewallTemplateRequest[],
    deletes: [] as string[],
  };
}

describe('TemplatesPage', () => {
  async function setup(role = Role.OPERATOR, results: unknown[] = []) {
    const calls = newCalls();
    const queue = [...results];
    const dialog = {
      open: vi.fn(() => ({ closed: of(queue.shift()) })),
      confirm: vi.fn(() => of(true)),
    };
    const toast = { success: vi.fn(), error: vi.fn() };
    TestBed.configureTestingModule({
      providers: [
        provideRouter([]),
        { provide: CONNECT_TRANSPORT, useValue: transportWith(calls) },
        { provide: ZDialog, useValue: dialog },
        { provide: ZToast, useValue: toast },
        { provide: Session, useValue: { user: signal({ role }) } },
      ],
    });
    const fixture = TestBed.createComponent(TemplatesPage);
    await settle(fixture, 6);
    return { fixture, el: fixture.nativeElement as HTMLElement, calls, dialog, toast };
  }

  it('lists the templates sorted by name', async () => {
    const { el } = await setup();
    expect(
      [...el.querySelectorAll('[data-testid="template-name"]')].map((n) => n.textContent?.trim()),
    ).toEqual(['k3s node', 'webserver']);
    expect(el.querySelector('[data-testid="template-new"]')).not.toBeNull();
  });

  it('hides all changes for the role readonly', async () => {
    const { el } = await setup(Role.READONLY);
    expect(el.querySelector('[data-testid="template-new"]')).toBeNull();
    expect(el.querySelector('[data-testid="template-apply"]')).toBeNull();
    expect(el.querySelector(`button[aria-label="${V.loeschen('webserver')}"]`)).toBeNull();
  });

  it('deletes a template after confirmation', async () => {
    const { fixture, el, calls, toast } = await setup();
    buttonByLabel(el, V.loeschen('webserver')).click();
    await settle(fixture, 6);
    expect(calls.deletes).toEqual(['tpl-1']);
    expect(toast.success).toHaveBeenCalledWith(V.geloescht('webserver'));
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
    fixture.destroy();
  });
});

describe('TemplateDialog', () => {
  async function setup(template?: ReturnType<typeof testTemplate>) {
    const calls = newCalls();
    const ref = { close: vi.fn() };
    TestBed.configureTestingModule({
      providers: [
        { provide: CONNECT_TRANSPORT, useValue: transportWith(calls) },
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

  it('creates a template with the edited ruleset', async () => {
    const { fixture, el, calls, ref, submit } = await setup();
    expect(el.textContent).toContain(D.titelNeu);
    await submit();
    expect(el.textContent).toContain(D.nameFehlt);
    expect(calls.creates).toHaveLength(0);

    typeInto(find(el, '#fw-template-name'), 'mail');
    typeInto(find(el, '#fw-template-description'), 'SMTP and IMAP');
    await settle(fixture);
    await submit();
    expect(calls.creates).toHaveLength(1);
    expect(calls.creates[0]).toEqual(
      expect.objectContaining({ name: 'mail', description: 'SMTP and IMAP' }),
    );
    expect(calls.creates[0]?.ruleset?.inputPolicy).toBe(2);
    expect(ref.close).toHaveBeenCalledWith(expect.objectContaining({ name: 'mail' }));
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

  it('updates an existing template with its rules', async () => {
    const { el, calls, ref, submit } = await setup(testTemplate());
    expect(find<HTMLInputElement>(el, '#fw-template-name').value).toBe('webserver');
    expect(el.querySelectorAll('[data-testid="rule-row"]')).toHaveLength(2);
    await submit();
    expect(calls.updates[0]).toEqual(expect.objectContaining({ id: 'tpl-1', name: 'webserver' }));
    expect(calls.updates[0]?.ruleset?.rules).toHaveLength(2);
    expect(ref.close).toHaveBeenCalled();
  });
});
