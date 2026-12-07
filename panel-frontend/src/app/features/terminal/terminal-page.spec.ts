import { TestBed } from '@angular/core/testing';
import { provideRouter } from '@angular/router';
import { create } from '@bufbuild/protobuf';
import { CapabilitiesSchema } from '../../../gen/zenitdeck/agent/v1/agent_pb';
import { Role } from '../../../gen/zenitdeck/api/v1/auth_pb';
import { ServerApi } from '../../core/api/server-api';
import { SessionStore } from '../../core/auth/session-store';
import { testServer, testUser } from '../../testing/fixtures';
import { TerminalClient } from './terminal-client';
import { TerminalPage } from './terminal-page';
import { TEXTE } from '../../i18n/texte';

async function render(role: Role, terminal: boolean | undefined) {
  const server = testServer({
    capabilities: terminal === undefined ? undefined : create(CapabilitiesSchema, { terminal }),
  });
  TestBed.configureTestingModule({
    providers: [
      provideRouter([]),
      { provide: ServerApi, useValue: { getServer: vi.fn(() => Promise.resolve(server)) } },
      { provide: TerminalClient, useValue: { open: vi.fn() } },
    ],
  });
  TestBed.inject(SessionStore).set(testUser(role));
  const fixture = TestBed.createComponent(TerminalPage);
  fixture.componentRef.setInput('id', 'srv-1');
  fixture.detectChanges();
  await fixture.whenStable();
  fixture.detectChanges();
  const el = fixture.nativeElement as HTMLElement;
  return { el, panel: () => el.querySelector('app-terminal-panel') };
}

describe('TerminalPage', () => {
  it.each([
    {
      name: 'admin with terminal',
      role: Role.ADMIN,
      terminal: true,
      panel: true,
      text: 'Interaktive Shell auf web-01',
    },
    { name: 'capabilities unknown', role: Role.ADMIN, terminal: undefined, panel: true, text: '' },
    {
      name: 'operator (panel decides)',
      role: Role.OPERATOR,
      terminal: true,
      panel: true,
      text: '',
    },
    {
      name: 'policy off',
      role: Role.ADMIN,
      terminal: false,
      panel: false,
      text: TEXTE.terminal.seite.deaktiviert,
    },
    {
      name: 'read-only role',
      role: Role.READONLY,
      terminal: true,
      panel: false,
      text: TEXTE.terminal.seite.keineRolle,
    },
  ])('$name', async ({ role, terminal, panel, text }) => {
    const { el, panel: find } = await render(role, terminal);
    expect(find() !== null).toBe(panel);
    expect(el.textContent).toContain(text);
  });
});
