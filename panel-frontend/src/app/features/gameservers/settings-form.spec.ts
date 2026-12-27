import { create } from '@bufbuild/protobuf';
import { TestBed } from '@angular/core/testing';
import {
  GameserverSettingSchemaSchema,
  GameserverSettingType,
  type GameserverTemplate,
} from '../../../gen/zenitdeck/api/v1/gameservers_pb';
import { TEXTE } from '../../i18n/texte';
import { SettingsForm } from './settings-form';
import { testTemplate } from './testing';

const T = TEXTE.gameserver.einstellungen;

function setup(
  opts: {
    template?: GameserverTemplate;
    values?: Record<string, string>;
    errors?: Record<string, string>;
    mode?: 'create' | 'edit';
    storedSecrets?: string[];
    resetKeys?: Set<string>;
    idPrefix?: string;
  } = {},
) {
  TestBed.configureTestingModule({});
  const fixture = TestBed.createComponent(SettingsForm);
  const template = opts.template ?? testTemplate();
  const values = opts.values ?? {
    eula: 'true',
    motd: 'Hello',
    max_players: '20',
    port: '25565',
    rcon_password: '',
    pvp: 'true',
    level_name: 'world',
  };
  fixture.componentRef.setInput('template', template);
  fixture.componentRef.setInput('values', values);
  if (opts.errors) {
    fixture.componentRef.setInput('errors', opts.errors);
  }
  if (opts.mode) {
    fixture.componentRef.setInput('mode', opts.mode);
  }
  if (opts.storedSecrets) {
    fixture.componentRef.setInput('storedSecrets', opts.storedSecrets);
  }
  if (opts.resetKeys) {
    fixture.componentRef.setInput('resetKeys', opts.resetKeys);
  }
  if (opts.idPrefix) {
    fixture.componentRef.setInput('idPrefix', opts.idPrefix);
  }
  const valueChanges: Record<string, string>[] = [];
  const resetToggles: string[] = [];
  fixture.componentInstance.valuesChange.subscribe((v) => valueChanges.push(v));
  fixture.componentInstance.toggleReset.subscribe((k) => resetToggles.push(k));
  fixture.detectChanges();
  return { fixture, el: fixture.nativeElement as HTMLElement, values, valueChanges, resetToggles };
}

describe('SettingsForm', () => {
  it('renders bool, enum, text, and secret fields in create mode without reset buttons', () => {
    const template = testTemplate({
      settings: [
        ...testTemplate().settings,
        create(GameserverSettingSchemaSchema, {
          key: 'difficulty',
          label: 'Difficulty',
          description: 'World difficulty',
          type: GameserverSettingType.ENUM,
          options: ['easy', 'hard'],
          defaultValue: 'easy',
          required: false,
        }),
      ],
    });
    const { el, fixture } = setup({
      template,
      idPrefix: 'gs-create',
      values: { eula: 'true', motd: 'Hello', pvp: 'true', level_name: 'world', difficulty: 'easy' },
    });

    const eula = el.querySelector('#gs-create-eula') as HTMLSelectElement;
    expect(eula.options.length).toBe(1);
    expect(eula.value).toBe('true');

    const difficulty = el.querySelector('#gs-create-difficulty') as HTMLSelectElement;
    expect(difficulty.options.length).toBe(3);
    expect(el.textContent).toContain('World difficulty');

    const rcon = el.querySelector('#gs-create-rcon_password') as HTMLInputElement;
    expect(rcon.type).toBe('password');
    expect(el.textContent).toContain(T.geheimNeu);

    const world = el.querySelector('#gs-create-level_name') as HTMLInputElement;
    expect(world.readOnly).toBe(false);

    const pvp = el.querySelector('input[type="checkbox"]') as HTMLInputElement;
    expect(pvp.checked).toBe(true);

    expect(el.querySelectorAll('button[aria-pressed]').length).toBe(0);
    expect(el.textContent).not.toContain(T.standard('true'));
    fixture.destroy();
  });

  it('shows empty option for required enum when current value is empty', () => {
    const { el, fixture } = setup({
      values: { eula: '', motd: 'Hello', pvp: 'false', level_name: 'world' },
    });
    const eula = el.querySelector('#gs-setting-eula') as HTMLSelectElement;
    expect([...eula.options].map((o) => o.value)).toEqual(['', 'true']);
    fixture.destroy();
  });

  it('locks immutable fields, shows stored secret hint, and handles reset keys in edit mode', () => {
    const { el, resetToggles, fixture } = setup({
      mode: 'edit',
      idPrefix: 'gs-edit',
      storedSecrets: ['rcon_password'],
      resetKeys: new Set(['motd', 'eula', 'pvp']),
    });

    const world = el.querySelector('#gs-edit-level_name') as HTMLInputElement;
    expect(world.readOnly).toBe(true);
    expect(el.textContent).toContain(T.unveraenderlich);
    expect(el.querySelector(`button[aria-label="${T.zuruecksetzen}: World"]`)).toBeNull();

    expect(el.textContent).toContain(T.geheim);

    const motd = el.querySelector('#gs-edit-motd') as HTMLInputElement;
    expect(motd.readOnly).toBe(true);
    const eula = el.querySelector('#gs-edit-eula') as HTMLSelectElement;
    expect(eula.disabled).toBe(true);
    const pvp = el.querySelector('input[type="checkbox"]') as HTMLInputElement;
    expect(pvp.disabled).toBe(true);

    const motdReset = el.querySelector(
      `button[aria-label="${T.zuruecksetzen}: MOTD"]`,
    ) as HTMLButtonElement;
    expect(motdReset.getAttribute('aria-pressed')).toBe('true');

    const portReset = el.querySelector(
      `button[aria-label="${T.zuruecksetzen}: Port"]`,
    ) as HTMLButtonElement;
    expect(portReset.getAttribute('aria-pressed')).toBe('false');
    portReset.click();
    expect(resetToggles).toEqual(['port']);
    fixture.destroy();
  });

  it('emits cloned valuesChange for bool, enum, and text edits', () => {
    const { el, values, valueChanges, fixture } = setup({
      values: { eula: '', motd: 'Hello', pvp: 'false' },
    });

    const pvp = el.querySelector('input[type="checkbox"]') as HTMLInputElement;
    pvp.click();
    const eula = el.querySelector('#gs-setting-eula') as HTMLSelectElement;
    eula.value = 'true';
    eula.dispatchEvent(new Event('change'));
    const motd = el.querySelector('#gs-setting-motd') as HTMLInputElement;
    motd.value = 'Welcome';
    motd.dispatchEvent(new Event('input'));

    expect(valueChanges).toEqual([
      { eula: '', motd: 'Hello', pvp: 'true' },
      { eula: 'true', motd: 'Hello', pvp: 'false' },
      { eula: '', motd: 'Welcome', pvp: 'false' },
    ]);
    expect(values['motd']).toBe('Hello');
    fixture.destroy();
  });

  it('renders validation errors for enum and text fields', () => {
    const { el, fixture } = setup({
      errors: { eula: T.pflicht, port: T.port },
    });
    expect(el.textContent).toContain(T.pflicht);
    expect(el.textContent).toContain(T.port);
    const port = el.querySelector('#gs-setting-port') as HTMLInputElement;
    expect(port.getAttribute('aria-invalid')).toBe('true');
    fixture.destroy();
  });
});
