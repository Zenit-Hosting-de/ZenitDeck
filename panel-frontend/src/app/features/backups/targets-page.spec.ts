import { TestBed } from '@angular/core/testing';
import { create } from '@bufbuild/protobuf';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import { of } from 'rxjs';
import { ZDialog, ZToast } from 'zenit-ui';
import { Role, UserSchema } from '../../../gen/zenitdeck/api/v1/auth_pb';
import {
  BackupService,
  BackupTargetSchema,
  type BackupTarget,
  type DeleteBackupTargetRequest,
} from '../../../gen/zenitdeck/api/v1/backups_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { SessionStore } from '../../core/auth/session-store';
import { buttonByText, settle } from '../clusters/spec-helpers';
import { TEXTE } from '../../i18n/texte';
import { TargetDialog } from './target-dialog';
import { TargetsPage } from './targets-page';

const T = TEXTE.backups;
const Z = TEXTE.backups.ziele;
const F = TEXTE.backups.fehler;

const TGT_FREE = create(BackupTargetSchema, {
  id: 'tgt-1',
  name: 'unused-s3',
  endpoint: 'https://s3.example.com',
  bucket: 'zenit-free',
  prefix: 'daily',
  accessKeyHint: 'AKIA…0001',
  jobCount: 0,
});

const TGT_USED = create(BackupTargetSchema, {
  id: 'tgt-2',
  name: 'active-s3',
  endpoint: 'https://s3.internal',
  bucket: 'zenit-prod',
  prefix: '',
  accessKeyHint: 'AKIA…9999',
  jobCount: 2,
});

interface SetupOptions {
  role?: Role;
  targets?: BackupTarget[];
  listError?: () => ConnectError | undefined;
  listPromise?: Promise<{ targets: BackupTarget[] }>;
  confirmResult?: boolean;
  dialogResult?: BackupTarget;
  onDelete?: (req: DeleteBackupTargetRequest) => void;
}

async function setup(opts: SetupOptions = {}) {
  const deletes: DeleteBackupTargetRequest[] = [];
  let listCalls = 0;
  const dialog = {
    open: vi.fn(() => ({ closed: of(opts.dialogResult) })),
    confirm: vi.fn(() => of(opts.confirmResult ?? true)),
  };
  const toast = { success: vi.fn(), error: vi.fn() };

  const transport = createRouterTransport((router) => {
    router.service(BackupService, {
      listTargets: () => {
        listCalls++;
        if (opts.listPromise) {
          return opts.listPromise;
        }
        const err = opts.listError?.();
        if (err) {
          throw err;
        }
        return { targets: opts.targets ?? [TGT_FREE, TGT_USED] };
      },
      deleteTarget: (req) => {
        deletes.push(req);
        opts.onDelete?.(req);
        return {};
      },
    });
  });

  TestBed.configureTestingModule({
    providers: [
      { provide: CONNECT_TRANSPORT, useValue: transport },
      { provide: ZDialog, useValue: dialog },
      { provide: ZToast, useValue: toast },
    ],
  });
  TestBed.inject(SessionStore).set(
    create(UserSchema, { username: 'ada', role: opts.role ?? Role.ADMIN }),
  );

  const fixture = TestBed.createComponent(TargetsPage);
  if (opts.listPromise) {
    fixture.detectChanges();
  } else {
    await settle(fixture, 6);
  }
  const el = fixture.nativeElement as HTMLElement;
  return { fixture, el, deletes, dialog, toast, listCalls: () => listCalls };
}

