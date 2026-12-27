import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import { TestBed } from '@angular/core/testing';
import { FirewallDirection } from '../../../gen/zenitdeck/api/v1/firewall_pb';
import { toDraftRule, type DraftRule } from './firewall-model';
import { RuleDialog, type RuleDialogData } from './rule-dialog';
import { buttonByText, find, settle, typeInto } from './spec-helpers';
import { testRule } from './testing';
import { TEXTE } from '../../i18n/texte';

const D = TEXTE.firewall.regelDialog;

async function setup(data: RuleDialogData = { backend: 'nftables' }) {
  const ref = { close: vi.fn<(rule?: DraftRule) => void>() };
  TestBed.configureTestingModule({
    providers: [
      { provide: DialogRef, useValue: ref },
      { provide: DIALOG_DATA, useValue: data },
    ],
  });
  const fixture = TestBed.createComponent(RuleDialog);
  await settle(fixture);
  const el = fixture.nativeElement as HTMLElement;
  const submit = async () => {
    find<HTMLFormElement>(el, 'form').dispatchEvent(new Event('submit'));
    await settle(fixture);
  };
  return { fixture, el, ref, submit };
}

describe('RuleDialog', () => {
  it('creates a new rule from valid input', async () => {
    const { fixture, el, ref, submit } = await setup();
    expect(el.textContent).toContain(D.titelNeu);
    typeInto(find(el, '#fw-rule-ports'), '22, 8000-8100');
    typeInto(find(el, '#fw-rule-sources'), '192.0.2.0/24, 2001:db8::/32');
    typeInto(find(el, '#fw-rule-comment'), 'SSH admin');
    await settle(fixture);
    await submit();
    expect(ref.close).toHaveBeenCalledTimes(1);
    const rule = ref.close.mock.calls[0]?.[0];
    expect(rule).toEqual(
      expect.objectContaining({
        id: '',
        direction: 'in',
        action: 'accept',
        protocol: 'tcp',
        ports: [
          { from: 22, to: 22 },
          { from: 8000, to: 8100 },
        ],
        sources: ['192.0.2.0/24', '2001:db8::/32'],
        comment: 'SSH admin',
      }),
    );
  });

  it.each([
    { field: '#fw-rule-ports', value: '70000', error: '„70000“ ist kein gültiger Port' },
    {
      field: '#fw-rule-sources',
      value: '10.0.0.0/40',
      error: '„10.0.0.0/40“ ist keine gültige Adresse',
    },
    { field: '#fw-rule-sources', value: '0.0.0.0/0', error: 'passt auf jede Adresse' },
    { field: '#fw-rule-comment', value: 'ä', error: D.fehler.kommentarZeichen },
  ])('rejects $value in $field', async ({ field, value, error }) => {
    const { fixture, el, ref, submit } = await setup();
    typeInto(find(el, field), value);
    await settle(fixture);
    await submit();
    expect(ref.close).not.toHaveBeenCalled();
    expect(el.textContent).toContain(error);
  });

  it('keeps id and key when editing and disables ports for ICMP', async () => {
    const rule = toDraftRule(testRule());
    const { fixture, el, ref, submit } = await setup({ rule, number: 2, backend: 'ufw' });
    expect(el.textContent).toContain(D.titelBearbeiten(2));
    expect(find<HTMLInputElement>(el, '#fw-rule-ports').value).toBe('22');
    typeInto(find<HTMLSelectElement>(el, '#fw-rule-protocol'), 'icmp');
    await settle(fixture);
    expect(find<HTMLInputElement>(el, '#fw-rule-ports').disabled).toBe(true);
    expect(el.textContent).toContain(D.backendHinweisIcmp);
    await submit();
    const saved = ref.close.mock.calls[0]?.[0];
    expect(saved).toEqual(
      expect.objectContaining({ id: 'ssh', key: rule.key, protocol: 'icmp', ports: [] }),
    );
  });

  it('checks the address families of sources and destinations', async () => {
    const { fixture, el, ref, submit } = await setup();
    typeInto(find(el, '#fw-rule-sources'), '10.0.0.0/8');
    typeInto(find(el, '#fw-rule-destinations'), '2001:db8::1');
    await settle(fixture);
    await submit();
    expect(ref.close).not.toHaveBeenCalled();
    expect(el.textContent).toContain(D.fehler.familien);
  });

  it('shows firewalld outgoing hint, auto-opens advanced section with summary, and validates interface', async () => {
    const rule = toDraftRule(
      testRule({
        direction: FirewallDirection.OUT,
        destinations: ['10.0.0.1'],
        interface: 'eth0',
        log: true,
      }),
    );
    const { fixture, el, ref, submit } = await setup({ rule, number: 1, backend: 'firewalld' });
    expect(el.textContent).toContain('10.0.0.1, eth0, protokolliert');
    typeInto(find<HTMLSelectElement>(el, '#fw-rule-direction'), 'out');
    await settle(fixture);
    expect(el.textContent).toContain(D.backendHinweisAusgehend);

    typeInto(find(el, '#fw-rule-iface'), 'bad iface');
    await settle(fixture);
    await submit();
    expect(ref.close).not.toHaveBeenCalled();
    expect(el.textContent).toContain(D.fehler.schnittstelle);

    typeInto(find(el, '#fw-rule-iface'), 'wg0');
    typeInto(find<HTMLSelectElement>(el, '#fw-rule-protocol'), 'any');
    await settle(fixture);
    expect(find<HTMLInputElement>(el, '#fw-rule-ports').disabled).toBe(true);
    await submit();
    expect(ref.close).toHaveBeenCalledWith(
      expect.objectContaining({ direction: 'out', protocol: 'any', ports: [], iface: 'wg0', log: true }),
    );
  });

  it('shows empty advanced summary for a new rule', async () => {
    const { el } = await setup();
    expect(el.textContent).toContain(D.erweitertLeer);
  });

  it('closes without a result on cancel', async () => {
    const { el, ref } = await setup();
    buttonByText(el, D.abbrechen).click();
    expect(ref.close).toHaveBeenCalledWith();
  });
});
