import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import type { Type } from '@angular/core';
import { TestBed } from '@angular/core/testing';
import { SudoMode } from '../../../gen/zenitdeck/api/v1/accounts_pb';
import { DEFAULT_ACCOUNTS_SETTINGS } from './accounts-settings';
import { DeleteUserDialog, type DeleteUserChoice } from './delete-user-dialog';
import { testGroup, testUser } from './testing';
import {
  UserDialog,
  initialUserModel,
  shellOptions,
  toUserDialogResult,
  type UserDialogData,
  type UserDialogResult,
  type UserModel,
} from './user-dialog';
import { TEXTE } from '../../i18n/texte';

const D = TEXTE.accounts.dialog;
const V = TEXTE.accounts.validierung;
const GROUPS = [testGroup('docker'), testGroup('adm'), testGroup('sudo')];

describe('toUserDialogResult', () => {
  const editData: UserDialogData = {
    mode: 'edit',
    serverName: 'web-01',
    user: testUser({ groups: ['docker', 'adm'], sudo: SudoMode.NONE }),
    groups: GROUPS,
  };
  const base = (): UserModel => initialUserModel(editData);

  it('creates with trimmed name, optional uid and sorted groups', () => {
    const data: UserDialogData = { mode: 'create', serverName: 'web-01', groups: GROUPS };
    const model = {
      ...initialUserModel(data),
      name: ' ada ',
      uid: '1500',
      groups: ['sudo', 'docker'],
      sudo: 'password' as const,
    };
    expect(toUserDialogResult(model, data)).toEqual({
      kind: 'create',
      params: {
        name: 'ada',
        uid: 1500,
        shell: '',
        comment: '',
        groups: ['docker', 'sudo'],
        createHome: true,
        sudo: SudoMode.PASSWORD,
      },
    });
  });

  it.each<{ name: string; change: Partial<UserModel>; want: UserDialogResult | undefined }>([
    { name: 'nothing', change: {}, want: undefined },
    {
      name: 'lock',
      change: { locked: true },
      want: {
        kind: 'edit',
        modify: {
          name: 'deploy',
          shell: undefined,
          comment: undefined,
          locked: true,
          addGroups: [],
          removeGroups: [],
        },
        sudo: undefined,
      },
    },
    {
      name: 'groups and shell',
      change: { groups: ['docker', 'sudo'], shell: '/bin/zsh' },
      want: {
        kind: 'edit',
        modify: {
          name: 'deploy',
          shell: '/bin/zsh',
          comment: undefined,
          locked: undefined,
          addGroups: ['sudo'],
          removeGroups: ['adm'],
        },
        sudo: undefined,
      },
    },
    {
      name: 'sudo only',
      change: { sudo: 'nopasswd' },
      want: { kind: 'edit', modify: undefined, sudo: SudoMode.NOPASSWD },
    },
  ])('edit: $name', ({ change, want }) => {
    expect(toUserDialogResult({ ...base(), ...change }, editData)).toEqual(want);
  });

  it('leaves groups alone when they could not be loaded', () => {
    const data = { ...editData, groups: undefined };
    expect(toUserDialogResult({ ...initialUserModel(data), groups: [] }, data)).toBeUndefined();
  });
});

describe('shellOptions', () => {
  it('adds an unknown current shell in front', () => {
    const shells = shellOptions(DEFAULT_ACCOUNTS_SETTINGS, '/usr/local/bin/tmux-shell');
    expect(shells[0]).toBe('/usr/local/bin/tmux-shell');
    expect(shellOptions(DEFAULT_ACCOUNTS_SETTINGS, '/bin/bash')).toEqual([
      ...DEFAULT_ACCOUNTS_SETTINGS.allowedShells,
    ]);
  });
});

async function setup<T>(component: Type<T>, data: unknown) {
  const ref = { close: vi.fn() };
  TestBed.configureTestingModule({
    providers: [
      { provide: DialogRef, useValue: ref },
      { provide: DIALOG_DATA, useValue: data },
    ],
  });
  const fixture = TestBed.createComponent(component);
  await fixture.whenStable();
  fixture.detectChanges();
  const el = fixture.nativeElement as HTMLElement;
  const settle = async () => {
    await fixture.whenStable();
    fixture.detectChanges();
  };
  const type = async (id: string, value: string) => {
    const input = el.querySelector<HTMLInputElement | HTMLSelectElement>(`#${id}`)!;
    input.value = value;
    input.dispatchEvent(new Event('input'));
    input.dispatchEvent(new Event('change'));
    input.dispatchEvent(new Event('blur'));
    await settle();
  };
  const submitForm = async () => {
    el.querySelector('form')!.dispatchEvent(new Event('submit'));
    await settle();
  };
  const checkbox = (text: string) =>
    [...el.querySelectorAll('z-checkbox')]
      .find((c) => c.textContent?.trim() === text)!
      .querySelector<HTMLInputElement>('input')!;
  return { fixture, el, ref, settle, type, submitForm, checkbox };
}