describe('TargetsPage', () => {
  afterEach(() => TestBed.resetTestingModule());

  it('shows skeleton while loading and lists targets with bucket/prefix and key hint', async () => {
    let resolveList!: (v: { targets: BackupTarget[] }) => void;
    const pending = new Promise<{ targets: BackupTarget[] }>((r) => {
      resolveList = r;
    });
    const { fixture, el } = await setup({ listPromise: pending });
    expect(el.querySelector('z-skeleton')).not.toBeNull();

    resolveList({ targets: [TGT_FREE, TGT_USED] });
    await settle(fixture, 6);

    const rows = el.querySelectorAll('[data-testid="backup-target-row"]');
    expect(rows).toHaveLength(2);
    expect(rows[0].textContent).toContain('unused-s3');
    expect(rows[0].textContent).toContain('zenit-free/daily');
    expect(rows[0].textContent).toContain('AKIA…0001');
    expect(rows[0].textContent).toContain(Z.jobs(0));
    expect(rows[1].textContent).toContain('zenit-prod');
    expect(rows[1].textContent).not.toContain('zenit-prod/');
    expect(rows[1].textContent).toContain(Z.jobs(2));
  });

  it('shows empty state when there are no targets', async () => {
    const { el } = await setup({ targets: [] });
    expect(el.textContent).toContain(Z.leerTitel);
    expect(el.textContent).toContain(Z.leerText);
  });

  it('shows error alert on load failure and retries when clicking reload', async () => {
    let fail = true;
    const { fixture, el, listCalls } = await setup({
      listError: () => (fail ? new ConnectError('down', Code.Unavailable) : undefined),
    });
    expect(el.textContent).toContain(Z.ladeFehler);
    expect(el.textContent).toContain(F.offline);
    expect(listCalls()).toBe(1);

    fail = false;
    buttonByText(el, T.erneutLaden).click();
    await settle(fixture, 6);

    expect(listCalls()).toBe(2);
    expect(el.querySelectorAll('[data-testid="backup-target-row"]')).toHaveLength(2);
  });

  it('gates create, edit, and delete actions to admins only', async () => {
    const admin = await setup({ role: Role.ADMIN });
    expect(admin.el.querySelector('[data-testid="backup-target-create"]')).not.toBeNull();
    expect(admin.el.querySelector(`[aria-label="${Z.bearbeiten('unused-s3')}"]`)).not.toBeNull();
    expect(
      admin.el.querySelector<HTMLButtonElement>(`[aria-label="${Z.loeschen('unused-s3')}"]`)
        ?.disabled,
    ).toBe(false);
    expect(
      admin.el.querySelector<HTMLButtonElement>(`[aria-label="${Z.loeschen('active-s3')}"]`)
        ?.disabled,
    ).toBe(true);

    TestBed.resetTestingModule();
    const operator = await setup({ role: Role.OPERATOR });
    expect(operator.el.querySelector('[data-testid="backup-target-create"]')).toBeNull();
    expect(operator.el.querySelector(`[aria-label="${Z.bearbeiten('unused-s3')}"]`)).toBeNull();
    expect(operator.el.querySelector(`[aria-label="${Z.loeschen('unused-s3')}"]`)).toBeNull();

    TestBed.resetTestingModule();
    const readonly = await setup({ role: Role.READONLY });
    expect(readonly.el.querySelector('[data-testid="backup-target-create"]')).toBeNull();
    expect(readonly.el.querySelector(`[aria-label="${Z.bearbeiten('unused-s3')}"]`)).toBeNull();
    expect(readonly.el.querySelector(`[aria-label="${Z.loeschen('unused-s3')}"]`)).toBeNull();
  });

  it('opens TargetDialog for create and edit, toasting and reloading only when saved', async () => {
    const saved = create(BackupTargetSchema, { id: 'tgt-3', name: 'new-s3' });
    const { fixture, el, dialog, toast, listCalls } = await setup({ dialogResult: saved });
    expect(listCalls()).toBe(1);

    el.querySelector<HTMLButtonElement>('[data-testid="backup-target-create"]')!.click();
    await settle(fixture, 6);
    expect(dialog.open).toHaveBeenCalledWith(TargetDialog, { data: { target: undefined } });
    expect(toast.success).toHaveBeenCalledWith(T.gespeichert);
    expect(listCalls()).toBe(2);

    dialog.open.mockReturnValueOnce({ closed: of(undefined) });
    el.querySelector<HTMLButtonElement>(`[aria-label="${Z.bearbeiten('unused-s3')}"]`)!.click();
    await settle(fixture, 6);
    expect(dialog.open).toHaveBeenLastCalledWith(TargetDialog, { data: { target: TGT_FREE } });
    expect(toast.success).toHaveBeenCalledTimes(1);
    expect(listCalls()).toBe(2);
  });

  it('confirms deletion with requireText, handles cancel, and reports delete errors', async () => {
    const { fixture, el, deletes, dialog, toast, listCalls } = await setup({
      confirmResult: true,
    });
    expect(listCalls()).toBe(1);

    el.querySelector<HTMLButtonElement>(`[aria-label="${Z.loeschen('unused-s3')}"]`)!.click();
    await settle(fixture, 6);
    expect(dialog.confirm).toHaveBeenCalledWith(
      expect.objectContaining({
        title: Z.loeschenTitel('unused-s3'),
        requireText: 'unused-s3',
        danger: true,
      }),
    );
    expect(deletes).toHaveLength(1);
    expect(deletes[0]).toMatchObject({ id: 'tgt-1', confirmName: 'unused-s3' });
    expect(toast.success).toHaveBeenCalledWith(Z.geloescht('unused-s3'));
    expect(listCalls()).toBe(2);

    TestBed.resetTestingModule();
    const canceled = await setup({ confirmResult: false });
    canceled.el
      .querySelector<HTMLButtonElement>(`[aria-label="${Z.loeschen('unused-s3')}"]`)!
      .click();
    await settle(canceled.fixture, 6);
    expect(canceled.deletes).toEqual([]);
    expect(canceled.toast.success).not.toHaveBeenCalled();

    TestBed.resetTestingModule();
    const failed = await setup({
      confirmResult: true,
      onDelete: () => {
        throw new ConnectError('target in use', Code.FailedPrecondition);
      },
    });
    failed.el
      .querySelector<HTMLButtonElement>(`[aria-label="${Z.loeschen('unused-s3')}"]`)!
      .click();
    await settle(failed.fixture, 6);
    expect(failed.toast.error).toHaveBeenCalledWith(`${F.abgelehnt} (target in use)`);
  });
});
