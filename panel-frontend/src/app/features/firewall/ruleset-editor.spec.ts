import { Component, signal } from '@angular/core';
import { TestBed } from '@angular/core/testing';
import { of } from 'rxjs';
import { ZDialog } from 'zenit-ui';
import { emptyDraft, toDraft, toDraftRule, type Draft } from './firewall-model';
import { DEFAULT_FIREWALL_SETTINGS, FIREWALL_SETTINGS } from './firewall-settings';
import { RulesetEditor } from './ruleset-editor';
import { buttonByLabel, find, settle, typeInto } from './spec-helpers';
import { testRule, testRuleset } from './testing';
import { TEXTE } from '../../i18n/texte';

const T = TEXTE.firewall.regeln;

@Component({
  imports: [RulesetEditor],
  template: `<app-firewall-ruleset-editor
    [(draft)]="draft"
    [readonly]="readonly()"
    [backend]="backend()"
  />`,
})
class Host {
  readonly draft = signal<Draft>(toDraft(testRuleset()));
  readonly readonly = signal(false);
  readonly backend = signal('nftables');
}

async function setup(options: {
  readonly?: boolean;
  dialogResult?: unknown;
  backend?: string;
  draft?: Draft;
  maxRules?: number;
} = {}) {
  const dialog = { open: vi.fn(() => ({ closed: of(options.dialogResult) })) };
  TestBed.configureTestingModule({
    providers: [
      { provide: ZDialog, useValue: dialog },
      ...(options.maxRules !== undefined
        ? [
            {
              provide: FIREWALL_SETTINGS,
              useValue: {
                ...DEFAULT_FIREWALL_SETTINGS,
                limits: { ...DEFAULT_FIREWALL_SETTINGS.limits, maxRules: options.maxRules },
              },
            },
          ]
        : []),
    ],
  });
  const fixture = TestBed.createComponent(Host);
  fixture.componentInstance.readonly.set(options.readonly ?? false);
  if (options.backend !== undefined) {
    fixture.componentInstance.backend.set(options.backend);
  }
  if (options.draft !== undefined) {
    fixture.componentInstance.draft.set(options.draft);
  }
  await settle(fixture);
  const el = fixture.nativeElement as HTMLElement;
  const comments = () =>
    [...el.querySelectorAll('[data-testid="rule-comment"]')].map((c) => c.textContent?.trim());
  return { fixture, el, dialog, host: fixture.componentInstance, comments };
}

describe('RulesetEditor', () => {
  it('shows policies and rules', async () => {
    const { el, comments } = await setup();
    expect(comments()).toEqual(['SSH admin', 'Web']);
    expect(
      [...el.querySelectorAll('[data-testid="rule-ports"]')].map((c) => c.textContent?.trim()),
    ).toEqual(['22', '80, 443']);
    expect(find<HTMLSelectElement>(el, 'select').value).toBe('drop');
    expect(el.querySelector('[data-testid="rule-count"]')?.textContent).toContain('2 Regeln');
  });

  it('reorders and removes rules in the draft', async () => {
    const { fixture, el, host, comments } = await setup();
    expect(buttonByLabel(el, T.nachOben(1)).disabled).toBe(true);
    expect(buttonByLabel(el, T.nachUnten(2)).disabled).toBe(true);
    buttonByLabel(el, T.nachUnten(1)).click();
    await settle(fixture);
    expect(comments()).toEqual(['Web', 'SSH admin']);
    buttonByLabel(el, T.entfernen(1)).click();
    await settle(fixture);
    expect(comments()).toEqual(['SSH admin']);
    expect(host.draft().rules).toHaveLength(1);
  });

  it('changes the default policies', async () => {
    const { fixture, el, host } = await setup();
    const [input, forward] = [...el.querySelectorAll<HTMLSelectElement>('select')];
    typeInto(input as HTMLSelectElement, 'accept');
    typeInto(forward as HTMLSelectElement, 'drop');
    await settle(fixture);
    expect(host.draft().inputPolicy).toBe('accept');
    expect(host.draft().forwardPolicy).toBe('drop');
  });

  it('adds a rule from the dialog and edits one in place', async () => {
    const added = toDraftRule(testRule({ id: '', comment: 'DNS', ports: [{ from: 53, to: 0 }] }));
    const { fixture, el, dialog, comments } = await setup({ dialogResult: added });
    find<HTMLButtonElement>(el, '[data-testid="rule-add"]').click();
    await settle(fixture);
    expect(dialog.open).toHaveBeenCalledTimes(1);
    expect(comments()).toEqual(['SSH admin', 'Web', 'DNS']);

    buttonByLabel(el, T.bearbeiten(1)).click();
    await settle(fixture);
    const data = (
      dialog.open.mock.calls[1] as unknown as [
        unknown,
        { data: { number: number; backend: string } },
      ]
    )[1].data;
    expect(data.number).toBe(1);
    expect(data.backend).toBe('nftables');
    // The dialog answered with the DNS rule again: rule 1 is replaced, which duplicates rule 3.
    expect(comments()).toEqual(['DNS', 'Web', 'DNS']);
    expect(el.querySelector('[data-testid="draft-error"]')?.textContent).toContain(T.doppelt(1, 3));
  });

  it('leaves the draft unchanged when RuleDialog is canceled', async () => {
    const { fixture, el, comments } = await setup({ dialogResult: undefined });
    find<HTMLButtonElement>(el, '[data-testid="rule-add"]').click();
    await settle(fixture);
    expect(comments()).toEqual(['SSH admin', 'Web']);
  });

  it('shows empty states, maxRules limit error and firewalld forward hint', async () => {
    const emptyEditable = await setup({ draft: emptyDraft(), backend: 'firewalld' });
    expect(emptyEditable.el.textContent).toContain(T.leerTitel);
    expect(emptyEditable.el.textContent).toContain(T.leerTextSchreibend);
    expect(emptyEditable.el.textContent).toContain(T.weiterleitungHinweis);

    TestBed.resetTestingModule();
    const emptyReadonly = await setup({ draft: emptyDraft(), readonly: true });
    expect(emptyReadonly.el.textContent).toContain(T.leerText);
    expect(emptyReadonly.el.textContent).not.toContain(T.weiterleitungHinweis);

    TestBed.resetTestingModule();
    const capped = await setup({ maxRules: 1 });
    expect(find<HTMLButtonElement>(capped.el, '[data-testid="rule-add"]').disabled).toBe(true);
    expect(find(capped.el, '[data-testid="draft-error"]').textContent).toContain(T.zuViele(1));
  });

  it('shows no actions when read-only', async () => {
    const { el } = await setup({ readonly: true });
    expect(el.querySelector('[data-testid="rule-add"]')).toBeNull();
    expect(el.querySelector(`button[aria-label="${T.entfernen(1)}"]`)).toBeNull();
    expect(el.querySelector('select')).toBeNull();
    expect(el.textContent).toContain('Verwerfen');
  });
});
