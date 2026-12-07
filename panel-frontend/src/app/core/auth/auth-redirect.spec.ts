import { TestBed } from '@angular/core/testing';
import { provideRouter, Router } from '@angular/router';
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
    { name: 'on the login page', url: '/login?redirect=%2Fx', want: undefined },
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
});
