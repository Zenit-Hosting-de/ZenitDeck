import { TestBed } from '@angular/core/testing';
import { provideRouter, Router, type Navigation } from '@angular/router';
import { testUser } from '../../testing/fixtures';
import { AuthRedirect, REASON_EXPIRED } from './auth-redirect';
import { SessionStore } from './session-store';

describe('AuthRedirect', () => {
  beforeEach(() => {
    TestBed.configureTestingModule({ providers: [provideRouter([])] });
  });

  it.each([
    {
      name: 'from a page',
      url: '/servers/abc',
      want: [['/login'], { queryParams: { redirect: '/servers/abc', grund: REASON_EXPIRED } }],
    },
    { name: 'on the login page', url: '/login', want: undefined },
    { name: 'on the login page with query', url: '/login?redirect=%2Fx', want: undefined },
    { name: 'on a login subpath', url: '/login/mfa', want: undefined },
    { name: 'on the login page with fragment', url: '/login#top', want: undefined },
  ])('sessionExpired() $name', ({ url, want }) => {
    const router = TestBed.inject(Router);
    vi.spyOn(router, 'url', 'get').mockReturnValue(url);
    const navigate = vi.spyOn(router, 'navigate').mockResolvedValue(true);
    const store = TestBed.inject(SessionStore);
    store.set(testUser());

    TestBed.inject(AuthRedirect).sessionExpired();

    expect(store.user()).toBeUndefined();
    if (want) {
      expect(navigate).toHaveBeenCalledWith(...want);
    } else {
      expect(navigate).not.toHaveBeenCalled();
    }
  });

  it('deduplicates concurrent calls and keeps the original return URL', async () => {
    const router = TestBed.inject(Router);
    const store = TestBed.inject(SessionStore);
    const authRedirect = TestBed.inject(AuthRedirect);
    let url = '/servers/abc?tab=logs';
    vi.spyOn(router, 'url', 'get').mockImplementation(() => url);

    let finishNav!: (value: boolean) => void;
    const pending = new Promise<boolean>((resolve) => (finishNav = resolve));
    const navigate = vi.spyOn(router, 'navigate').mockReturnValue(pending);

    store.set(testUser());
    authRedirect.sessionExpired();
    url = '/other-page';
    authRedirect.sessionExpired();
    authRedirect.sessionExpired();

    expect(store.user()).toBeUndefined();
    expect(navigate).toHaveBeenCalledTimes(1);
    expect(navigate).toHaveBeenCalledWith(['/login'], {
      queryParams: { redirect: '/servers/abc?tab=logs', grund: REASON_EXPIRED },
    });

    url = '/login?redirect=%2Fservers%2Fabc%3Ftab%3Dlogs&grund=abgelaufen';
    finishNav(true);
    await pending;
    await Promise.resolve();

    authRedirect.sessionExpired();
    expect(navigate).toHaveBeenCalledTimes(1);
  });

  it('releases the in-flight guard after a rejected or canceled navigation', async () => {
    const router = TestBed.inject(Router);
    const authRedirect = TestBed.inject(AuthRedirect);
    vi.spyOn(router, 'url', 'get').mockReturnValue('/servers/abc');
    const navigate = vi
      .spyOn(router, 'navigate')
      .mockRejectedValueOnce(new Error('nav failed'))
      .mockResolvedValueOnce(false)
      .mockResolvedValueOnce(true);

    authRedirect.sessionExpired();
    await Promise.resolve();
    await Promise.resolve();

    authRedirect.sessionExpired();
    await Promise.resolve();
    await Promise.resolve();

    authRedirect.sessionExpired();
    expect(navigate).toHaveBeenCalledTimes(3);
  });

  it('releases the in-flight guard when navigate throws synchronously', () => {
    const router = TestBed.inject(Router);
    const authRedirect = TestBed.inject(AuthRedirect);
    vi.spyOn(router, 'url', 'get').mockReturnValue('/servers/abc');
    const navigate = vi
      .spyOn(router, 'navigate')
      .mockImplementationOnce(() => {
        throw new Error('sync boom');
      })
      .mockResolvedValueOnce(true);

    expect(() => authRedirect.sessionExpired()).not.toThrow();
    authRedirect.sessionExpired();
    expect(navigate).toHaveBeenCalledTimes(2);
  });

  it('does not start a competing navigation while already navigating to /login', () => {
    const router = TestBed.inject(Router);
    const store = TestBed.inject(SessionStore);
    const authRedirect = TestBed.inject(AuthRedirect);
    vi.spyOn(router, 'url', 'get').mockReturnValue('/servers/abc');
    vi.spyOn(router, 'currentNavigation').mockReturnValue({
      extractedUrl: router.createUrlTree(['/login']),
      finalUrl: router.createUrlTree(['/login'], { queryParams: { redirect: '/servers/abc' } }),
    } as Navigation);
    const navigate = vi.spyOn(router, 'navigate').mockResolvedValue(true);

    store.set(testUser());
    authRedirect.sessionExpired();

    expect(store.user()).toBeUndefined();
    expect(navigate).not.toHaveBeenCalled();
  });
});
