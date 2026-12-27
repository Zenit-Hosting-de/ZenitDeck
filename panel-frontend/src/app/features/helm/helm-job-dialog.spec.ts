import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import { TestBed } from '@angular/core/testing';
import { createRouterTransport } from '@connectrpc/connect';
import { ZDialog, ZToast } from 'zenit-ui';
import { JobEventKind, JobState, UpdateService } from '../../../gen/zenitdeck/api/v1/updates_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { buttonByText, settle } from '../clusters/spec-helpers';
import { testEvent, testJob } from '../updates/testing';
import { HelmJobDialog, type HelmJobDialogData } from './helm-job-dialog';
import { TEXTE } from '../../i18n/texte';

const TH = TEXTE.helm;

async function setup(finalState?: JobState) {
  const watched: string[] = [];
  const transport = createRouterTransport((router) =>
    router.service(UpdateService, {
      getJob: (req) => ({
        job: testJob({
          id: req.jobId,
          kind: 'helm.install',
          state: finalState ?? JobState.RUNNING,
        }),
      }),
      async *watchJob(req) {
        watched.push(req.jobId);
        if (finalState !== undefined) {
          yield testEvent(1, {
            jobId: req.jobId,
            kind: JobEventKind.STATE,
            state: finalState,
            message: 'done',
          });
        }
      },
    }),
  );
  const ref = { close: vi.fn<(state?: JobState) => void>() };
  const data: HelmJobDialogData = { title: 'Helm Install', jobId: 'job-42' };
  TestBed.configureTestingModule({
    providers: [
      { provide: CONNECT_TRANSPORT, useValue: transport },
      { provide: DIALOG_DATA, useValue: data },
      { provide: DialogRef, useValue: ref },
      { provide: ZDialog, useValue: { confirm: vi.fn() } },
      { provide: ZToast, useValue: { success: vi.fn(), error: vi.fn(), info: vi.fn() } },
    ],
  });
  const fixture = TestBed.createComponent(HelmJobDialog);
  await settle(fixture, 6);
  return { fixture, el: fixture.nativeElement as HTMLElement, ref, watched };
}

describe('HelmJobDialog', () => {
  afterEach(() => TestBed.resetTestingModule());

  it('watches the job and closes with the final state once finished', async () => {
    const { el, ref, watched } = await setup(JobState.SUCCEEDED);
    expect(watched).toEqual(['job-42']);
    expect(el.textContent).toContain('Helm Install');

    buttonByText(el, TH.fertig).click();
    expect(ref.close).toHaveBeenCalledWith(JobState.SUCCEEDED);
  });

  it('closes with undefined when dismissed before the job finishes', async () => {
    const { el, ref, watched } = await setup();
    expect(watched).toEqual(['job-42']);

    buttonByText(el, TH.fertig).click();
    expect(ref.close).toHaveBeenCalledWith(undefined);
  });
});
