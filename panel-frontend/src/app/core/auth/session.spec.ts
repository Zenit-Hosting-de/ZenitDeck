import { TestBed } from '@angular/core/testing';
import { Code, ConnectError } from '@connectrpc/connect';
import { Role } from '../../../gen/zenitdeck/api/v1/auth_pb';
import { testUser } from '../../testing/fixtures';
import { AuthApi } from '../api/auth-api';
import { Session } from './session';
import { SessionStore } from './session-store';

describe('Session', () => {
  let api: { me: ReturnType<typeof vi.fn>; login: ReturnType<typeof vi.fn>; verifyTotp: ReturnType<typeof vi.fn>; logout: ReturnType<typeof vi.fn> };

  beforeEach(() => {
    api = { me: vi.fn(), login: vi.fn(), verifyTotp: vi.fn(), logout: vi.fn() };
    TestBed.configureTestingModule({ providers: [{ provide: AuthApi, useValue: api }] });
  });

  it.each([
    { name: 'a session', me: () => Promise.resolve({ user: testUser() }), want: true },
    { name: 'no user in the answer', me: () => Promise.resolve({ user: undefined }), want: false },
    {
      name: 'an unauthenticated answer',
      me: () => Promise.reject(new ConnectError('no', Code.Unauthenticated)),
      want: false,
    },
  ])('check() resolves $want for $name', async ({ me, want }) => {
    api.me.mockImplementation(me);
    await expect(TestBed.inject(Session).check()).resolves.toBe(want);
  });

  it('check() rejects other errors', async () => {
    api.me.mockRejectedValue(new ConnectError('down', Code.Unavailable));
    await expect(TestBed.inject(Session).check()).rejects.toMatchObject({ code: Code.Unavailable });
  });

  it('check() shares one request and then answers from the store', async () => {
    api.me.mockResolvedValue({ user: testUser() });
    const session = TestBed.inject(Session);
    await Promise.all([session.check(), session.check()]);
    await session.check();
    expect(api.me).toHaveBeenCalledTimes(1);
    expect(session.user()?.username).toBe('admin');
  });

  it('verifyTotp() stores the user', async () => {
    api.verifyTotp.mockResolvedValue({ user: testUser(Role.READONLY) });
    const session = TestBed.inject(Session);
    await session.verifyTotp('123456');
    expect(api.verifyTotp).toHaveBeenCalledWith('123456');
    expect(session.user()?.role).toBe(Role.READONLY);
    expect(session.canWrite()).toBe(false);
  });

  it('logout() clears the user even when the panel fails', async () => {
    api.logout.mockRejectedValue(new Error('offline'));
    TestBed.inject(SessionStore).set(testUser());
    const session = TestBed.inject(Session);
    await expect(session.logout()).rejects.toThrow('offline');
    expect(session.user()).toBeUndefined();
  });
});

describe('SessionStore role signals', () => {
  it.each([
    { role: Role.UNSPECIFIED, operate: false, admin: false },
    { role: Role.READONLY, operate: false, admin: false },
    { role: Role.OPERATOR, operate: true, admin: false },
    { role: Role.ADMIN, operate: true, admin: true },
  ])('role $role: canOperate $operate, isAdmin $admin', ({ role, operate, admin }) => {
    const store = TestBed.inject(SessionStore);
    store.set(testUser(role));
    expect(store.canOperate()).toBe(operate);
    expect(store.canWrite()).toBe(operate);
    expect(store.isAdmin()).toBe(admin);
  });

  it('is false for everything without a user', () => {
    const store = TestBed.inject(SessionStore);
    expect(store.canOperate()).toBe(false);
    expect(store.isAdmin()).toBe(false);
  });
});
