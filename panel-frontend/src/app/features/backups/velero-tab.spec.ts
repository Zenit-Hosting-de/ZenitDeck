import { signal } from '@angular/core';
import { TestBed } from '@angular/core/testing';
import { create } from '@bufbuild/protobuf';
import { createRouterTransport } from '@connectrpc/connect';
import { ZDialog } from 'zenit-ui';
import {
  VeleroBackupSchema,
  VeleroScheduleSchema,
  VeleroService,
} from '../../../gen/zenitdeck/api/v1/backups_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { Session } from '../../core/auth/session';
import { settle } from '../clusters/spec-helpers';
import { VeleroTab, veleroPhaseBadge } from './velero-tab';
import { TEXTE } from '../../i18n/texte';

const V = TEXTE.backups.velero;

async function setup(opts: { installed: boolean; admin: boolean; readonly?: boolean }) {
  const opened: unknown[] = [];
  const transport = createRouterTransport((router) => {
    router.service(VeleroService, {
      listBackups: () => ({
        installed: opts.installed,
        namespace: 'velero',
        backups: opts.installed
          ? [
              create(VeleroBackupSchema, {
                name: 'nightly-1',
                phase: 'Completed',
                includedNamespaces: ['shop'],
              }),
              create(VeleroBackupSchema, { name: 'nightly-2', phase: 'InProgress' }),
            ]
          : [],
      }),
      listSchedules: () => ({
        installed: opts.installed,
        schedules: [
          create(VeleroScheduleSchema, {
            name: 'nightly',
            schedule: '0 1 * * *',
            phase: 'Enabled',
          }),
        ],
      }),
    });
  });
  TestBed.configureTestingModule({
    providers: [
      { provide: CONNECT_TRANSPORT, useValue: transport },
      { provide: Session, useValue: { canWrite: signal(true), isAdmin: signal(opts.admin) } },
      {
        provide: ZDialog,
        useValue: {
          open: (c: unknown, cfg: unknown) => (
            opened.push([c, cfg]),
            { closed: { subscribe: () => ({}) } }
          ),
        },
      },
    ],
  });
  const fixture = TestBed.createComponent(VeleroTab);
  fixture.componentRef.setInput('clusterId', 'k1');
  fixture.componentRef.setInput('readonly', opts.readonly ?? false);
  await settle(fixture, 6);
  return { el: fixture.nativeElement as HTMLElement, opened };
}

describe('VeleroTab', () => {
  it('shows the not-installed state', async () => {
    const { el } = await setup({ installed: false, admin: true });
    expect(el.querySelector('[data-testid="velero-not-installed"]')).not.toBeNull();
    expect(el.querySelector('[data-testid="velero-create"]')).toBeNull();
  });

  it('lists backups and schedules; admins may restore completed backups', async () => {
    const { el } = await setup({ installed: true, admin: true });
    expect(el.querySelectorAll('[data-testid="velero-backup-row"]').length).toBe(2);
    expect(el.querySelectorAll('[data-testid="velero-schedule-row"]').length).toBe(1);
    const restore1 = el.querySelector<HTMLButtonElement>(
      `[aria-label="${V.wiederherstellen('nightly-1')}"]`,
    );
    const restore2 = el.querySelector<HTMLButtonElement>(
      `[aria-label="${V.wiederherstellen('nightly-2')}"]`,
    );
    expect(restore1?.disabled).toBe(false);
    expect(restore2?.disabled).toBe(true);
  });

  it('hides restore for operators and all writes for read-only clusters', async () => {
    const op = await setup({ installed: true, admin: false });
    expect(op.el.querySelector(`[aria-label="${V.wiederherstellen('nightly-1')}"]`)).toBeNull();
    expect(op.el.querySelector('[data-testid="velero-create"]')).not.toBeNull();
    TestBed.resetTestingModule();
    const ro = await setup({ installed: true, admin: true, readonly: true });
    expect(ro.el.querySelector('[data-testid="velero-create"]')).toBeNull();
  });

  it('maps phases to badges', () => {
    expect(veleroPhaseBadge('Completed')).toBe('success');
    expect(veleroPhaseBadge('PartiallyFailed')).toBe('warning');
    expect(veleroPhaseBadge('Failed')).toBe('danger');
    expect(veleroPhaseBadge('weird')).toBe('neutral');
  });
});
