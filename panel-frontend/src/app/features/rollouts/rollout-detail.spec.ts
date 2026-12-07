import { TestBed, type ComponentFixture } from '@angular/core/testing';
import { provideRouter } from '@angular/router';
import { create } from '@bufbuild/protobuf';
import { createRouterTransport } from '@connectrpc/connect';
import { of } from 'rxjs';
import { ZDialog, ZToast } from 'zenit-ui';
import { Role, UserSchema } from '../../../gen/zenitdeck/api/v1/auth_pb';
import {
  RolloutActionSchema,
  RolloutService,
  RolloutStatus,
  type Rollout,
} from '../../../gen/zenitdeck/api/v1/clusters_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { SessionStore } from '../../core/auth/session-store';
import { RolloutDetail } from './rollout-detail';
import { testRollout } from './testing';
import { TEXTE } from '../../i18n/texte';

const T = TEXTE.rollouts;

async function setup(options: { role?: Role; rollout?: Rollout } = {}) {
  const calls: string[] = [];
  const rollout = options.rollout ?? testRollout();
  const transport = createRouterTransport((router) =>
    router.service(RolloutService, {
      getRollout: () => ({ rollout }),
      // eslint-disable-next-line require-yield
      async *watchRollout() {
        // Keeps the stream open without further changes.
        await new Promise(() => undefined);
      },
      pauseRollout: (req) => {
        calls.push(`pause:${req.rolloutId}`);
        return { rollout: { ...rollout, status: RolloutStatus.PAUSED, batches: [] } };
      },
      abortRollout: (req) => {
        calls.push(`abort:${req.rolloutId}`);
        return { rollout: { ...rollout, status: RolloutStatus.ABORTED } };
      },
    }),
  );
  const toast = { success: vi.fn(), error: vi.fn() };
  const dialog = { confirm: vi.fn(() => of(true)), open: vi.fn() };
  TestBed.configureTestingModule({
    providers: [
      provideRouter([]),
      { provide: CONNECT_TRANSPORT, useValue: transport },
      { provide: ZToast, useValue: toast },
      { provide: ZDialog, useValue: dialog },
    ],
  });
  TestBed.inject(SessionStore).set(
    create(UserSchema, { username: 'ada', role: options.role ?? Role.OPERATOR }),
  );
  const fixture = TestBed.createComponent(RolloutDetail);
  fixture.componentRef.setInput('id', rollout.id);
  await settle(fixture);
  return { fixture, el: fixture.nativeElement as HTMLElement, calls, toast, dialog };
}

async function settle(fixture: ComponentFixture<unknown>): Promise<void> {
  for (let i = 0; i < 4; i++) {
    await new Promise((r) => setTimeout(r, 0));
    fixture.detectChanges();
  }
}

/** Button text without the icon ligature. */
function label(b: HTMLElement): string {
  const copy = b.cloneNode(true) as HTMLElement;
  copy.querySelectorAll('z-icon').forEach((i) => i.remove());
  return copy.textContent?.trim() ?? '';
}
const buttons = (el: HTMLElement) => [...el.querySelectorAll('button')].map(label);
const button = (el: HTMLElement, text: string) =>
  [...el.querySelectorAll('button')].find((b) => b.textContent?.includes(text))!;

describe('RolloutDetail', () => {
  it('shows status, batches and steps', async () => {
    const { el } = await setup();
    expect(el.querySelector('h1')?.textContent).toContain('web angleichen');
    expect(el.querySelector('[data-testid="rollout-status"]')?.textContent).toContain(
      T.status.laeuft,
    );
    expect(el.querySelectorAll('[data-testid="rollout-batch"]').length).toBe(2);
    const steps = [...el.querySelectorAll('[data-testid="rollout-step"]')].map((r) =>
      r.textContent?.replace(/\s+/g, ' '),
    );
    expect(steps[0]).toContain('web-01');
    expect(steps[0]).toContain(T.schritt.erfolgreich);
    expect(steps[1]).toContain('web-02');
    expect(steps[1]).toContain(T.schritt.laeuft);
    expect(el.textContent).toContain(T.batchTitel(2, 2));
    expect(el.textContent).toContain(T.zumCluster);
  });

  it('pauses after confirmation', async () => {
    const { fixture, el, calls, toast } = await setup();
    expect(buttons(el)).toContain(T.pausieren);
    expect(buttons(el)).not.toContain(T.fortsetzen);
    button(el, T.pausieren).click();
    await settle(fixture);
    expect(calls).toEqual(['pause:ro-1']);
    expect(toast.success).toHaveBeenCalledWith(T.pausiert);
    expect(el.querySelector('[data-testid="rollout-status"]')?.textContent).toContain(
      T.status.pausiert,
    );
    // The answer without batches keeps the known ones.
    expect(el.querySelectorAll('[data-testid="rollout-batch"]').length).toBe(2);
    expect(buttons(el)).toContain(T.fortsetzen);
  });

  it('aborts after a danger confirmation', async () => {
    const { fixture, el, calls, dialog } = await setup();
    button(el, T.abbrechen).click();
    await settle(fixture);
    expect(dialog.confirm).toHaveBeenCalledWith(expect.objectContaining({ danger: true }));
    expect(calls).toEqual(['abort:ro-1']);
  });

  it('hides the controls for read-only users', async () => {
    const { el } = await setup({ role: Role.READONLY });
    expect(buttons(el)).not.toContain(T.pausieren);
    expect(buttons(el)).not.toContain(T.abbrechen);
  });

  it('hides the controls of a reboot rollout for operators', async () => {
    const rollout = testRollout({
      kind: 'rollout',
      action: create(RolloutActionSchema, { action: { case: 'reboot', value: { delaySeconds: 0 } } }),
    });
    const operator = await setup({ rollout });
    expect(buttons(operator.el)).not.toContain(T.pausieren);
    TestBed.resetTestingModule();
    const admin = await setup({ rollout, role: Role.ADMIN });
    expect(buttons(admin.el)).toContain(T.pausieren);
  });

  it('explains a stop on failure', async () => {
    const { el } = await setup({
      rollout: testRollout({ status: RolloutStatus.PAUSED_ON_FAILURE, stepsFailed: 1 }),
    });
    expect(el.textContent).toContain(T.angehaltenTitel);
    expect(buttons(el)).toContain(T.fortsetzen);
  });
});
