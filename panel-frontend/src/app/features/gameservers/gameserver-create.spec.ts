import { TestBed } from '@angular/core/testing';
import { provideRouter } from '@angular/router';
import { ZDialog, ZToast } from 'zenit-ui';
import { ServerApi } from '../../core/api/server-api';
import { GameserverCreate } from './gameserver-create';
import { GameserversApi } from './gameservers-api';
import { DEFAULT_GAMESERVERS_SETTINGS, GAMESERVERS_SETTINGS } from './gameservers-settings';
import { testTemplate } from './testing';

describe('GameserverCreate', () => {
  it('links back and cancel actions to /gameservers (never singular /gameserver)', async () => {
    TestBed.configureTestingModule({
      providers: [
        provideRouter([]),
        { provide: GameserversApi, useValue: { listTemplates: vi.fn(async () => [testTemplate()]) } },
        { provide: ServerApi, useValue: { listServers: vi.fn(async () => []) } },
        { provide: ZToast, useValue: { success: vi.fn(), error: vi.fn() } },
        { provide: ZDialog, useValue: {} },
        { provide: GAMESERVERS_SETTINGS, useValue: DEFAULT_GAMESERVERS_SETTINGS },
      ],
    });
    const fixture = TestBed.createComponent(GameserverCreate);
    await fixture.whenStable();
    fixture.detectChanges();

    const links = [...(fixture.nativeElement as HTMLElement).querySelectorAll('a[href]')].map((a) =>
      a.getAttribute('href'),
    );
    expect(links.filter((href) => href === '/gameservers').length).toBe(2);
    expect(links).not.toContain('/gameserver');
  });
});
