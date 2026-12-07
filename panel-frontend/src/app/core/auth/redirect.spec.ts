import { safeRedirect } from './redirect';

describe('safeRedirect', () => {
  it.each([
    { target: undefined, want: '/servers' },
    { target: null, want: '/servers' },
    { target: '', want: '/servers' },
    { target: '/servers/abc', want: '/servers/abc' },
    { target: '/servers?x=1', want: '/servers?x=1' },
    { target: 'https://evil.example', want: '/servers' },
    { target: '//evil.example', want: '/servers' },
    { target: '/\\evil.example', want: '/servers' },
    { target: '/login', want: '/servers' },
    { target: '/login?redirect=/x', want: '/servers' },
  ])('maps $target to $want', ({ target, want }) => {
    expect(safeRedirect(target)).toBe(want);
  });
});
