import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import { TestBed } from '@angular/core/testing';
import { Code, ConnectError } from '@connectrpc/connect';
import { CreateSnapshotDialog, type CreateSnapshotData } from './create-snapshot-dialog';
import { ProvisioningApi } from './provisioning-api';
import { buttonByText, find, settle, typeInto } from './spec-helpers';
import { testRun } from './testing';

interface Options {
  createSnapshotImpl?: (clusterId: string, storage: string) => Promise<ReturnType<typeof testRun>>;
}

async function setup(options: Options = {}) {
  const ref = { close: vi.fn() };
  const api = {
    createSnapshot: vi.fn(
      options.createSnapshotImpl ?? (async () => testRun({ jobId: 'job-snap' })),
    ),
  };
  const data: CreateSnapshotData = { clusterId: 'cl-1', clusterName: 'prod' };
  TestBed.configureTestingModule({
    providers: [
      { provide: DialogRef, useValue: ref },
      { provide: DIALOG_DATA, useValue: data },
      { provide: ProvisioningApi, useValue: api },
    ],
  });
  const fixture = TestBed.createComponent(CreateSnapshotDialog);
  await settle(fixture);
  const el = fixture.nativeElement as HTMLElement;
  return { fixture, el, ref, api };
}

describe('CreateSnapshotDialog', () => {
  it('defaults to local storage and closes with the started run', async () => {
    const { el, fixture, ref, api } = await setup();
    const select = find<HTMLSelectElement>(el, '#k8s-snapshot-storage');
    expect(select.value).toBe('local');
    expect([...select.options].map((o) => o.value)).toEqual(['local', 's3']);

    find<HTMLButtonElement>(el, '[data-testid="snapshot-create"]').click();
    await settle(fixture);
    expect(api.createSnapshot).toHaveBeenCalledWith('cl-1', 'local');
    expect(ref.close).toHaveBeenCalledWith(expect.objectContaining({ jobId: 'job-snap' }));
  });

  it('submits the selected s3 storage target', async () => {
    const { el, fixture, ref, api } = await setup();
    typeInto(find<HTMLSelectElement>(el, '#k8s-snapshot-storage'), 's3');
    await settle(fixture);
    find<HTMLButtonElement>(el, '[data-testid="snapshot-create"]').click();
    await settle(fixture);
    expect(api.createSnapshot).toHaveBeenCalledWith('cl-1', 's3');
    expect(ref.close).toHaveBeenCalled();
  });

  it('closes without starting a snapshot when canceled', async () => {
    const { el, ref, api } = await setup();
    buttonByText(el, 'Abbrechen').click();
    expect(ref.close).toHaveBeenCalledWith();
    expect(api.createSnapshot).not.toHaveBeenCalled();
  });

  it('shows an error alert on failure and clears it on retry', async () => {
    let calls = 0;
    const { el, fixture, ref, api } = await setup({
      createSnapshotImpl: async () => {
        calls++;
        if (calls === 1) {
          throw new ConnectError('s3 not configured', Code.FailedPrecondition);
        }
        return testRun();
      },
    });
    const submit = find<HTMLButtonElement>(el, '[data-testid="snapshot-create"]');
    submit.click();
    await settle(fixture);
    expect(ref.close).not.toHaveBeenCalled();
    expect(find(el, '[data-testid="snapshot-error"]').textContent).toContain('s3 not configured');

    submit.click();
    await settle(fixture);
    expect(api.createSnapshot).toHaveBeenCalledTimes(2);
    expect(el.querySelector('[data-testid="snapshot-error"]')).toBeNull();
    expect(ref.close).toHaveBeenCalled();
  });

  it('ignores duplicate submits while busy and disables the select', async () => {
    let resolveRun!: (run: ReturnType<typeof testRun>) => void;
    const { el, fixture, api } = await setup({
      createSnapshotImpl: () =>
        new Promise((resolve) => {
          resolveRun = resolve;
        }),
    });
    const submit = find<HTMLButtonElement>(el, '[data-testid="snapshot-create"]');
    submit.click();
    submit.click();
    await settle(fixture, 2);
    expect(api.createSnapshot).toHaveBeenCalledTimes(1);
    expect(find<HTMLSelectElement>(el, '#k8s-snapshot-storage').disabled).toBe(true);
    resolveRun(testRun());
    await settle(fixture);
  });
});
