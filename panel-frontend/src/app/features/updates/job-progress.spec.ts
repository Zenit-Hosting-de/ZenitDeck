import { TestBed, type ComponentFixture } from '@angular/core/testing';
import { provideRouter } from '@angular/router';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import { of } from 'rxjs';
import { ZDialog, ZToast } from 'zenit-ui';
import { JobEventKind, JobState, UpdateService } from '../../../gen/zenitdeck/api/v1/updates_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { JobProgress } from './job-progress';
import { testEvent, testJob } from './testing';
import { TEXTE } from '../../i18n/texte';

const A = TEXTE.updates.auftrag;

async function setup(
  options: { finish?: boolean; cancelError?: ConnectError; canWrite?: boolean } = {},
) {
  const calls: string[] = [];
  const toast = { success: vi.fn(), error: vi.fn() };
  const dialog = { confirm: vi.fn(() => of(true)) };
  const transport = createRouterTransport((router) =>
    router.service(UpdateService, {
      getJob: (req) => ({
        job: testJob({ id: req.jobId, kind: 'updates.install', state: JobState.RUNNING }),
      }),
      cancelJob: (req) => {
        calls.push(`cancel:${req.jobId}`);
        if (options.cancelError) {
          throw options.cancelError;
        }
        return {
          job: testJob({
            id: req.jobId,
            kind: 'updates.install',
            state: JobState.CANCELED,
            error: 'canceled by ada',
          }),
        };
      },
      async *watchJob(req, ctx) {
        calls.push(`watch:${req.jobId}`);
        yield testEvent(1, {
          jobId: req.jobId,
          kind: JobEventKind.PROGRESS,
          message: 'Unpacking openssl',
          percent: 30,
        });
        if (options.finish) {
          yield testEvent(2, {
            jobId: req.jobId,
            kind: JobEventKind.STATE,
            state: JobState.FAILED,
            message: 'dpkg error',
          });
          return;
        }
        await new Promise((resolve) => ctx.signal.addEventListener('abort', resolve));
      },
    }),
  );
  TestBed.configureTestingModule({
    providers: [
      provideRouter([]),
      { provide: CONNECT_TRANSPORT, useValue: transport },
      { provide: ZToast, useValue: toast },
      { provide: ZDialog, useValue: dialog },
    ],
  });
  const fixture = TestBed.createComponent(JobProgress);
  fixture.componentRef.setInput('jobId', 'job-7');
  fixture.componentRef.setInput('canWrite', options.canWrite ?? true);
  const finished = vi.fn();
  fixture.componentInstance.finished.subscribe(finished);
  return { fixture, el: fixture.nativeElement as HTMLElement, calls, toast, dialog, finished };
}

async function settle(fixture: ComponentFixture<unknown>): Promise<void> {
  await fixture.whenStable();
  fixture.detectChanges();
}

describe('JobProgress', () => {
  it('shows live progress and cancels after confirmation', async () => {
    const { fixture, el, calls, toast, dialog } = await setup();
    await vi.waitFor(async () => {
      await settle(fixture);
      expect(el.querySelector('[data-testid="job-percent"]')?.textContent).toContain('30');
    });
    expect(el.querySelector('h3')?.textContent).toContain('Updates installieren');
    expect(el.querySelector('[data-testid="job-state"]')?.textContent).toContain(
      TEXTE.updates.auftragZustaende.laeuft,
    );
    expect(el.querySelector('[data-testid="log-line"]')?.textContent).toContain(
      'Unpacking openssl (30 %)',
    );

    await fixture.componentInstance.cancel();
    await settle(fixture);
    expect(dialog.confirm).toHaveBeenCalledWith(
      expect.objectContaining({ title: A.abbrechenTitel, danger: true }),
    );
    expect(calls).toContain('cancel:job-7');
    expect(toast.success).toHaveBeenCalledWith(A.abgebrochen);
    expect(el.querySelector('[data-testid="job-state"]')?.textContent).toContain(
      TEXTE.updates.auftragZustaende.abgebrochen,
    );
    expect(el.textContent).toContain(A.abbruchTitel('Updates installieren'));
  });

  it('reports a failed cancel', async () => {
    const { fixture, toast } = await setup({
      cancelError: new ConnectError('already finished', Code.FailedPrecondition),
    });
    await settle(fixture);
    await fixture.componentInstance.cancel();
    expect(toast.error).toHaveBeenCalledWith(TEXTE.updates.fehler.vorbedingung, {
      title: A.abbrechenFehler,
    });
  });

  it('emits the final state once', async () => {
    const { fixture, el, finished } = await setup({ finish: true });
    await vi.waitFor(async () => {
      await settle(fixture);
      expect(finished).toHaveBeenCalledWith(JobState.FAILED);
    });
    await settle(fixture);
    expect(finished).toHaveBeenCalledTimes(1);
    expect(el.textContent).toContain(A.fehlerTitel('Updates installieren'));
    expect(el.textContent).not.toContain(A.abbrechen);
  });

  it.each([
    { closable: true, buttons: 1 },
    { closable: false, buttons: 0 },
  ])('shows the close button only when closable is $closable', async ({ closable, buttons }) => {
    const { fixture, el } = await setup({ canWrite: false });
    fixture.componentRef.setInput('closable', closable);
    await settle(fixture);
    const close = [...el.querySelectorAll('button')].filter(
      (b) => b.getAttribute('aria-label') === TEXTE.updates.auftrag.schliessen,
    );
    expect(close).toHaveLength(buttons);
  });
});
