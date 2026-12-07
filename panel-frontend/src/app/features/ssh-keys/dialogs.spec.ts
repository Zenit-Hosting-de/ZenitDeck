import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import type { Type } from '@angular/core';
import { TestBed } from '@angular/core/testing';
import { AssignDialog, toAssignParams, type AssignDialogData } from './assign-dialog';
import { KeyDialog, keyCommentError, toCreateKeyParams, type KeyDialogData } from './key-dialog';
import { DEFAULT_SSH_KEYS_SETTINGS } from './ssh-keys-settings';
import { ED25519_B64, ED25519_FP, testKey } from './testing';
import { TEXTE } from '../../i18n/texte';

const V = TEXTE.sshKeys.validierung;
const D = TEXTE.sshKeys.dialog;

describe('toCreateKeyParams', () => {
  it.each([
    {
      name: 'owned, with expiry',
      model: {
        name: ' ada ',
        publicKey: ' ssh-ed25519 X ',
        comment: '',
        expires: '2027-01-31',
        ownedByMe: true,
      },
      want: {
        name: 'ada',
        ownerUserId: 'u1',
        publicKey: 'ssh-ed25519 X',
        comment: '',
        expiresAt: new Date(2027, 0, 31, 23, 59, 59),
      },
    },
    {
      name: 'no owner, no expiry',
      model: { name: 'ci', publicKey: 'k', comment: ' runner ', expires: '', ownedByMe: false },
      want: {
        name: 'ci',
        ownerUserId: '',
        publicKey: 'k',
        comment: 'runner',
        expiresAt: undefined,
      },
    },
  ])('$name', ({ model, want }) => {
    expect(toCreateKeyParams(model, { currentUserId: 'u1' })).toEqual(want);
  });
});

describe('keyCommentError', () => {
  it.each([
    { comment: '', want: '' },
    { comment: 'ada@laptop', want: '' },
    { comment: 'a\tb', want: V.kommentarZeichen },
    { comment: 'x'.repeat(257), want: V.kommentarZuLang(256) },
  ])('"$comment"', ({ comment, want }) => {
    expect(keyCommentError(comment, DEFAULT_SSH_KEYS_SETTINGS)).toBe(want);
  });
});

describe('toAssignParams', () => {
  it.each([
    {
      kind: 'server' as const,
      want: { keyId: 'k', target: { kind: 'server', id: 's1' }, unixUser: 'deploy' },
    },
    {
      kind: 'cluster' as const,
      want: { keyId: 'k', target: { kind: 'cluster', id: 'c1' }, unixUser: 'deploy' },
    },
  ])('$kind', ({ kind, want }) => {
    expect(
      toAssignParams({
        keyId: 'k',
        targetKind: kind,
        serverId: 's1',
        clusterId: 'c1',
        unixUser: ' deploy ',
      }),
    ).toEqual(want);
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
  const el = fixture.nativeElement as HTMLElement;
  const settle = async () => {
    for (let i = 0; i < 3; i++) {
      await fixture.whenStable();
      fixture.detectChanges();
    }
  };
  await settle();
  const type = async (id: string, value: string) => {
    const input = el.querySelector<HTMLInputElement>(`#${id}`)!;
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
  return { fixture, el, ref, settle, type, submitForm };
}

describe('KeyDialog', () => {
  it('shows validation feedback for a bad key', async () => {
    const { el, ref, type, submitForm } = await setup(KeyDialog, {
      currentUserId: 'u1',
    } satisfies KeyDialogData);
    await submitForm();
    expect(el.textContent).toContain(V.nameFehlt);
    expect(el.textContent).toContain(V.schluesselFehlt);
    await type('key-public', 'from="1.2.3.4" ssh-ed25519 AAAA');
    expect(el.textContent).toContain(V.optionen);
    expect(el.querySelector('[data-testid="key-detected"]')).toBeNull();
    expect(ref.close).not.toHaveBeenCalled();
  });

  it('recognizes a valid key with its fingerprint and stores it', async () => {
    const { el, ref, type, submitForm, settle } = await setup(KeyDialog, {
      currentUserId: 'u1',
    } satisfies KeyDialogData);
    await type('key-name', 'ada-laptop');
    await type('key-public', `ssh-ed25519 ${ED25519_B64} ada@laptop`);
    await new Promise((r) => setTimeout(r, 10));
    await settle();
    const detected = el.querySelector('[data-testid="key-detected"]')!;
    expect(detected.textContent).toContain('ssh-ed25519');
    expect(detected.textContent).toContain(D.bitsWert('256'));
    expect(detected.textContent).toContain(ED25519_FP);
    expect(detected.textContent).toContain('ada@laptop');
    await submitForm();
    expect(ref.close).toHaveBeenCalledWith({
      name: 'ada-laptop',
      ownerUserId: 'u1',
      publicKey: `ssh-ed25519 ${ED25519_B64} ada@laptop`,
      comment: '',
      expiresAt: undefined,
    });
  });

  it('rejects an expiry date in the past', async () => {
    const { el, type } = await setup(KeyDialog, { currentUserId: '' } satisfies KeyDialogData);
    await type('key-expires', '2020-01-01');
    expect(el.textContent).toContain(V.ablaufVergangen);
    expect(el.querySelector('z-checkbox')).toBeNull();
  });
});

describe('AssignDialog', () => {
  const data: AssignDialogData = {
    keys: [testKey()],
    keyId: 'key-1',
    servers: [{ id: 'srv-1', name: 'web-01' }],
    clusters: [{ id: 'c1', name: 'prod' }],
  };

  it('assigns to a cluster', async () => {
    const { el, ref, type, submitForm, settle } = await setup(AssignDialog, data);
    await submitForm();
    expect(el.textContent).toContain(V.zielFehlt);
    expect(el.textContent).toContain(V.benutzerFehlt);
    [...el.querySelectorAll('z-segment button')]
      .find((b) => b.textContent?.trim() === TEXTE.sshKeys.zuweisenDialog.cluster)!
      .dispatchEvent(new Event('click'));
    await settle();
    await type('assign-cluster', 'c1');
    await type('assign-user', 'Deploy!');
    expect(el.textContent).toContain(V.benutzerFormat);
    await type('assign-user', 'deploy');
    await submitForm();
    expect(ref.close).toHaveBeenCalledWith({
      keyId: 'key-1',
      target: { kind: 'cluster', id: 'c1' },
      unixUser: 'deploy',
    });
  });

  it('blocks when the targets could not be loaded', async () => {
    const { el } = await setup(AssignDialog, { ...data, servers: undefined });
    expect(el.textContent).toContain(TEXTE.sshKeys.zuweisenDialog.zieleFehler);
    const submit = [...el.querySelectorAll('button')].find(
      (b) => b.textContent?.trim() === TEXTE.sshKeys.zuweisenDialog.zuweisen,
    )!;
    expect(submit.disabled).toBe(true);
  });
});
