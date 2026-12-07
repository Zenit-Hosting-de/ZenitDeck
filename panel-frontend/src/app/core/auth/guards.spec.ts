import { TestBed } from '@angular/core/testing';
import {
  provideRouter,
  Router,
  UrlTree,
  type ActivatedRouteSnapshot,
  type RouterStateSnapshot,
} from '@angular/router';
import { authGuard, guestGuard } from './guards';
import { Session } from './session';

describe('guards', () => {
  const check = vi.fn<() => Promise<boolean>>();
  const route = {} as ActivatedRouteSnapshot;
  const state = { url: '/servers/abc' } as RouterStateSnapshot;

  beforeEach(() => {
    check.mockReset();
    TestBed.configureTestingModule({
      providers: [provideRouter([]), { provide: Session, useValue: { check } }],
    });
  });

  const run = (guard: typeof authGuard) =>
    TestBed.runInInjectionContext(() => guard(route, state)) as Promise<boolean | UrlTree>;
  const url = (result: boolean | UrlTree) =>
    result instanceof UrlTree ? TestBed.inject(Router).serializeUrl(result) : result;

  it.each([
    { name: 'signed in', check: () => Promise.resolve(true), want: true },
    {
      name: 'signed out',
      check: () => Promise.resolve(false),
      want: '/login?redirect=%2Fservers%2Fabc',
    },
    {
      name: 'panel unreachable',
      check: () => Promise.reject(new Error('down')),
      want: '/login?redirect=%2Fservers%2Fabc',
    },
  ])('authGuard when $name', async ({ check: impl, want }) => {
    check.mockImplementation(impl);
    expect(url(await run(authGuard))).toBe(want);
  });

  it.each([
    { name: 'signed in', check: () => Promise.resolve(true), want: '/servers' },
    { name: 'signed out', check: () => Promise.resolve(false), want: true },
    { name: 'panel unreachable', check: () => Promise.reject(new Error('down')), want: true },
  ])('guestGuard when $name', async ({ check: impl, want }) => {
    check.mockImplementation(impl);
    expect(url(await run(guestGuard))).toBe(want);
  });
});
