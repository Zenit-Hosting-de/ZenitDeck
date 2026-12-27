import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import type { Type } from '@angular/core';
import { TestBed } from '@angular/core/testing';
import { AssignDialog, toAssignParams, type AssignDialogData } from './assign-dialog';
import { KeyDialog, keyCommentError, toCreateKeyParams, type KeyDialogData } from './key-dialog';
import { DEFAULT_SSH_KEYS_SETTINGS } from './ssh-keys-settings';
import { ED25519_B64, ED25519_FP, rsaKey, testKey } from './testing';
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

  it('validates name pattern, comment rules, and max expiry date', async () => {
    const { el, ref, type, submitForm } = await setup(KeyDialog, {
      currentUserId: 'u1',
    } satisfies KeyDialogData);
    await type('key-name', '-bad/name');
    expect(el.textContent).toContain(V.nameFormat);
    await type('key-comment', 'a\tb');
    expect(el.textContent).toContain(V.kommentarZeichen);
    await type('key-comment', 'x'.repeat(DEFAULT_SSH_KEYS_SETTINGS.commentMaxLength + 1));
    expect(el.textContent).toContain(V.kommentarZuLang(DEFAULT_SSH_KEYS_SETTINGS.commentMaxLength));
    await type('key-expires', '2050-01-01');
    expect(el.textContent).toContain(V.ablaufZuWeit(DEFAULT_SSH_KEYS_SETTINGS.maxExpiryDays));
    await submitForm();
    expect(ref.close).not.toHaveBeenCalled();
  });

  it('rejects private keys, multiline input, and weak RSA keys', async () => {
    const { el, type } = await setup(KeyDialog, {
      currentUserId: 'u1',
    } satisfies KeyDialogData);
    await type('key-public', '-----BEGIN OPENSSH PRIVATE KEY-----');
    expect(el.textContent).toContain(V.privat);
    await type('key-public', `ssh-ed25519 ${ED25519_B64}\nssh-ed25519 ${ED25519_B64}`);
    expect(el.textContent).toContain(V.mehrzeilig);
    await type('key-public', `ssh-rsa ${rsaKey(2048)}`);
    expect(el.textContent).toContain(V.rsaZuKlein(2048, DEFAULT_SSH_KEYS_SETTINGS.minRsaBits));
    expect(el.querySelector('[data-testid="key-detected"]')).toBeNull();
  });

  it('submits without owner when ownedByMe is unchecked and omits comment row when absent', async () => {
    const { el, ref, type, submitForm, settle } = await setup(KeyDialog, {
      currentUserId: 'u1',
    } satisfies KeyDialogData);
    await type('key-name', 'shared-ci');
    await type('key-public', `ssh-ed25519 ${ED25519_B64}`);
    await type('key-comment', ' runner ');
    await type('key-expires', '2027-01-31');
    el.querySelector<HTMLInputElement>('z-checkbox input')!.click();
    await new Promise((r) => setTimeout(r, 10));
    await settle();
    const detected = el.querySelector('[data-testid="key-detected"]')!;
    expect(detected.textContent).not.toContain(D.kommentarZeile);
    await submitForm();
    expect(ref.close).toHaveBeenCalledWith({
      name: 'shared-ci',
      ownerUserId: '',
      publicKey: `ssh-ed25519 ${ED25519_B64}`,
      comment: 'runner',
      expiresAt: new Date(2027, 0, 31, 23, 59, 59),
    });
  });

  it('closes without payload when canceled', async () => {
    const { el, ref } = await setup(KeyDialog, { currentUserId: 'u1' } satisfies KeyDialogData);
    const cancel = [...el.querySelectorAll('button')].find(
      (b) => b.textContent?.trim() === D.abbrechen,
    )!;
    cancel.click();
    expect(ref.close).toHaveBeenCalledWith();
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

  it('requires a key and assigns to a server with trimmed unix user', async () => {
    const { el, ref, type, submitForm } = await setup(AssignDialog, {
      ...data,
      keyId: undefined,
    });
    await submitForm();
    expect(el.textContent).toContain(V.schluesselWaehlen);
    expect(el.textContent).toContain(V.zielFehlt);
    expect(ref.close).not.toHaveBeenCalled();

    await type('assign-key', 'key-1');
    await type('assign-server', 'srv-1');
    await type('assign-user', ' deploy ');
    await submitForm();
    expect(ref.close).toHaveBeenCalledWith({
      keyId: 'key-1',
      target: { kind: 'server', id: 'srv-1' },
      unixUser: 'deploy',
    });
  });

  it('shows empty target hints and only blocks missing clusters in cluster mode', async () => {
    const { el, settle } = await setup(AssignDialog, {
      ...data,
      servers: [],
      clusters: undefined,
    });
    expect(el.textContent).toContain(TEXTE.sshKeys.zuweisenDialog.keineServer);
    const submitBtn = () =>
      [...el.querySelectorAll('button')].find(
        (b) => b.textContent?.trim() === TEXTE.sshKeys.zuweisenDialog.zuweisen,
      )!;
    expect(submitBtn().disabled).toBe(false);

    [...el.querySelectorAll('z-segment button')]
      .find((b) => b.textContent?.trim() === TEXTE.sshKeys.zuweisenDialog.cluster)!
      .dispatchEvent(new Event('click'));
    await settle();
    expect(el.textContent).toContain(TEXTE.sshKeys.zuweisenDialog.zieleFehler);
    expect(submitBtn().disabled).toBe(true);
  });

  it('shows empty cluster hint and closes without payload on cancel', async () => {
    const { el, ref, settle } = await setup(AssignDialog, { ...data, clusters: [] });
    [...el.querySelectorAll('z-segment button')]
      .find((b) => b.textContent?.trim() === TEXTE.sshKeys.zuweisenDialog.cluster)!
      .dispatchEvent(new Event('click'));
    await settle();
    expect(el.textContent).toContain(TEXTE.sshKeys.zuweisenDialog.keineCluster);

    const cancel = [...el.querySelectorAll('button')].find(
      (b) => b.textContent?.trim() === TEXTE.sshKeys.zuweisenDialog.abbrechen,
    )!;
    cancel.click();
    expect(ref.close).toHaveBeenCalledWith();
  });
});
