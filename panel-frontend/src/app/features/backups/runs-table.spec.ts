import { TestBed } from '@angular/core/testing';
import { create } from '@bufbuild/protobuf';
import { timestampFromDate } from '@bufbuild/protobuf/wkt';
import {
  BackupRunCheckSchema,
  BackupRunKind,
  BackupRunSchema,
  BackupRunStatus,
  type BackupRun,
} from '../../../gen/zenitdeck/api/v1/backups_pb';
import { settle } from '../clusters/spec-helpers';
import { TEXTE } from '../../i18n/texte';
import { RunsTable } from './runs-table';

const V = TEXTE.backups.verlauf;

async function setup(runs: BackupRun[], showJob?: boolean) {
  const fixture = TestBed.createComponent(RunsTable);
  fixture.componentRef.setInput('runs', runs);
  if (showJob !== undefined) {
    fixture.componentRef.setInput('showJob', showJob);
  }
  await settle(fixture);
  return { fixture, el: fixture.nativeElement as HTMLElement };
}

describe('RunsTable', () => {
  afterEach(() => TestBed.resetTestingModule());

  it('renders only headers when runs is empty', async () => {
    const { el } = await setup([]);
    expect(el.querySelectorAll('thead th')).toHaveLength(9);
    expect(el.querySelectorAll('[data-testid="backup-run-row"]')).toHaveLength(0);
  });

  it('renders status badges, kinds, triggers, snapshot titles, and sizes across all statuses', async () => {
    const runs = [
      create(BackupRunSchema, {
        id: 'r-1',
        jobName: 'web-nightly',
        serverName: 'srv-1',
        kind: BackupRunKind.BACKUP,
        status: BackupRunStatus.SUCCEEDED,
        snapshotId: '0193c6a0-aaaa-7000-8000-000000000001',
        files: 42n,
        bytes: 4096n,
        trigger: 'schedule',
        startedAt: timestampFromDate(new Date('2026-06-01T03:00:00Z')),
      }),
      create(BackupRunSchema, {
        id: 'r-2',
        jobName: 'db-nightly',
        serverName: 'srv-2',
        kind: BackupRunKind.RESTORE,
        status: BackupRunStatus.FAILED,
        trigger: 'manual',
        createdAt: timestampFromDate(new Date('2026-06-01T04:00:00Z')),
        error: 'connection refused',
      }),
      create(BackupRunSchema, {
        id: 'r-3',
        kind: BackupRunKind.RESTORE_TEST,
        status: BackupRunStatus.RUNNING,
        trigger: 'api',
      }),
      create(BackupRunSchema, { id: 'r-4', status: BackupRunStatus.QUEUED }),
      create(BackupRunSchema, { id: 'r-5', status: BackupRunStatus.CANCELED }),
    ];

    const { el } = await setup(runs);
    const rows = el.querySelectorAll('[data-testid="backup-run-row"]');
    expect(rows).toHaveLength(5);

    expect(rows[0].textContent).toContain('web-nightly');
    expect(rows[0].textContent).toContain(V.arten['backup']);
    expect(rows[0].textContent).toContain(V.status['succeeded']);
    expect(rows[0].textContent).toContain(V.ausloeser['schedule']);
    expect(rows[0].querySelector('td[title="0193c6a0-aaaa-7000-8000-000000000001"]')?.textContent).toBe(
      '0193c6a0',
    );
    expect(rows[0].textContent).toContain('42');
    expect(rows[0].querySelector('button')).toBeNull();

    expect(rows[1].textContent).toContain(V.arten['restore']);
    expect(rows[1].textContent).toContain(V.status['failed']);
    expect(rows[1].textContent).toContain(V.ausloeser['manual']);
    expect(rows[1].querySelector('button')).not.toBeNull();

    expect(rows[2].textContent).toContain(V.arten['restore_test']);
    expect(rows[2].textContent).toContain(V.status['running']);
    expect(rows[2].textContent).toContain('api');

    expect(rows[3].textContent).toContain(V.status['queued']);
    expect(rows[4].textContent).toContain(V.status['canceled']);
  });

  it('hides the job column and adjusts detail colspan when showJob is false', async () => {
    const run = create(BackupRunSchema, {
      id: 'r-1',
      jobName: 'secret-job',
      warnings: ['minor warning'],
    });
    const { fixture, el } = await setup([run], false);
    expect(el.querySelectorAll('thead th')).toHaveLength(8);
    expect(el.textContent).not.toContain('secret-job');

    el.querySelector<HTMLButtonElement>('button[aria-expanded]')!.click();
    await settle(fixture);
    expect(el.querySelector('[data-testid="backup-run-details"] td')?.getAttribute('colspan')).toBe(
      '8',
    );
  });

  it('toggles expandable error, check, and warning details and switches open rows', async () => {
    const run1 = create(BackupRunSchema, {
      id: 'run-abcdef12',
      error: 'dump failed',
      checks: [
        create(BackupRunCheckSchema, { label: 'dir:/srv/app', ok: true, message: 'verified' }),
        create(BackupRunCheckSchema, { label: 'postgres:app', ok: false, message: 'bad checksum' }),
      ],
      warnings: ['skipped socket file'],
    });
    const run2 = create(BackupRunSchema, {
      id: 'run-2',
      warnings: ['second warning'],
    });

    const { fixture, el } = await setup([run1, run2]);
    const buttons = el.querySelectorAll<HTMLButtonElement>('button[aria-expanded]');
    expect(buttons).toHaveLength(2);
    expect(buttons[0].getAttribute('aria-expanded')).toBe('false');
    expect(buttons[0].getAttribute('aria-label')).toBe(V.detailsZeigen('run-abcd'));

    // Expand first row.
    buttons[0].click();
    await settle(fixture);
    expect(buttons[0].getAttribute('aria-expanded')).toBe('true');
    const details1 = el.querySelector('[data-testid="backup-run-details"]')!;
    expect(details1.querySelector('td')?.getAttribute('colspan')).toBe('9');
    expect(details1.textContent).toContain('dump failed');
    expect(details1.textContent).toContain('dir:/srv/app');
    expect(details1.textContent).toContain('verified');
    expect(details1.textContent).toContain('postgres:app');
    expect(details1.textContent).toContain('bad checksum');
    expect(details1.textContent).toContain('skipped socket file');

    // Opening second row switches the active details row.
    buttons[1].click();
    await settle(fixture);
    expect(buttons[0].getAttribute('aria-expanded')).toBe('false');
    expect(buttons[1].getAttribute('aria-expanded')).toBe('true');
    const details2 = el.querySelectorAll('[data-testid="backup-run-details"]');
    expect(details2).toHaveLength(1);
    expect(details2[0].textContent).toContain('second warning');

    // Clicking open row again collapses it.
    buttons[1].click();
    await settle(fixture);
    expect(el.querySelector('[data-testid="backup-run-details"]')).toBeNull();
  });
});