describe('UserDialog', () => {
  it('validates name, uid and comment before creating', async () => {
    const { el, ref, type, submitForm } = await setup(UserDialog, {
      mode: 'create',
      serverName: 'web-01',
      groups: GROUPS,
    } satisfies UserDialogData);
    expect(el.querySelector('h2')?.textContent).toContain(D.titelAnlegen('web-01'));
    await submitForm();
    expect(ref.close).not.toHaveBeenCalled();
    expect(el.textContent).toContain(V.nameFehlt);

    await type('user-name', 'Root!');
    await type('user-uid', '12');
    await type('user-comment', 'a:b');
    await submitForm();
    expect(el.textContent).toContain(V.nameFormat);
    expect(el.textContent).toContain(V.uidBereich(1000, 60000));
    expect(el.textContent).toContain(V.kommentarZeichen);
    expect(ref.close).not.toHaveBeenCalled();
  });

  it('creates a user with groups, shell and sudo', async () => {
    const { el, ref, type, submitForm, checkbox, settle } = await setup(UserDialog, {
      mode: 'create',
      serverName: 'web-01',
      groups: GROUPS,
    } satisfies UserDialogData);
    await type('user-name', 'ada');
    await type('user-shell', '/bin/zsh');
    checkbox('sudo').click();
    checkbox('docker').click();
    await settle();
    expect(el.querySelector('[data-testid="groups-selected"]')?.textContent).toContain(
      D.gruppenGewaehlt(2),
    );
    const radio = [...el.querySelectorAll<HTMLLabelElement>('label.z-option')]
      .find((l) => l.textContent?.includes(TEXTE.accounts.sudo.nopasswd))!
      .querySelector<HTMLInputElement>('input')!;
    radio.click();
    await settle();
    expect(el.textContent).toContain(D.sudoWarnung);
    await submitForm();
    expect(ref.close).toHaveBeenCalledWith({
      kind: 'create',
      params: {
        name: 'ada',
        uid: undefined,
        shell: '/bin/zsh',
        comment: '',
        groups: ['docker', 'sudo'],
        createHome: true,
        sudo: SudoMode.NOPASSWD,
      },
    });
  });

  it('filters the group list', async () => {
    const { el, type } = await setup(UserDialog, {
      mode: 'create',
      serverName: 'web-01',
      groups: GROUPS,
    } satisfies UserDialogData);
    const labels = () =>
      [...el.querySelectorAll('fieldset z-checkbox')].map((c) => c.textContent?.trim());
    expect(labels()).toEqual(['adm', 'docker', 'sudo']);
    await type('user-group-filter', 'do');
    expect(labels()).toEqual(['docker', 'sudo']);
  });

  it('edits: locks the user and closes with null when nothing changed', async () => {
    const data: UserDialogData = {
      mode: 'edit',
      serverName: 'web-01',
      user: testUser(),
      groups: GROUPS,
    };
    const { el, ref, submitForm } = await setup(UserDialog, data);
    expect(el.querySelector('#user-name')).toBeNull();
    expect(el.querySelector('h2')?.textContent).toContain(D.titelBearbeiten('deploy'));
    await submitForm();
    expect(ref.close).toHaveBeenCalledWith(null);
  });

  it('warns when the groups could not be loaded', async () => {
    const { el } = await setup(UserDialog, {
      mode: 'edit',
      serverName: 'web-01',
      user: testUser(),
      groups: undefined,
    } satisfies UserDialogData);
    expect(el.textContent).toContain(D.gruppenFehler);
  });

  it('shows empty group state, no-match filter text, and blocks submit when exceeding maxGroupsPerUser', async () => {
    const empty = await setup(UserDialog, {
      mode: 'create',
      serverName: 'web-01',
      groups: [],
    } satisfies UserDialogData);
    expect(empty.el.textContent).toContain(D.gruppenLeer);

    TestBed.resetTestingModule();
    const manyGroups = Array.from({ length: DEFAULT_ACCOUNTS_SETTINGS.maxGroupsPerUser + 1 }, (_, i) =>
      testGroup(`g${String(i).padStart(2, '0')}`),
    );
    const { el, ref, type, submitForm, checkbox, settle } = await setup(UserDialog, {
      mode: 'create',
      serverName: 'web-01',
      groups: manyGroups,
    } satisfies UserDialogData);
    await type('user-group-filter', 'zzz-none');
    expect(el.textContent).toContain(D.gruppenKeinTreffer);

    await type('user-group-filter', '');
    await type('user-name', 'ada');
    for (const g of manyGroups) {
      checkbox(g.name).click();
    }
    await settle();
    expect(el.textContent).toContain(D.gruppenZuViele(DEFAULT_ACCOUNTS_SETTINGS.maxGroupsPerUser));
    await submitForm();
    expect(ref.close).not.toHaveBeenCalled();
  });

  it('creates with createHome=false and comment, cancels cleanly, and toggles lock in edit mode', async () => {
    const created = await setup(UserDialog, {
      mode: 'create',
      serverName: 'web-01',
      groups: GROUPS,
    } satisfies UserDialogData);
    await created.type('user-name', 'ci');
    await created.type('user-comment', 'CI runner');
    created.checkbox(D.homeAnlegen).click();
    await created.settle();
    await created.submitForm();
    expect(created.ref.close).toHaveBeenCalledWith({
      kind: 'create',
      params: {
        name: 'ci',
        uid: undefined,
        shell: '',
        comment: 'CI runner',
        groups: [],
        createHome: false,
        sudo: SudoMode.NONE,
      },
    });

    TestBed.resetTestingModule();
    const edited = await setup(UserDialog, {
      mode: 'edit',
      serverName: 'web-01',
      user: testUser({ shell: '/opt/custom-shell', groups: ['docker'], sudo: SudoMode.NONE }),
      groups: GROUPS,
    } satisfies UserDialogData);
    const shellOptionsEls = [...edited.el.querySelectorAll<HTMLOptionElement>('#user-shell option')];
    expect(shellOptionsEls[0].value).toBe('/opt/custom-shell');
    edited.el.querySelector<HTMLInputElement>('z-toggle input')!.click();
    await edited.type('user-comment', 'Updated');
    const nopasswd = [...edited.el.querySelectorAll<HTMLLabelElement>('label.z-option')]
      .find((l) => l.textContent?.includes(TEXTE.accounts.sudo.nopasswd))!
      .querySelector<HTMLInputElement>('input')!;
    nopasswd.click();
    await edited.settle();
    await edited.submitForm();
    expect(edited.ref.close).toHaveBeenCalledWith({
      kind: 'edit',
      modify: {
        name: 'deploy',
        shell: undefined,
        comment: 'Updated',
        locked: true,
        addGroups: [],
        removeGroups: [],
      },
      sudo: SudoMode.NOPASSWD,
    });

    const cancelBtn = [...edited.el.querySelectorAll('button')].find(
      (b) => b.textContent?.trim() === D.abbrechen,
    )!;
    cancelBtn.click();
    expect(edited.ref.close).toHaveBeenCalledWith();
  });
});

describe('DeleteUserDialog', () => {
  const L = TEXTE.accounts.loeschen;

  it('needs the exact name and passes the home option', async () => {
    const { el, ref, type, submitForm, checkbox, settle } = await setup(DeleteUserDialog, {
      name: 'deploy',
    });
    const confirm = () =>
      [...el.querySelectorAll('button')].find((b) => b.textContent?.trim() === L.bestaetigen)!;
    expect(confirm().disabled).toBe(true);
    await type('delete-user-name', 'deplo');
    expect(confirm().disabled).toBe(true);
    await submitForm();
    expect(ref.close).not.toHaveBeenCalled();
    checkbox(L.home).click();
    await settle();
    expect(el.textContent).toContain(L.homeWarnung);
    await type('delete-user-name', 'deploy');
    expect(confirm().disabled).toBe(false);
    await submitForm();
    expect(ref.close).toHaveBeenCalledWith({
      confirmName: 'deploy',
      removeHome: true,
    } satisfies DeleteUserChoice);
  });
});
