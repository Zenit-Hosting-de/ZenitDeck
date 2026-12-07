import { TestBed } from '@angular/core/testing';
import { provideRouter } from '@angular/router';
import { createRouterTransport } from '@connectrpc/connect';
import { of } from 'rxjs';
import { ZDialog, ZToast } from 'zenit-ui';
import { AlertService } from '../../../gen/zenitdeck/api/v1/alerts_pb';
import { Role } from '../../../gen/zenitdeck/api/v1/auth_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { ChannelsList } from './channels-list';
import { buttonTexts, clickButton, settle, signIn } from './spec-helpers';
import { testDiscordChannel, testSmtpChannel } from './testing';

async function setup(role: Role, testResult = { ok: true, error: '' }) {
  const calls: string[] = [];
  const toast = { success: vi.fn(), error: vi.fn() };
  const dialog = { open: vi.fn(() => ({ closed: of(undefined) })), confirm: vi.fn(() => of(true)) };
  const transport = createRouterTransport((router) =>
    router.service(AlertService, {
      listChannels: () => ({ channels: [testSmtpChannel(), testDiscordChannel()] }),
      testChannel: (req) => {
        calls.push(`test:${req.channelId}`);
        return testResult;
      },
      deleteChannel: (req) => {
        calls.push(`delete:${req.id}`);
        return {};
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
  signIn(role);
  const fixture = TestBed.createComponent(ChannelsList);
  await settle(fixture);
  return { fixture, el: fixture.nativeElement as HTMLElement, calls, toast, dialog };
}

describe('ChannelsList', () => {
  it('lists channels without secrets for read-only users and offers no actions', async () => {
    const { el } = await setup(Role.READONLY);
    const rows = [...el.querySelectorAll('[data-testid="channel-row"]')].map((r) => r.textContent);
    expect(rows).toHaveLength(2);
    expect(rows[0]).toContain('Discord');
    expect(rows[0]).toContain('Webhook: Gesetzt');
    expect(rows[1]).toContain('ops@example.org');
    expect(buttonTexts(el).filter((t) => t !== '')).toEqual([]);
  });

  it('lets operators send a test message but not edit', async () => {
    const { el, fixture, calls, toast } = await setup(Role.OPERATOR);
    expect(buttonTexts(el).some((t) => t.includes('Kanal anlegen'))).toBe(false);
    expect(el.querySelector('[aria-label^="Aktionen für Kanal"]')).toBeNull();
    clickButton(el, 'Testnachricht senden: Ops-Mail');
    await settle(fixture);
    expect(calls).toEqual(['test:ch-mail']);
    expect(toast.success).toHaveBeenCalledWith('Testnachricht über „Ops-Mail“ wurde gesendet');
  });

  it('reports a failed test with the reason of the panel', async () => {
    const { el, fixture, toast } = await setup(Role.OPERATOR, {
      ok: false,
      error: '535 auth failed',
    });
    clickButton(el, 'Testnachricht senden: Ops-Mail');
    await settle(fixture);
    expect(toast.error).toHaveBeenCalledWith(expect.stringContaining('535 auth failed'), {
      title: 'Testnachricht über „Ops-Mail“ ist fehlgeschlagen',
    });
  });

  it('gives admins create, edit and delete', async () => {
    const { el, fixture, calls, dialog } = await setup(Role.ADMIN);
    expect(buttonTexts(el).some((t) => t.includes('Kanal anlegen'))).toBe(true);
    expect(el.querySelector('[aria-label="Aktionen für Kanal Ops-Mail"]')).not.toBeNull();
    const list = fixture.componentInstance as unknown as { remove(c: unknown): Promise<void> };
    await list.remove(testSmtpChannel());
    await settle(fixture);
    expect(dialog.confirm).toHaveBeenCalled();
    expect(calls).toContain('delete:ch-mail');
    expect(el.querySelectorAll('[data-testid="channel-row"]')).toHaveLength(1);
  });
});
