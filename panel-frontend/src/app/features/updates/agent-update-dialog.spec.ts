import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import { TestBed } from '@angular/core/testing';
import {
  AgentUpdateDialog,
  toAgentUpdateChoice,
  type AgentUpdateServer,
} from './agent-update-dialog';
import { DEFAULT_UPDATES_SETTINGS, UPDATES_SETTINGS } from './updates-settings';
import { TEXTE } from '../../i18n/texte';

const D = TEXTE.updates.agent.dialog;

const SERVERS: AgentUpdateServer[] = [
  { id: 'a', name: 'web-01', version: '0.2.0' },
  { id: 'b', name: 'db-01', version: '0.1.0' },
];

async function setup(servers: AgentUpdateServer[] = SERVERS, maxServers = 1000) {
  const ref = { close: vi.fn() };
  TestBed.configureTestingModule({
    providers: [
      { provide: DialogRef, useValue: ref },
      { provide: DIALOG_DATA, useValue: { servers } },
      {
        provide: UPDATES_SETTINGS,
        useValue: {
          ...DEFAULT_UPDATES_SETTINGS,
          agentUpdate: { ...DEFAULT_UPDATES_SETTINGS.agentUpdate, maxServers },
        },
      },
    ],
  });
  const fixture = TestBed.createComponent(AgentUpdateDialog);
  await fixture.whenStable();
  fixture.detectChanges();
  const el = fixture.nativeElement as HTMLElement;
  const settle = async () => {
    await fixture.whenStable();
    fixture.detectChanges();
  };
  const type = async (selector: string, value: string) => {
    const input = el.querySelector<HTMLInputElement>(selector)!;
    input.value = value;
    input.dispatchEvent(new Event('input'));
    await settle();
  };
  const checkDowngrade = async () => {
    el.querySelector<HTMLInputElement>('z-checkbox input[type=checkbox]')!.click();
    await settle();
  };
  const submitForm = async () => {
    el.querySelector('form')!.dispatchEvent(new Event('submit'));
    await settle();
  };
  return { el, ref, type, checkDowngrade, submitForm, settle };
}

describe('toAgentUpdateChoice', () => {
  it.each([
    [{ version: '', allowDowngrade: false, confirm: '' }, { version: '', allowDowngrade: false }],
    [{ version: ' latest ', allowDowngrade: false, confirm: '' }, { version: '', allowDowngrade: false }],
    [
      { version: ' 0.1.0 ', allowDowngrade: true, confirm: '0.1.0' },
      { version: '0.1.0', allowDowngrade: true },
    ],
  ])('converts %j', (model, want) => {
    expect(toAgentUpdateChoice(model)).toEqual(want);
  });
});

describe('AgentUpdateDialog', () => {
  it('updates to the newest release by default', async () => {
    const { el, ref, submitForm } = await setup();
    expect(el.querySelector('h2')?.textContent).toContain(D.titelMehrere(2));
    expect(el.querySelector('[data-testid="agent-update-servers"]')?.textContent).toContain(
      'web-01',
    );
    await submitForm();
    expect(ref.close).toHaveBeenCalledWith({ version: '', allowDowngrade: false });
  });

  it('names a single server in the title and rejects invalid versions', async () => {
    const { el, ref, type, submitForm } = await setup([SERVERS[0]]);
    expect(el.querySelector('h2')?.textContent).toContain(D.titelEiner('web-01'));
    await type('#agent-update-version', '-bad version');
    await submitForm();
    expect(ref.close).not.toHaveBeenCalled();
    expect(el.textContent).toContain(D.zielversionUngueltig);
  });

  it('shows the target per server and warns about skipped downgrades', async () => {
    const { el, ref, type, submitForm } = await setup();
    await type('#agent-update-version', '0.1.5');
    const list = el.querySelector('[data-testid="agent-update-servers"]')!.textContent!;
    expect(list).toContain(D.vonBis('0.2.0', '0.1.5'));
    expect(list).toContain(D.downgradeMarke);
    expect(el.textContent).toContain(D.downgradeErkannt(1));
    await submitForm();
    expect(ref.close).toHaveBeenCalledWith({ version: '0.1.5', allowDowngrade: false });
  });

  it('requires an explicit, retyped version for a downgrade', async () => {
    const { el, ref, type, checkDowngrade, submitForm } = await setup();
    await checkDowngrade();
    expect(el.textContent).toContain(D.downgradeWarnung);
    const submit = [...el.querySelectorAll('button')].find(
      (b) => b.textContent?.trim() === D.downgradeStarten,
    );
    expect(submit).toBeDefined();

    await submitForm();
    expect(ref.close).not.toHaveBeenCalled();
    expect(el.textContent).toContain(D.downgradeVersionNoetig);

    await type('#agent-update-version', '0.1.0');
    await type('#agent-update-confirm', '0.1.1');
    await submitForm();
    expect(ref.close).not.toHaveBeenCalled();
    expect(el.textContent).toContain(D.bestaetigungFalsch);

    await type('#agent-update-confirm', '0.1.0');
    await submitForm();
    expect(ref.close).toHaveBeenCalledWith({ version: '0.1.0', allowDowngrade: true });
  });

  it('refuses more servers than one request allows', async () => {
    const { el, ref, submitForm } = await setup(SERVERS, 1);
    expect(el.textContent).toContain(D.zuViele(1));
    await submitForm();
    expect(ref.close).not.toHaveBeenCalled();
  });

  it('lists at most a few servers by name', async () => {
    const many = Array.from({ length: 11 }, (_, i) => ({
      id: `s${i}`,
      name: `srv-${i}`,
      version: '0.1.0',
    }));
    const { el } = await setup(many);
    expect(el.textContent).toContain(D.weitere(3));
    expect(el.textContent).not.toContain('srv-10');
  });
});
