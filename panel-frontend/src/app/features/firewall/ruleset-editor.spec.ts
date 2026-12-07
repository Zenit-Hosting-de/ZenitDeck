import { Component, signal } from '@angular/core';
import { TestBed } from '@angular/core/testing';
import { of } from 'rxjs';
import { ZDialog } from 'zenit-ui';
import { toDraft, toDraftRule, type Draft } from './firewall-model';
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
    backend="nftables"
  />`,
})
class Host {
  readonly draft = signal<Draft>(toDraft(testRuleset()));
  readonly readonly = signal(false);
}

async function setup(readonly = false, dialogResult?: unknown) {
  const dialog = { open: vi.fn(() => ({ closed: of(dialogResult) })) };
  TestBed.configureTestingModule({ providers: [{ provide: ZDialog, useValue: dialog }] });
  const fixture = TestBed.createComponent(Host);
  fixture.componentInstance.readonly.set(readonly);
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
    const { fixture, el, dialog, comments } = await setup(false, added);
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

  it('shows no actions when read-only', async () => {
    const { el } = await setup(true);
    expect(el.querySelector('[data-testid="rule-add"]')).toBeNull();
    expect(el.querySelector(`button[aria-label="${T.entfernen(1)}"]`)).toBeNull();
    expect(el.querySelector('select')).toBeNull();
    expect(el.textContent).toContain('Verwerfen');
  });
});
